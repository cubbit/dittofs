//go:build kerberos

package node_test

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jcmturner/gokrb5/v8/iana/etypeID"
	"github.com/jcmturner/gokrb5/v8/messages"
	"github.com/jcmturner/gokrb5/v8/types"

	"github.com/cubbit/dittofs/internal/adapter/gss"
	"github.com/cubbit/dittofs/internal/node/nodetest"
	"github.com/cubbit/dittofs/pkg/identity/identitytest"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// The flags byte MIT's gss-sample programs put before each token's length
// (src/appl/gss-sample/gss-misc.h), and the length's width.
const (
	sampleNoop        byte = 1 << 0
	sampleContext     byte = 1 << 1
	sampleMIC         byte = 1 << 3
	sampleContextNext byte = 1 << 4
	sampleWrapped     byte = 1 << 5
	sampleSendMIC     byte = 1 << 7
	sampleFlagsLen         = 1
	sampleLenWidth         = 4       // the token's big-endian length
	sampleMaxToken         = 1 << 16 // far above any token of this exchange
)

// The parts of MIT's credential cache format, version 4
// (doc/formats/ccache_file_format.rst), this test writes.
const (
	ccacheVersion4   uint16 = 0x0504
	ntPrincipal      int32  = 1 // KRB5_NT_PRINCIPAL
	ccacheNone              = 0 // header tags, ticket flags, addresses, authdata, second ticket: none
	ccacheNotSessKey byte   = 0 // is_skey: the ticket is not user-to-user
)

// mitInitiatorMessage is the message gss-client wraps and asks a MIC of.
const mitInitiatorMessage = "hello from MIT"

// MIT's own GSS initiator, its gss-sample client, sets up a context with the
// node's Kerberos acceptor, the mechanism an NFS INIT runs, then wraps a
// message the acceptor unwraps and checks the MIC the acceptor answers. One
// row asks for mutual authentication, as gss-client does by default; the
// other asks for none, nor replay detection, as rpc.gssd does. Catches an
// AP-REP MIT's initiator refuses, an AP-REP sent to an initiator that asked
// for none, which rpc.gssd takes for a failed context so no sec=krb5 mount
// completes, and per-message tokens MIT cannot read; gokrb5's initiator,
// which every other row drives, hides all three.
func TestMITInitiatorSetsUpAContext(t *testing.T) {
	client, err := exec.LookPath("gss-client")
	if err != nil {
		if os.Getenv("CI") != "" {
			t.Fatalf("gss-client, MIT's GSS sample client, is not on the PATH: %v", err)
		}
		t.Skip("gss-client, MIT's GSS sample client (Debian krb5-gss-samples), is not on the PATH")
	}
	realm := identitytest.NewRealm(gssRealmName, nfsService)
	g := newGSSNodeWith(t, realm.Keytab(), nodetest.StartAt(time.Now()))
	env := mitCache(t, realm)
	for _, row := range []struct {
		name string
		args []string
	}{
		{name: "mutual authentication, gss-client's default"},
		{name: "no mutual authentication or replay detection, rpc.gssd's flags", args: []string{"-nomutual", "-noreplay"}},
	} {
		t.Run(row.name, func(t *testing.T) {
			l, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = l.Close() })
			type served struct {
				msgs []string
				err  error
			}
			done := make(chan served, 1)
			go func() {
				msgs, err := serveSample(l, g.h.Node().Service())
				done <- served{msgs, err}
			}()
			args := append([]string{"-port", strconv.Itoa(l.Addr().(*net.TCPAddr).Port), "-mech", "{ 1 2 840 113554 1 2 2 }"}, row.args...)
			cmd := exec.CommandContext(gssWithin(t), client, append(args, "127.0.0.1", "nfs@nas.test", mitInitiatorMessage)...)
			cmd.Env = env
			out, err := cmd.CombinedOutput()
			if err != nil || !strings.Contains(string(out), "Signature verified.") {
				t.Errorf("gss-client = %v, want it to verify the acceptor's MIC; it wrote:\n%s", err, out)
			}
			_ = l.Close() // ends an Accept no client reached
			s := <-done
			if s.err != nil || !slices.Equal(s.msgs, []string{mitInitiatorMessage}) {
				t.Errorf("the acceptor = %q, %v; want gss-client's one message %q unwrapped", s.msgs, s.err, mitInitiatorMessage)
			}
		})
	}
}

