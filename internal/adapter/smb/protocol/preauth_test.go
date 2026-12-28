package protocol

import (
	"bytes"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/pkg/resources"
)

// leg is one message of the published exchange, and the hash once it is taken
// in.
type leg struct {
	name      string
	msg, hash []byte
}

func published(t *testing.T) []leg {
	t.Helper()
	data, err := os.ReadFile("testdata/preauth.txt")
	if err != nil {
		t.Fatal(err)
	}
	var legs []leg
	for line := range strings.Lines(string(data)) {
		if strings.HasPrefix(line, "#") {
			continue
		}
		name, rest, _ := strings.Cut(strings.TrimSpace(line), ": ")
		msg, hash, _ := strings.Cut(rest, " ")
		l := leg{name: name}
		if l.msg, err = hex.DecodeString(msg); err != nil {
			t.Fatal(err)
		}
		if l.hash, err = hex.DecodeString(hash); err != nil {
			t.Fatal(err)
		}
		legs = append(legs, l)
	}
	if len(legs) != 5 {
		t.Fatalf("%d messages, want 5", len(legs))
	}
	return legs
}

// greeted is the published exchange's connection: an SMB1 NEGOTIATE came before
// its SMB2 one and spent message ID 0.
func greeted(t *testing.T) *Conn {
	t.Helper()
	conn := &Conn{}
	if !conn.credits.take(0, 1) {
		t.Fatal("a new connection refuses message ID 0")
	}
	conn.credits.grant(4)
	return conn
}

// through passes a request and its reply through s, a connection's security
// stage, as the pipeline does. settle is its handler.
func through(t *testing.T, s core.Stages, off int, record, reply []byte, settle func()) {
	t.Helper()
	rec := &resources.Buf{B: record}
	h, err := s.Header.Decode(rec, off)
	if err != nil {
		t.Fatal(err)
	}
	if h, err = s.Security.Unwrap(h, rec, nil); err != nil {
		t.Fatal(err)
	}
	settle()
	if err := s.Security.Wrap(h, &resources.Buf{B: reply}); err != nil {
		t.Fatal(err)
	}
}

// The published exchange's NEGOTIATE leaves its connection with the published
// hash, and its session's messages go on from there to each hash the page
// states. Another session's message, another command's, or a second NEGOTIATE's
// moves neither.
func TestThePreauthHashIsThePublishedOne(t *testing.T) {
	legs := published(t)
	conn := greeted(t)
	stages := core.Stages{Header: headerStage{conn}, Security: security{conn}}
	through(t, stages, 0, legs[0].msg, legs[1].msg, func() {
		if conn.Preauth() != (Preauth{}) {
			t.Error("the connection has a hash before its reply")
		}
		conn.Negotiated.Store(NewNegotiated(0x0311, Client{}, nil, nil))
	})
	if got := conn.Preauth(); got.sum == nil || !bytes.Equal(got.sum[:], legs[1].hash) {
		t.Fatalf("the connection's hash is %x, want %x", got.sum, legs[1].hash)
	}

	session, other := conn.Preauth(), conn.Preauth()
	for _, l := range legs[2:] {
		session, other = session.Add(l.msg), other.Add([]byte("another session's "+l.name))
		if !bytes.Equal(session.sum[:], l.hash) {
			t.Errorf("after the %s the session's hash is %x, want %x", l.name, session.sum, l.hash)
		}
	}
	const messageID, unused = 24, 4 // MS-SMB2 2.2.1.2; the exchange spends 1 to 3
	again := bytes.Clone(legs[0].msg)
	again[messageID] = unused
	for _, request := range [][]byte{legs[2].msg, legs[4].msg, again} {
		through(t, stages, 0, request, legs[3].msg, func() {})
	}
	if got := conn.Preauth(); !bytes.Equal(got.sum[:], legs[1].hash) {
		t.Errorf("later messages moved the connection's hash to %x, want %x", got.sum, legs[1].hash)
	}
}

