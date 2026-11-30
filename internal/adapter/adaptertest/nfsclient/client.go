// Package nfsclient is the scripted client every NFS loopback test is written
// on: one TCP connection that sends exactly the bytes a test gives it, a whole
// call, a record, or raw bytes, and reads back what the server wrote. Its call
// encoder and reply decoder are the adapter's own, wire.AppendCall and
// wire.ParseReply, which the server's callbacks send and read with too: wire's
// FuzzParseReply holds the decoder to a second one written from RFC 5531, and
// the golden calls and replies hold both to bytes no encoder here made.
package nfsclient

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/netip"
	"sync/atomic"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
)

// Record marking (RFC 5531 section 11): a record is fragments, each behind a
// four-byte mark of its length and, in the high bit, whether it ends the record.
const (
	lastFragment = 1 << 31
	markLen      = 4

	// maxRecord bounds what Read allocates for one record: the adapter's own
	// cap, 1 MiB and 4 KiB, which a reply never passes.
	maxRecord = 1<<20 + 4<<10
)

// Auth is an opaque_auth: a flavour and its body.
type Auth = wire.Auth

// Call is one RPC call (RFC 5531 section 9), every field the test sets, sent
// as it is.
type Call struct {
	XID              *uint32 // nil: the client's next; set to send any XID, 0 included
	Prog, Vers, Proc uint32
	Cred, Verf       Auth
	Args             []byte
}

// Reply is one RPC reply, decoded.
type Reply = wire.Reply

// Client is one TCP connection, or one UDP socket (DialUDP), and the XID its
// next call takes. A test uses it from one goroutine at a time.
type Client struct {
	conn  net.Conn
	dgram bool          // a UDP socket: a record is one datagram, unmarked
	xid   atomic.Uint32 // the last XID handed out; the first call takes 1
}

// Dial connects to addr.
func Dial(ctx context.Context, addr netip.AddrPort) (*Client, error) {
	var d net.Dialer
	return dial(ctx, &d, addr)
}

// DialFrom connects to addr from the source address from, so a server sees
// that address as the client's.
func DialFrom(ctx context.Context, from netip.Addr, addr netip.AddrPort) (*Client, error) {
	d := net.Dialer{LocalAddr: net.TCPAddrFromAddrPort(netip.AddrPortFrom(from, 0))}
	return dial(ctx, &d, addr)
}

func dial(ctx context.Context, d *net.Dialer, addr netip.AddrPort) (*Client, error) {
	nc, err := d.DialContext(ctx, "tcp", addr.String())
	if err != nil {
		return nil, fmt.Errorf("nfsclient: dial %s: %w", addr, err)
	}

	return &Client{conn: nc}, nil
}

// Do sends call as one record and reads the next record as its reply. A call
// with no XID takes the client's next, which counts up from 1.
func (c *Client) Do(ctx context.Context, call Call) (Reply, error) {
	var xid uint32
	if call.XID != nil {
		xid = *call.XID
	} else {
		xid = c.xid.Add(1)
	}

	if err := c.Send(Encode(xid, call)); err != nil {
		return Reply{}, err
	}

	rec, err := c.Read(ctx)
	if err != nil {
		return Reply{}, err
	}

	return Decode(rec)
}

// Send writes rec as one record, in one fragment, behind its record mark; over
// UDP, as one datagram.
func (c *Client) Send(rec []byte) error {
	if c.dgram {
		return c.Write(rec)
	}
	b := binary.BigEndian.AppendUint32(
		make([]byte, 0, markLen+len(rec)),
		lastFragment|uint32(len(rec)),
	)

	return c.Write(append(b, rec...))
}

// Write writes b as it is: any record marks it holds are its own.
func (c *Client) Write(b []byte) error {
	_, err := c.conn.Write(b)
	return err
}

// Read reads the next record, its fragments joined, or over UDP the next
// datagram, and returns its body: io.EOF
// when the server closed the connection before the record's first byte,
// io.ErrUnexpectedEOF when it closed inside one, and ctx's error once ctx ends.
func (c *Client) Read(ctx context.Context) ([]byte, error) {
	_ = c.conn.SetReadDeadline(time.Time{})

	// The socket's deadline is set only once ctx has ended, so ctx.Err() is
	// already set when a read wakes on it; fired lets Read wait out a closure
	// that stop could not prevent, so it cannot reach the next Read.
	fired := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(fired)

		_ = c.conn.SetReadDeadline(time.Unix(1, 0))
	})

	rec, err := c.readRecord()

	if !stop() {
		<-fired
	}

	if err != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}

	return rec, err
}

