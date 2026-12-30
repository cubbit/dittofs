package smbclient

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/cubbit/dittofs/internal/adapter/gss"
	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
)

// Session is one of the client's sessions on one connection, from before its first
// leg on. A test may change any of its fields, such as Signer, for one that leaves
// a request unsigned.
type Session struct {
	*Client
	ID       uint64           // 0 until its first leg is answered
	Previous uint64           // each leg's PreviousSessionId
	Token    []byte           // the server's, for the client's next leg
	Flags    uint16           // SessionFlags, of the last leg answered a success
	Signer   *protocol.Signer // nil: it signs nothing
	Sealer   *protocol.Sealer // nil: it has no key or its connection no cipher
	Seal     bool             // it encrypts every message, and signs none

	setUp   bool
	preauth protocol.Preauth
}

// NewSession is a session that is not signed in, on a connection that has
// negotiated.
func (c *Client) NewSession() *Session { return &Session{Client: c, preauth: c.preauth} }

// Request is a request of the session's with the connection's next message ID, that
// spends one credit and asks for one.
func (s *Session) Request(cmd uint16, body ...byte) Request {
	id := s.NextID
	s.NextID++
	return Request{Command: cmd, Charge: 1, Credits: 1, ID: id, Session: s.ID, Body: body}
}

// Encode is rs chained in one message as the session sends it: each one signed, or
// the whole encrypted.
func (s *Session) Encode(rs ...Request) []byte {
	msg := Encode(rs...)
	switch {
	case s.Seal:
		rec := make([]byte, wire.TransformLen+len(msg), wire.TransformLen+len(msg)+wire.SignatureLen)
		copy(rec[wire.TransformLen:], msg)
		s.Sealer.Seal(rec, s.ID) // which has the room it needs
		return rec
	case s.Signer != nil:
		sign(s.Signer, msg)
	}
	return msg
}

// sign signs each message chained in msg.
func sign(by *protocol.Signer, msg []byte) {
	for len(msg) > 0 {
		n := first(msg)
		by.Sign(msg[:n])
		msg = msg[n:]
	}
}

// first is the length of the first message chained in msg, its padding included.
func first(msg []byte) int {
	if next := binary.LittleEndian.Uint32(msg[offNext:]); next != 0 {
		return int(next)
	}
	return len(msg)
}

// Signed reports whether m carries the session's signature.
func (s *Session) Signed(m Message) bool {
	return s.Signer != nil && m.Flags&wire.FlagSigned != 0 && s.Signer.Check(m.Raw)
}

// Do sends a request of cmd and returns its reply, the final one where the server
// puts it off. Nothing else may be on its way to the client.
func (s *Session) Do(ctx context.Context, cmd uint16, body ...byte) (Message, error) {
	r := s.Request(cmd, body...)
	if err := s.Send(s.Encode(r)); err != nil {
		return Message{}, err
	}
	for {
		ms, err := s.Read(ctx)
		if err != nil {
			return Message{}, err
		}
		if len(ms) != 1 || ms[0].ID != r.ID {
			return Message{}, fmt.Errorf("smbclient: message %d was answered %+v, want one reply", r.ID, ms)
		}
		if ms[0].Status != wire.StatusPending {
			return ms[0], nil
		}
	}
}

// Initiator is the client's side of a sign-in, as those of package gsstest are.
type Initiator interface {
	Step(ctx context.Context, in []byte) (out []byte, done bool, err error)
	Context() *gss.Context
}

// The fields of a SESSION_SETUP request's body and of its response's, by offset
// (MS-SMB2 2.2.5, 2.2.6).
const (
	setupSize         = 25 // StructureSize, which counts one byte of the token
	setupSecurityMode = 3
	setupOffset       = 12 // SecurityBufferOffset
	setupLength       = 14 // SecurityBufferLength
	setupPrevious     = 16
	setupLen          = 24

	setUpFlags  = 2
	setUpOffset = 4
	setUpLength = 6
	setUpLen    = 8
)