// A connection keeps no hash on a dialect before 3.1.1, after a NEGOTIATE that
// settled nothing, or after one that is not its record's first message.
func TestAConnectionWithNoPreauthHash(t *testing.T) {
	legs := published(t)
	settled := func(c *Conn, dialect uint16) func() {
		return func() { c.Negotiated.Store(NewNegotiated(dialect, Client{}, nil, nil)) }
	}
	chained := append(request(cmdRead, 0, 64, 1, 0, 0), legs[0].msg...)
	for _, c := range []struct {
		name   string
		off    int
		record []byte
		settle func(*Conn) func()
	}{
		{"on 3.0.2", 0, legs[0].msg, func(c *Conn) func() { return settled(c, 0x0302) }},
		{"refused", 0, legs[0].msg, func(*Conn) func() { return func() {} }},
		{"behind another message", 64, chained, func(c *Conn) func() { return settled(c, 0x0311) }},
	} {
		conn := greeted(t)
		through(t, core.Stages{Header: headerStage{conn}, Security: security{conn}}, c.off, c.record, legs[1].msg, c.settle(conn))
		if got := conn.Preauth(); got != (Preauth{}) {
			t.Errorf("a NEGOTIATE %s left its connection the hash %x, want none", c.name, got.sum)
		}
	}
}

// A NEGOTIATE that opens a chain is hashed with its record's replies as they are
// sent, the last one's padding included, which is all that the client can hash.
func TestAChainsPaddingIsHashed(t *testing.T) {
	conn := greeted(t)
	conn.credits.grant(1)
	rec := &resources.Buf{B: append(request(cmdNegotiate, 0, 72, 1, 8, 0), request(cmdRead, 0, 0, 2, 0, 0)...)}
	h, err := (headerStage{conn}).Decode(rec, 0)
	if err != nil {
		t.Fatal(err)
	}
	if h, err = (security{conn}).Unwrap(h, rec, nil); err != nil {
		t.Fatal(err)
	}
	conn.Negotiated.Store(NewNegotiated(0x0311, Client{}, nil, nil))
	var out resources.Buf
	for i := range 2 { // an ERROR reply is 73 bytes
		if i > 0 {
			if err := (headerStage{conn}).Chain(&out, 0); err != nil {
				t.Fatal(err)
			}
		}
		if err := (headerStage{conn}).Encode(h, 0xC0000022, &out); err != nil {
			t.Fatal(err)
		}
	}
	if err := (security{conn}).Wrap(h, &out); err != nil {
		t.Fatal(err)
	}
	want := Preauth{}.Add(rec.B).Add(out.B)
	if got := conn.Preauth(); len(out.B) != 160 || got.sum == nil || *got.sum != *want.sum {
		t.Errorf("the hash of the %d bytes sent is %x, want %x", len(out.B), got.sum, want.sum)
	}
}

// A hash prints and logs as redacted, and a connection printed whole shows
// none of its bytes.
func TestAPreauthHashIsNotPrinted(t *testing.T) {
	p := Preauth{}.Add([]byte("a message"))
	conn := &Conn{}
	conn.preauth.Store(&p)
	isNotPrinted(t, p, p.sum[:], conn)
}

// isNotPrinted checks that v prints and logs as redacted, and that neither a
// struct that holds it nor holder, printed whole, shows the start of its secret.
func isNotPrinted(t *testing.T, v any, secret []byte, holder any) {
	t.Helper()
	start := secret[:4]
	forms := []string{hex.EncodeToString(start), strings.ToUpper(hex.EncodeToString(start)), strings.Trim(fmt.Sprintf("%d", start), "[]"), string(start)}
	shown := func(what, out string) {
		t.Helper()
		for _, s := range forms {
			if strings.Contains(out, s) {
				t.Errorf("%s shows the secret: %q", what, out)
			}
		}
	}
	for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%x", "%d", "%q"} {
		if got := fmt.Sprintf(verb, v); got != "[redacted]" {
			t.Errorf("%T under %s prints %q, want [redacted]", v, verb, got)
		}
	}
	for _, verb := range []string{"%v", "%+v", "%#v"} {
		shown(fmt.Sprintf("a struct that holds a %T under %s", v, verb), fmt.Sprintf(verb, struct{ Secret, secret any }{v, v}))
		shown("a connection under "+verb, fmt.Sprintf(verb, holder))
	}
	for _, l := range []struct {
		name, want string
		handler    func(io.Writer) slog.Handler
	}{
		{"text", ` secret=[redacted] `, func(w io.Writer) slog.Handler { return slog.NewTextHandler(w, nil) }},
		{"JSON", `"secret":"[redacted]",`, func(w io.Writer) slog.Handler { return slog.NewJSONHandler(w, nil) }},
	} {
		var out bytes.Buffer
		slog.New(l.handler(&out)).Info("signed in", "secret", v, "session", struct{ Secret any }{v})
		shown(l.name+" logging", out.String())
		if !strings.Contains(out.String(), l.want) {
			t.Errorf("%s logging writes %q, want it to hold %q", l.name, out.String(), l.want)
		}
	}
}