func (c *Client) readRecord() ([]byte, error) {
	if c.dgram {
		return c.readDatagram()
	}
	var rec []byte

	for first := true; ; first = false {
		var mark [markLen]byte
		if _, err := io.ReadFull(c.conn, mark[:]); err != nil {
			if !first && err == io.EOF {
				err = io.ErrUnexpectedEOF
			}

			return nil, err
		}

		m := binary.BigEndian.Uint32(mark[:])

		n := int(m &^ lastFragment)
		if len(rec)+n > maxRecord {
			return nil, fmt.Errorf("nfsclient: a record past %d bytes", maxRecord)
		}

		at := len(rec)

		rec = append(rec, make([]byte, n)...)
		if _, err := io.ReadFull(c.conn, rec[at:]); err != nil {
			if err == io.EOF {
				err = io.ErrUnexpectedEOF
			}

			return nil, err
		}

		if m&lastFragment != 0 {
			return rec, nil
		}
	}
}

// Close closes the connection.
func (c *Client) Close() error {
	return c.conn.Close()
}

// Over answers the client on conn: a test's own wrapper around a dialed
// socket, one that keeps what the server wrote, or a connection whose
// upgrade steps the test drives by hand.
//
// decision: the constructor is part of the package's face rather than an
// export_test hook, since the loopback tests of the nfs package wrap a
// connection of their own, which an in-package test hook cannot reach.
func Over(conn net.Conn) *Client {
	return &Client{conn: conn}
}

// ConnectionState answers the connection's TLS state, the zero value where it
// was never upgraded, so a test can assert the protocol the upgrade negotiated
// and the certificate the server presented.
func (c *Client) ConnectionState() tls.ConnectionState {
	if up, ok := c.conn.(*tls.Conn); ok {
		return up.ConnectionState()
	}
	return tls.ConnectionState{}
}

// StartTLS upgrades the connection to TLS (RFC 9289 sections 3.1 and 4.1):
// it sends the upgrade probe, a NULL of the NFS program with an empty
// AUTH_TLS credential and an empty AUTH_NONE verifier, and only on the
// probe's accepted SUCCESS, whose verifier is AUTH_NONE with the body
// STARTTLS, does it hand the connection to the TLS client and run the
// handshake. Any other reply is refused with an error that names the
// verifier, and the connection is left as it was: never handed to a
// handshake, never swapped, so no protected byte is sent on a connection
// that did not upgrade.
//
// decision: the probe is a NULL of the NFS program alone, version 3, since
// the scripted client serves the NFS tests only. Overturned if a test needs
// to drive StartTLS against another program's listener.
func (c *Client) StartTLS(ctx context.Context, cfg *tls.Config) error {
	reply, err := c.Do(ctx, Call{
		Prog: progNFS, Vers: 3,
		Cred: Auth{Flavour: wire.AuthTLS},
		Verf: Auth{Flavour: wire.AuthNone},
	})
	if err != nil {
		return err
	}

	if reply.Denied {
		return fmt.Errorf("nfsclient: the probe is denied, stat %d", reply.Stat)
	}

	if reply.Stat != success {
		return fmt.Errorf("nfsclient: the probe's accept state is %d, not SUCCESS", reply.Stat)
	}

	// The upgrade rides this verifier alone (RFC 9289 section 4.1): a reply
	// with any other is one the server sent in the clear, so the connection
	// is refused its protected bytes.
	if reply.Verf.Flavour != wire.AuthNone || !bytes.Equal(reply.Verf.Body, []byte("STARTTLS")) {
		return fmt.Errorf(
			"nfsclient: the probe's reply verifier is flavour %d of %q, want AUTH_NONE STARTTLS",
			reply.Verf.Flavour, reply.Verf.Body,
		)
	}

	up := tls.Client(c.conn, cfg)
	if err := up.HandshakeContext(ctx); err != nil {
		return err
	}

	c.conn = up

	return nil
}

// AuthSys is an AUTH_SYS credential of stamp 0 and no machine name, for uid
// and gid and the groups gids (RFC 5531 Appendix A).
func AuthSys(uid, gid uint32, gids ...uint32) Auth {
	return Auth{Flavour: authSys, Body: authSysBody(uid, gid, gids)}
}