// mitCache writes, under a directory of the test's, a krb5.conf naming the
// realm and a credential cache holding bob's ticket for nfs/ from realm, and
// answers the environment that points MIT's library at both. The cached
// ticket is all the initiator needs, so no KDC runs.
func mitCache(t *testing.T, realm *identitytest.Realm) []string {
	t.Helper()
	dir := t.TempDir()
	conf := filepath.Join(dir, "krb5.conf")
	text := fmt.Sprintf("[libdefaults]\n default_realm = %[1]s\n dns_lookup_kdc = false\n dns_lookup_realm = false\n"+
		" dns_canonicalize_hostname = false\n rdns = false\n[domain_realm]\n nas.test = %[1]s\n", gssRealmName)
	if err := os.WriteFile(conf, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}

	now := time.Now().Truncate(time.Second)
	end := now.Add(time.Hour)
	session := identitytest.NewKey(etypeID.AES256_CTS_HMAC_SHA1_96)
	var req messages.APReq
	if err := req.Unmarshal(realm.Ticket(identitytest.TicketOpts{Client: "bob", Service: nfsService, Now: now, End: end, Session: session})); err != nil {
		t.Fatal(err)
	}
	tkt, err := req.Ticket.Marshal()
	if err != nil {
		t.Fatal(err)
	}

	bob := types.NewPrincipalName(ntPrincipal, "bob")
	nfs := types.NewPrincipalName(ntPrincipal, nfsService)
	b := binary.BigEndian.AppendUint16(nil, ccacheVersion4)
	b = binary.BigEndian.AppendUint16(b, ccacheNone)
	b = appendPrincipal(b, bob) // the cache's default principal
	b = appendPrincipal(b, bob)
	b = appendPrincipal(b, nfs)
	b = binary.BigEndian.AppendUint16(b, uint16(session.KeyType))
	b = appendCounted(b, session.KeyValue)
	for _, at := range []time.Time{now, now, end, end} { // authtime, starttime, endtime, renew_till
		b = binary.BigEndian.AppendUint32(b, uint32(at.Unix()))
	}
	b = append(b, ccacheNotSessKey)
	for range 3 { // ticket_flags, addresses, authdata
		b = binary.BigEndian.AppendUint32(b, ccacheNone)
	}
	b = appendCounted(b, tkt)
	b = binary.BigEndian.AppendUint32(b, ccacheNone)
	cc := filepath.Join(dir, "ccache")
	if err := os.WriteFile(cc, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return append(os.Environ(), "KRB5_CONFIG="+conf, "KRB5CCNAME=FILE:"+cc)
}

// appendPrincipal appends p, of the test realm, in the cache's principal
// encoding: its name type, its component count, the realm and each
// component.
func appendPrincipal(b []byte, p types.PrincipalName) []byte {
	b = binary.BigEndian.AppendUint32(b, uint32(p.NameType))
	b = binary.BigEndian.AppendUint32(b, uint32(len(p.NameString)))
	b = appendCounted(b, []byte(gssRealmName))
	for _, c := range p.NameString {
		b = appendCounted(b, []byte(c))
	}
	return b
}

// appendCounted appends v after its big-endian 32-bit length.
func appendCounted(b, v []byte) []byte {
	return append(binary.BigEndian.AppendUint32(b, uint32(len(v))), v...)
}

// serveSample answers one gss-sample client on l as MIT's gss-server does:
// its context token through the Kerberos mechanism over svc, the
// mechanism's token sent back only when there is one, then each data token
// unwrapped and, when asked, answered with a MIC of its message, until the
// client's closing no-op. It answers the messages it unwrapped.
func serveSample(l net.Listener, svc vfs.Service) ([]string, error) {
	c, err := l.Accept()
	if err != nil {
		return nil, err
	}
	defer c.Close()
	r := bufio.NewReader(c)
	if flags, _, err := readSample(r); err != nil || flags != sampleNoop|sampleContextNext {
		return nil, fmt.Errorf("the client's first token: flags %#x, %v; want NOOP|CONTEXT_NEXT", flags, err)
	}
	_, tok, err := readSample(r)
	if err != nil {
		return nil, err
	}
	mech := gss.Kerberos(svc, vfs.SignInStep{Service: vfs.ServiceNFS, Transport: vfs.TransportNFS, Client: netip.MustParseAddr("127.0.0.1")})
	out, done, err := mech.Step(context.Background(), tok)
	if err != nil || !done {
		return nil, fmt.Errorf("the acceptor's Step: done %v, %w", done, err)
	}
	if len(out) > 0 {
		if err := writeSample(c, sampleContext, out); err != nil {
			return nil, err
		}
	}
	ctx := mech.Context()
	var msgs []string
	for {
		flags, tok, err := readSample(r)
		if err != nil {
			return msgs, err
		}
		if flags&sampleNoop != 0 {
			return msgs, nil
		}
		msg := tok
		if flags&sampleWrapped != 0 {
			if msg, err = ctx.Unwrap(tok); err != nil {
				return msgs, fmt.Errorf("unwrap the client's token: %w", err)
			}
		}
		msgs = append(msgs, string(msg))
		if flags&sampleSendMIC != 0 {
			mic, err := ctx.MIC(msg)
			if err != nil {
				return msgs, err
			}
			if err := writeSample(c, sampleMIC, mic); err != nil {
				return msgs, err
			}
		}
	}
}

// readSample reads one gss-sample token: its flags and its body.
func readSample(r io.Reader) (byte, []byte, error) {
	var h [sampleFlagsLen + sampleLenWidth]byte
	if _, err := io.ReadFull(r, h[:]); err != nil {
		return 0, nil, err
	}
	n := binary.BigEndian.Uint32(h[sampleFlagsLen:])
	if n > sampleMaxToken {
		return 0, nil, errors.New("a token past the bound")
	}
	b := make([]byte, n)
	_, err := io.ReadFull(r, b)
	return h[0], b, err
}

// writeSample writes tok as one gss-sample token flagged flags.
func writeSample(w io.Writer, flags byte, tok []byte) error {
	b := binary.BigEndian.AppendUint32([]byte{flags}, uint32(len(tok)))
	_, err := w.Write(append(b, tok...))
	return err
}