// Setup is a SESSION_SETUP that carries tok, one leg of a sign-in.
func (s *Session) Setup(tok []byte) Request {
	b := make([]byte, setupLen, setupLen+len(tok))
	binary.LittleEndian.PutUint16(b, setupSize)
	b[setupSecurityMode] = 1 // signing enabled
	binary.LittleEndian.PutUint16(b[setupOffset:], headerLen+setupLen)
	binary.LittleEndian.PutUint16(b[setupLength:], uint16(len(tok))) //nolint:gosec // a test's token, of a few hundred bytes
	binary.LittleEndian.PutUint64(b[setupPrevious:], s.Previous)
	return s.Request(wire.CommandSessionSetup, append(b, tok...)...)
}

var errSetUp = errors.New("smbclient: a SESSION_SETUP response whose token lies outside it")

// Step runs one leg of a sign-in: it sends init's next token, with behind chained to
// it, and returns the replies, the leg's first. Each of behind must have one, and
// none may be put off. The leg that signs a new session in gives it the keys that
// init and the server agreed, and one after which init waits for nothing has behind
// signed with them already. One the server refuses is no error: its Status says so.
func (s *Session) Step(ctx context.Context, init Initiator, behind ...Request) ([]Message, error) {
	tok, done, err := init.Step(ctx, s.Token)
	if err != nil {
		return nil, err
	}
	s.Token = nil
	leg := s.Setup(tok)
	msg := s.Encode(append([]Request{leg}, behind...)...)
	if n := first(msg); !s.setUp && done && len(init.Context().Keys.Session) > 0 {
		sign(protocol.NewSessionKey(init.Context().Keys.Session).Signer(s.n, s.preauth.Add(msg[:n])).Client(), msg[n:])
	}
	if err := s.Send(msg); err != nil {
		return nil, err
	}
	var ms []Message
	for len(ms) < 1+len(behind) {
		more, err := s.Read(ctx)
		if err != nil {
			return ms, err
		}
		ms = append(ms, more...)
	}
	m := ms[0]
	if m.ID != leg.ID {
		return ms, fmt.Errorf("smbclient: a leg under message ID %d was answered %+v first", leg.ID, m)
	}
	if m.Status != 0 && m.Status != wire.StatusMoreProcessingRequired {
		return ms, nil
	}
	tok, err = TokenOf(m)
	if err != nil {
		return ms, err
	}
	s.ID = m.Session
	if !s.setUp { // a session that is set up keeps its keys, and may have encrypted msg
		s.preauth = s.preauth.Add(msg[:first(msg)])
		if m.Status != 0 {
			s.preauth = s.preauth.Add(m.Raw)
		}
	}
	if m.Status != 0 {
		s.Token = tok
		return ms, nil
	}
	s.Flags = binary.LittleEndian.Uint16(m.Body[setUpFlags:])
	if !done {
		if _, done, err = init.Step(ctx, tok); err != nil || !done {
			return ms, fmt.Errorf("smbclient: the server is done with a sign-in that its client is not: %w", err)
		}
	}
	if !s.setUp && s.Flags == 0 {
		s.keyed(init.Context())
	}
	s.setUp = true
	return ms, nil
}

// TokenOf is the token that m, the reply to a leg, carries for the client; nil with
// none, whose offset says nothing.
func TokenOf(m Message) ([]byte, error) {
	if len(m.Body) < setUpLen {
		return nil, errSetUp
	}
	at, n := int(binary.LittleEndian.Uint16(m.Body[setUpOffset:])), int(binary.LittleEndian.Uint16(m.Body[setUpLength:]))
	if n == 0 {
		return nil, nil
	}
	if at != headerLen+setUpLen || at+n > len(m.Raw) {
		return nil, errSetUp
	}
	return m.Raw[at : at+n], nil
}

// keyed gives the session its keys, from the one that c's exchange agreed.
func (s *Session) keyed(c *gss.Context) {
	key := protocol.NewSessionKey(c.Keys.Session)
	s.Signer = key.Signer(s.n, s.preauth).Client()
	if sealer := key.Sealer(s.n, s.preauth); sealer != nil {
		s.Sealer = sealer.Client()
		s.sessions[s.ID] = s
	}
}

// SignIn runs init to its end and returns the reply to its last leg: a success, or
// the refusal of any leg. On a session that is signed in it renews its proof, which
// leaves its keys as they are.
func (s *Session) SignIn(ctx context.Context, init Initiator) (Message, error) {
	for {
		ms, err := s.Step(ctx, init)
		if err != nil {
			return Message{}, err
		}
		if ms[0].Status != wire.StatusMoreProcessingRequired {
			return ms[0], nil
		}
	}
}
