package protocol

import (
	"net/netip"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
	"github.com/cubbit/dittofs/pkg/adapter/settings"
)

var _ core.Protocol = (*Protocol)(nil)

// Protocol is SMB2 on one listener: the Direct TCP framer and each
// connection's stages over SMB's one table, every dialect's (RFC 20 §4.7,
// §4.8).
type Protocol struct {
	table    *core.OpTable
	sessions *Registry
}

// New returns the protocol serving t, whose connections' sessions are sessions'.
func New(t *core.OpTable, sessions *Registry) *Protocol { return &Protocol{t, sessions} }

// Framer reads and writes the Direct TCP header (MS-SMB2 2.1).
func (*Protocol) Framer() core.Framer { return framer{} }

// Tables is the one table the router returns.
func (p *Protocol) Tables() []*core.OpTable { return []*core.OpTable{p.table} }

// NewConn returns c's stages: the header stage, the security stage and the
// router over the table, on one Conn of the connection's own, whose sessions the
// close lets go of, a place for each credit, the codec of what is put off, the
// table's own errors for a refusal before Route, and the label smb. Every other
// stage is nil and takes core's default (RFC 20 §4.7). The dialects served are
// those of the settings.SMB c was accepted with; a c with none, and NewServer's
// check of the stages, whose c is nil, serve no dialect.
func (p *Protocol) NewConn(c *core.Conn) core.Stages {
	var s settings.SMB
	var client netip.Addr
	show := func(string) {}
	if c != nil {
		s, _ = c.Settings().(settings.SMB)
		show, client = c.SetSession, c.Remote()
	}
	conn, sessions := NewConn(s.Dialects), p.sessions.Connect(client, show)
	conn.Sessions, sessions.conn = sessions, c
	return core.Stages{
		Header:     headerStage{conn},
		Security:   security{conn},
		Router:     &router{table: p.table, conn: c, smb: conn, client: client},
		Flow:       newFlow(),
		Hold:       hold{},
		MaxPending: maxPending,
		Errors:     p.table.Errors,
		Protocol:   "smb",
		OnClose:    sessions.Close,
	}
}

// framer is SMB2's core.Framer: every Direct TCP header ends its record.
type framer struct{}

func (framer) HeaderLen() int { return wire.FrameHeaderLen }

// BodyLen reads a Direct TCP header's length. A first byte that is not zero,
// or a length past MaxRecord, is wire's refusal, and the connection closes
// before anything is reserved (RFC 20 §5.2, MS-SMB2 2.1).
func (framer) BodyLen(hdr []byte) (int, bool, error) {
	n, err := wire.FrameLen(hdr)
	return n, true, err
}

// MaxRecord is 8 MiB and 4 KiB, in one fragment (RFC 22 §3.3).
func (framer) MaxRecord() (int, int) { return wire.MaxRecord, 1 }

// Frame appends the Direct TCP header of a record of body bytes.
//
// decision: wire's refusal of a length past MaxRecord is dropped: core keeps
// every record within MaxRecord, counted as Frame states it (RFC 20 §4.7),
// and Frame returns no error. Were a longer one to reach here, it would go
// out with no header, and the client would read its protocol ID's 0xFE where
// the Direct TCP header's zero byte belongs (MS-SMB2 2.1). Check it, and
// close the connection, if Frame comes to return an error.
func (framer) Frame(dst []byte, body int) []byte {
	dst, _ = wire.AppendFrame(dst, body)
	return dst
}
