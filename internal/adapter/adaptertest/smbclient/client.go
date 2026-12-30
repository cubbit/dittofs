// Package smbclient is the scripted client every SMB loopback test is written on:
// one TCP connection that sends exactly what a test gives it, requests whose every
// field the test sets or raw bytes, and reads back each message the server sends,
// interim replies and breaks included. Sending and reading are calls of their own,
// so a test holds as many requests in flight as it likes.
//
// It writes and reads headers by itself, from MS-SMB2 2.2.1, so a field the server
// puts out of its place shows. Its sessions sign, check, encrypt and decrypt with
// the server's own code in the client's part, which package protocol's vectors hold
// to what other clients and servers sent.
package smbclient

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
)

// Client is one connection to a server, for one goroutine at a time.
type Client struct {
	// NextID is the MessageId of the next request a Session makes, which counts up
	// from it. A test that spends more than one credit on a request moves it on.
	NextID uint64

	conn     net.Conn
	n        *protocol.Negotiated // nil before Negotiate's success
	preauth  protocol.Preauth
	sessions map[uint64]*Session // those with a cipher, by ID
}

// Dial connects to addr.
func Dial(ctx context.Context, addr netip.AddrPort) (*Client, error) {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "tcp", addr.String())
	if err != nil {
		return nil, fmt.Errorf("smbclient: %w", err)
	}
	return &Client{conn: conn, sessions: map[uint64]*Session{}}, nil
}

// Close closes the connection.
func (c *Client) Close() error { return c.conn.Close() }

// CloseWrite ends what the client sends, so the server reads the end of the stream
// while the client can still read what the server sends.
func (c *Client) CloseWrite() error { return c.conn.(*net.TCPConn).CloseWrite() }

// Write writes b as it is.
func (c *Client) Write(b []byte) error {
	_, err := c.conn.Write(b)
	return err
}

// Send writes each of msgs in a record of its own, all in one write.
func (c *Client) Send(msgs ...[]byte) error {
	var b []byte
	for _, msg := range msgs {
		b = append(append(b, 0, byte(len(msg)>>16), byte(len(msg)>>8), byte(len(msg))), msg...) //nolint:gosec // three bytes of a test's length
	}
	return c.Write(b)
}

// Read reads the next record, decrypts it if it is encrypted, and returns the
// messages in it, of which there is one at least. It is io.EOF where the server
// closed the connection with nothing more sent, and ctx's error where ctx ended
// first, after which nothing more can be read.
func (c *Client) Read(ctx context.Context) ([]Message, error) {
	stop := context.AfterFunc(ctx, func() { _ = c.conn.SetReadDeadline(time.Unix(1, 0)) })
	defer stop()
	rec, err := c.record()
	if err != nil {
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		return nil, err
	}
	if !wire.IsTransform(rec) {
		return Decode(rec)
	}
	t, err := wire.DecodeTransform(rec)
	if err != nil {
		return nil, err
	}
	s := c.sessions[t.SessionID()]
	if s == nil || !s.Sealer.Open(rec, t) {
		return nil, fmt.Errorf("smbclient: a record that session %d did not encrypt for this client", t.SessionID())
	}
	ms, err := Decode(rec[wire.TransformLen:])
	for i := range ms {
		ms[i].Sealed = true
	}
	return ms, err
}

// record reads one record, as long as its Direct TCP header says (MS-SMB2 2.1).
func (c *Client) record() ([]byte, error) {
	var h [4]byte
	if _, err := io.ReadFull(c.conn, h[:]); err != nil {
		return nil, err
	}
	if h[0] != 0 {
		return nil, fmt.Errorf("smbclient: a Direct TCP header whose first byte is %#x", h[0])
	}
	rec := make([]byte, int(h[1])<<16|int(h[2])<<8|int(h[3]))
	if _, err := io.ReadFull(c.conn, rec); err != nil {
		return nil, fmt.Errorf("smbclient: a record of %d bytes: %w", len(rec), noEOF(err))
	}
	return rec, nil
}

// noEOF is err, a stream that ends inside a record told from one that ends after it.
func noEOF(err error) error {
	if errors.Is(err, io.EOF) {
		return io.ErrUnexpectedEOF
	}
	return err
}

// Negotiate sends msg, a NEGOTIATE, and returns its reply. After a success the
// client signs, encrypts and derives keys as the reply says.
func (c *Client) Negotiate(ctx context.Context, msg []byte) (Message, error) {
	if err := c.Send(msg); err != nil {
		return Message{}, err
	}
	ms, err := c.Read(ctx)
	if err != nil {
		return Message{}, err
	}
	if c.NextID++; ms[0].Status != 0 {
		return ms[0], nil
	}
	c.n, err = settled(ms[0])
	c.preauth = protocol.Preauth{}.Add(msg).Add(ms[0].Raw)
	return ms[0], err
}
