package ops

import (
	"bytes"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/pkg/resources"
)

// codec is what the generator writes for a struct.
type codec interface {
	DecodeWire(b []byte, v uint32) (int, error)
	EncodeWire(v uint32, out *resources.Buf) error
}

// vector is one golden message of the suite: a request or a reply of a row,
// and the struct its fields make, read off its bytes by hand.
type vector struct {
	row     string // the row's name in Table
	reply   bool
	file    string // in wire's golden directory, from the SMB2 header on
	dialect uint32 // the version its row codes it at
	want    codec
}

// spnego is the reference server's security buffer, which offers Kerberos and
// NTLM. It is the same in each of its NEGOTIATE replies.
var spnego = unhex("605e06062b0601050502a0543052a024302206092a864882f712010202" +
	"06092a864886f712010202060a2b06010401823702020aa32a3028a0261b24" +
	"6e6f745f646566696e65645f696e5f5246433431373840706c656173655f69676e6f7265")

// ntlmFirst is a client's first token, SPNEGO's around an NTLM NEGOTIATE. It is the
// same in each of its sign-ins with NTLM.
var ntlmFirst = unhex("604806062b0601050502a03e303ca00e300c060a2b06010401823702020aa22a04284e544c4d53535000010000001582086200000000280000000000" +
	"000028000000060100000000000f")

func unhex(s string) []byte {
	b, err := hex.DecodeString(s)
	if err != nil {
		panic(err)
	}
	return b
}

func id16(s string) [16]byte { return [16]byte(unhex(s)) }

// sambaReply is a NEGOTIATE reply of the reference server, whose GUID is its
// NetBIOS name, "ref".
func sambaReply(dialect uint16, capabilities uint32, at uint64, cs ...negotiateContext) *negotiateResponse {
	return &negotiateResponse{
		SecurityMode: 1, DialectRevision: dialect, ServerGUID: id16("72656600000000000000000000000000"),
		Capabilities: capabilities, MaxTransactSize: 0x800000, MaxReadSize: 0x800000, MaxWriteSize: 0x800000,
		SystemTime: at, SecurityBuffer: spnego, Contexts: cs,
	}
}

// vectors is the codec's golden suite: the reference server's captured
// messages, and one more of each kind for every row Table gains.
var vectors = []vector{
	{"NEGOTIATE", false, "samba-session-negotiate210-request", 0, &negotiateRequest{
		SecurityMode: 3, ClientGUID: id16("634c3de91eeae64ba7d1b6c570354d0e"), Dialects: []uint16{0x0202, 0x0210},
	}},
	{"NEGOTIATE", false, "samba-session-negotiate300-request", 0, &negotiateRequest{
		SecurityMode: 3, Capabilities: 0x7f, ClientGUID: id16("c0db772eaa0361419c69f901f58a5466"), Dialects: []uint16{0x0202, 0x0210, 0x0300},
	}},
	{"NEGOTIATE", false, "samba-session-negotiate302-request", 0, &negotiateRequest{
		SecurityMode: 3, Capabilities: 0x7f, ClientGUID: id16("2b6b4631167e874aad75fa95d7324327"), Dialects: []uint16{0x0202, 0x0210, 0x0300, 0x0302},
	}},
	{"NEGOTIATE", false, "samba-session-negotiate311-request", 0, &negotiateRequest{
		SecurityMode: 3, Capabilities: 0x7f, ClientGUID: id16("0c29424ab1814b43aea77461f0160662"),
		Dialects: []uint16{0x0202, 0x0210, 0x0300, 0x0302, 0x0311},
		Contexts: []negotiateContext{
			{ContextType: 1, Preauth: preauthCapabilities{HashAlgorithms: []uint16{1}, Salt: unhex("702c8fdb23edd1fc68651ee26d25b4b34aac97cb94c9ab052cd374025aff4844")}},
			{ContextType: 2, Encryption: encryptionCapabilities{Ciphers: []uint16{2, 1, 4, 3}}},
			{ContextType: 8, Signing: signingCapabilities{Algorithms: []uint16{2, 1, 0}}},
			{ContextType: 5, Data: []byte("r\x00e\x00f\x00.\x00d\x00i\x00t\x00t\x00o\x00f\x00s\x00.\x00a\x00d\x00")},
			{ContextType: 0x0100, Data: unhex("93ad25509cb411e7b42383de968bcd7c")}, // POSIX extensions, which this server does not know
		},
	}},
	{"NEGOTIATE", true, "samba-session-negotiate210-reply", 0x0210, sambaReply(0x0210, 0x07, 0x01dd932a495f9a84)},
	{"NEGOTIATE", true, "samba-session-negotiate300-reply", 0x0300, sambaReply(0x0300, 0x4f, 0x01dd932a49711296)},
	{"NEGOTIATE", true, "samba-session-negotiate302-reply", 0x0302, sambaReply(0x0302, 0x4f, 0x01dd932a497c5da4)},
	{"NEGOTIATE", true, "samba-session-negotiate311-reply", 0x0311, sambaReply(0x0311, 0x0f, 0x01dd932a4987b910,
		negotiateContext{ContextType: 1, Preauth: preauthCapabilities{HashAlgorithms: []uint16{1}, Salt: unhex("c0fe76ba69881a91fd02746038b24034d0a5d157902ac533dfaf0c31adce1826")}},
		negotiateContext{ContextType: 2, Encryption: encryptionCapabilities{Ciphers: []uint16{2}}},
		negotiateContext{ContextType: 8, Signing: signingCapabilities{Algorithms: []uint16{2}}},
	)},
	{"MULTI_PROTOCOL_NEGOTIATE", true, "multi-protocol-negotiate-reply", 0, sambaReply(0x02FF, 0x07, 0x01dd932a4993a446)},
	{"SESSION_SETUP", false, "samba-session-setup-ntlmnegotiate-request", 0x0311, &sessionSetupRequest{SecurityMode: 3, Capabilities: 1, SecurityBuffer: ntlmFirst}},
	{"SESSION_SETUP", false, "samba-session-setup-bind-request", 0x0311, &sessionSetupRequest{Flags: 1, SecurityMode: 3, SecurityBuffer: ntlmFirst}},
	{"SESSION_SETUP", true, "samba-session-setup-ntlmauthenticate-reply", 0x0311, &sessionSetupResponse{
		SecurityBuffer: unhex("a11b3019a0030a0100a312041001000000d5463fd36246adde00000000"),
	}},
	{"LOGOFF", false, "samba-session-logoff-request", 0x0311, &logoffRequest{}},
	{"LOGOFF", true, "samba-session-logoff-reply", 0x0311, &logoffResponse{}},
	{"IOCTL", false, "samba-ioctl-validatenegotiate-request", 0x0302, &ioctlRequest{
		CtlCode: 0x00140204, Persistent: 0xFFFFFFFFFFFFFFFF, Volatile: 0xFFFFFFFFFFFFFFFF, OutputOffset: 0x78, MaxOutputResponse: 24, Flags: 1,
		Input: unhex("7f00000046e79763790292449522" + "6fa136491bf40300020000030203"),
	}},
	{"IOCTL", false, "samba-ioctl-allocatedranges-request", 0x0311, &ioctlRequest{
		CtlCode: 0x000940CF, Persistent: 0xc9a9004b, Volatile: 0x6a559b2e, MaxOutputResponse: 1024, Flags: 1, Input: unhex("00000000000000000000000000000000"),
	}},
	{"IOCTL", true, "samba-ioctl-validatenegotiate-reply", 0x0302, &ioctlResponse{
		CtlCode: 0x00140204, Persistent: 0xFFFFFFFFFFFFFFFF, Volatile: 0xFFFFFFFFFFFFFFFF, InputOffset: 0x70,
		Output: unhex("4f0000007265660000000000000000000000000001000203"),
	}},
	{"ECHO", false, "samba-session-echo-request", 0x0311, &echoRequest{}},
	{"ECHO", true, "samba-session-echo-reply", 0x0311, &echoResponse{}},
}

// golden reads one of wire's golden messages.
func golden(t testing.TB, name string) []byte {
	t.Helper()
	data, err := os.ReadFile("../wire/testdata/golden/" + name + ".hex")
	if err != nil {
		t.Fatal(err)
	}
	var digits strings.Builder
	for line := range strings.Lines(string(data)) {
		line, _, _ = strings.Cut(line, "#")
		digits.WriteString(strings.Join(strings.Fields(line), ""))
	}
	b, err := hex.DecodeString(digits.String())
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return b
}

// fresh is a zero value of c's struct.
func fresh(c codec) codec { return reflect.New(reflect.TypeOf(c).Elem()).Interface().(codec) }

// Each vector's bytes past its header decode, whole, to its fields, and its
// fields encode to those bytes (RFC 20 section 5.4).
func TestGoldenVectors(t *testing.T) {
	for _, v := range vectors {
		body := golden(t, v.file)[64:]
		got := fresh(v.want)
		if n, err := got.DecodeWire(body, v.dialect); err != nil || n != len(body) || !reflect.DeepEqual(got, v.want) {
			t.Errorf("%s decodes to\n%+v (%d of %d bytes, %v)\nwant\n%+v", v.file, got, n, len(body), err, v.want)
		}
		var out resources.Buf
		if err := v.want.EncodeWire(v.dialect, &out); err != nil || !bytes.Equal(out.B, body) {
			t.Errorf("%s: its fields encode to\n%x (%v)\nwant\n%x", v.file, out.B, err, body)
		}
	}
}

// Every row of the table has a vector of its request and one of its reply, so
// a command joins the table with its codec held to bytes this codec did not
// write (RFC 20 section 5.4). The operation of an SMB1 message, past the 16
// bits of SMB2's commands, has no request of this codec's.
func TestEveryRowHasItsVectors(t *testing.T) {
	type kind struct {
		row   string
		reply bool
	}
	have := map[kind]bool{}
	for _, v := range vectors {
		have[kind{v.row, v.reply}] = true
	}
	ops := Table(&Handlers{}).Ops
	if len(ops) == 0 {
		t.Fatal("the table has no row")
	}
	for _, op := range ops {
		if op.Code <= 0xFFFF && !have[kind{op.Name, false}] {
			t.Errorf("%s has no golden request in vectors", op.Name)
		}
		if !have[kind{op.Name, true}] {
			t.Errorf("%s has no golden reply in vectors", op.Name)
		}
	}
}

// A NEGOTIATE cut short anywhere, or one whose counts, offsets or lengths
// point past its end, is refused, and nothing past the message is read.
func TestANegotiateCutShortIsRefused(t *testing.T) {
	whole := golden(t, "samba-session-negotiate311-request")[64:]
	for n := range whole {
		b := bytes.Clone(whole[:n]) // its own array, so a read past n panics
		if _, err := new(negotiateRequest).DecodeWire(b[:n:n], 0); err == nil {
			t.Errorf("the first %d of %d bytes decode", n, len(whole))
		}
	}
	for _, c := range []struct {
		name string
		at   int
		v    byte
	}{
		{"a dialect count past the message", 2, 0xFF},
		{"a context count past the list", 32, 6},
		{"a context offset past the message", 29, 0xFF},
		{"a context offset off its alignment", 28, 0x71},
		{"a hash count past its context", 56, 0x20},
		{"a salt past its context", 58, 0x21},
		{"a cipher count past its context", 104, 5},
		{"a signing count past its context", 128, 4},
		{"a context's data past the message", 139, 0xFF},
	} {
		b := bytes.Clone(whole)
		b[c.at] = c.v
		if _, err := new(negotiateRequest).DecodeWire(b, 0); err == nil {
			t.Errorf("%s decodes", c.name)
		}
	}
}

// setups is every SESSION_SETUP message of a sign-in the reference server took, and
// those of the connection Microsoft publishes byte for byte, but for a refusal,
// whose body is the ERROR response's.
func setups(t *testing.T) map[string][]byte {
	t.Helper()
	all := map[string][]byte{}
	files, err := filepath.Glob("../wire/testdata/golden/samba-session-setup-*.hex")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		name := strings.TrimSuffix(filepath.Base(f), ".hex")
		if name != "samba-session-setup-wrongpassword-reply" {
			all[name] = golden(t, name)
		}
	}
	data, err := os.ReadFile("../protocol/testdata/preauth.txt")
	if err != nil {
		t.Fatal(err)
	}
	for line := range strings.Lines(string(data)) {
		if name, rest, _ := strings.Cut(line, ": "); strings.HasPrefix(name, "session setup ") {
			msg, _, _ := strings.Cut(rest, " ")
			all[fmt.Sprintf("microsoft's %s, %d bytes", name, len(msg)/2)] = unhex(msg)
		}
	}
	return all
}

// Each captured or published message of a sign-in holds its token whole, up to its
// end, and encodes to its own bytes. The token starts at byte 88 of a request and at
// byte 72 of a response (MS-SMB2 2.2.5, 2.2.6).
func TestASetupsTokenIsTheRestOfItsMessage(t *testing.T) {
	all := setups(t)
	if len(all) < 14 {
		t.Fatalf("%d messages, want the 11 captured and the 3 published", len(all))
	}
	for name, msg := range all {
		req, resp := &sessionSetupRequest{}, &sessionSetupResponse{}
		c, token, at := codec(req), &req.SecurityBuffer, 88
		if msg[16]&1 != 0 { // SMB2_FLAGS_SERVER_TO_REDIR
			c, token, at = resp, &resp.SecurityBuffer, 72
		}
		if n, err := c.DecodeWire(msg[64:], 0x0311); err != nil || n != len(msg)-64 || !bytes.Equal(*token, msg[at:]) {
			t.Errorf("%s decodes to a token of %d bytes (%d of %d, %v), want the %d from byte %d on", name, len(*token), n, len(msg)-64, err, len(msg)-at, at)
		}
		var out resources.Buf
		if err := c.EncodeWire(0x0311, &out); err != nil || !bytes.Equal(out.B, msg[64:]) {
			t.Errorf("%s: its fields encode to\n%x (%v)\nwant\n%x", name, out.B, err, msg[64:])
		}
	}
}

// A SESSION_SETUP cut short anywhere, or one whose token is said to lie past its
// end, is refused, and nothing past the message is read.
func TestASetupCutShortIsRefused(t *testing.T) {
	for _, m := range []struct {
		file   string
		into   codec
		offset int // of its SecurityBufferOffset, SecurityBufferLength after it
	}{
		{"samba-session-setup-ntlmnegotiate-request", &sessionSetupRequest{}, 12},
		{"samba-session-setup-ntlmnegotiate-reply", &sessionSetupResponse{}, 4},
	} {
		whole := golden(t, m.file)[64:]
		for n := range whole {
			b := bytes.Clone(whole[:n]) // its own array, so a read past n panics
			if _, err := fresh(m.into).DecodeWire(b[:n:n], 0x0311); err == nil {
				t.Errorf("the first %d of %d bytes of %s decode", n, len(whole), m.file)
			}
		}
		for name, at := range map[string]int{"starts a byte late": m.offset, "is a byte longer": m.offset + 2} {
			b := bytes.Clone(whole)
			b[at]++
			if _, err := fresh(m.into).DecodeWire(b, 0x0311); err == nil {
				t.Errorf("%s decodes where its token %s", m.file, name)
			}
		}
	}
}

// dialects are the versions FuzzCodec codes at: none, and each RFC 22 section
// 3.1 serves.
var dialects = []uint32{0, 0x0210, 0x0300, 0x0302, 0x0311}

// FuzzCodec decodes an input's bytes past its first two as the struct its
// first picks among the vectors', at the dialect its second picks: what
// decodes takes no more than the bytes, and re-encodes to bytes that decode,
// whole, to the same value (RFC 20 section 5.4). Seeded with every vector at
// every dialect. A round trip alone passes where encoder and decoder share a
// bug: the runtime is held to a second decoder by wire's own FuzzCodec, and
// these structs' bytes by TestGoldenVectors.
func FuzzCodec(f *testing.F) {
	for i, v := range vectors {
		for d := range dialects {
			f.Add(append([]byte{byte(i), byte(d)}, golden(f, v.file)[64:]...))
		}
	}
	f.Fuzz(func(t *testing.T, in []byte) {
		if len(in) < 2 {
			return
		}
		pick, v, b := vectors[int(in[0])%len(vectors)].want, dialects[int(in[1])%len(dialects)], in[2:]
		got := fresh(pick)
		n, err := got.DecodeWire(b, v)
		if err != nil {
			return
		}
		if n < 0 || n > len(b) {
			t.Fatalf("%T: took %d bytes of %d", got, n, len(b))
		}
		out := &resources.Buf{}
		if err := got.EncodeWire(v, out); err != nil {
			t.Fatalf("%T: a decoded value does not encode: %v", got, err)
		}
		again := fresh(pick)
		if m, err := again.DecodeWire(out.B, v); err != nil || m != len(out.B) || !reflect.DeepEqual(again, got) {
			t.Fatalf("%T: %+v encodes to %x, which reads back as %+v (%d of %d bytes, %v)", got, got, out.B, again, m, len(out.B), err)
		}
	})
}
