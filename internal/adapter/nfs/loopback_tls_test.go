package nfs

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfsclient"
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/pkg/adapter"
	"github.com/cubbit/dittofs/pkg/adapter/settings"
	"github.com/cubbit/dittofs/pkg/metrics"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest/memory"
)

const (
	// authTLS is the AUTH_TLS flavour, the upgrade probe's credential (RFC
	// 9289 section 4.1).
	authTLS = 7
	// sunrpc is the ALPN protocol an NFS over TLS connection offers (RFC
	// 9289 section 5).
	sunrpc = "sunrpc"
)

// genCert answers a certificate for the name localhost and the key that
// signs it: self-signed where parent is nil, else signed by parent with
// parentKey; a CA where ca is true, else a server certificate where client is
// false and a client certificate where it is true. serial numbers the
// certificates of one test apart.
func genCert(
	t *testing.T, serial int64,
	parent *x509.Certificate, parentKey *ecdsa.PrivateKey,
	ca, client bool,
) (*x509.Certificate, *ecdsa.PrivateKey) {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(serial),
		Subject:      pkix.Name{CommonName: "localhost"},
		DNSNames:     []string{"localhost"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		// The Go that builds here writes the basicConstraints extension only
		// when the template marks them valid, so a CA without this field is
		// issued with no cA bit and can sign no certificate.
		BasicConstraintsValid: true,
	}
	switch {
	case ca:
		tmpl.IsCA = true
		tmpl.KeyUsage = x509.KeyUsageCertSign
	case client:
		tmpl.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}
	}

	cert, signKey := tmpl, key
	if parent != nil {
		cert, signKey = parent, parentKey
	}

	der, err := x509.CreateCertificate(rand.Reader, tmpl, cert, &key.PublicKey, signKey)
	if err != nil {
		t.Fatal(err)
	}

	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}

	return leaf, key
}

// writePEM writes der as one PEM block of kind at path.
func writePEM(t *testing.T, path, kind string, der []byte) {
	t.Helper()

	pemBytes := pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: der})
	if err := os.WriteFile(path, pemBytes, 0o600); err != nil {
		t.Fatal(err)
	}
}

// writePair writes a self-signed certificate for localhost and its key under
// t.TempDir(), distinct from every other pair by serial: the files a TLS
// setting names, whose paths a rotation rewrites. It answers them with the
// certificate the pair holds.
func writePair(t *testing.T, serial int64) (certFile, keyFile string, leaf *x509.Certificate) {
	t.Helper()

	leaf, key := genCert(t, serial, nil, nil, false, false)

	dir := t.TempDir()
	certFile, keyFile = filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")
	writePEM(t, certFile, "CERTIFICATE", leaf.Raw)

	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	writePEM(t, keyFile, "EC PRIVATE KEY", keyDER)

	return certFile, keyFile, leaf
}

// writeCA writes a self-signed CA under t.TempDir(), distinct from every
// other by serial: the file a TLS setting's client CA names, whose path a
// rotation rewrites. It answers with the file, the certificate and the key
// that sign the clients' certificates.
func writeCA(t *testing.T, serial int64) (string, *x509.Certificate, *ecdsa.PrivateKey) {
	t.Helper()

	file := filepath.Join(t.TempDir(), "ca.pem")
	ca, key := genCert(t, serial, nil, nil, true, false)
	writePEM(t, file, "CERTIFICATE", ca.Raw)

	return file, ca, key
}

// certOf is a client certificate for localhost signed by ca with caKey.
func certOf(
	t *testing.T,
	ca *x509.Certificate,
	caKey *ecdsa.PrivateKey,
	serial int64,
) *tls.Certificate {
	t.Helper()

	leaf, key := genCert(t, serial, ca, caKey, false, true)

	return &tls.Certificate{Certificate: [][]byte{leaf.Raw}, PrivateKey: key}
}

// tlsSettings is the default NFS settings with a fresh certificate and key
// under t.TempDir() and mode's TLS setting over them, which extra may still
// change, a client CA among them. It answers the settings and the certificate
// the pair holds.
func tlsSettings(
	t *testing.T,
	mode string,
	extra func(*settings.TLS),
) (settings.NFS, *x509.Certificate) {
	t.Helper()

	certFile, keyFile, leaf := writePair(t, 1)
	set := settings.TLS{Mode: mode, CertFile: certFile, KeyFile: keyFile}
	if extra != nil {
		extra(&set)
	}

	s := nfsSettings(allVersions)
	s.TLS = set

	return s, leaf
}

// clientCfg is the configuration a client upgrades with: it trusts the server
// certificate leaf over the name localhost and offers the sunrpc protocol,
// presenting cert where one is given.
func clientCfg(leaf *x509.Certificate, cert *tls.Certificate) *tls.Config {
	pool := x509.NewCertPool()
	pool.AddCert(leaf)

	cfg := &tls.Config{RootCAs: pool, ServerName: "localhost", NextProtos: []string{sunrpc}}
	if cert != nil {
		cfg.Certificates = []tls.Certificate{*cert}
	}

	return cfg
}

// nfsAddr is srv's nfs address over tcp.
func nfsAddr(t *testing.T, srv adapter.Adapter) netip.AddrPort {
	t.Helper()

	addrs := srv.Addrs()[adapter.Socket{Service: "nfs", Network: "tcp"}]
	if len(addrs) == 0 {
		t.Fatal("no address serves nfs over tcp")
	}

	return addrs[0]
}

// connGauge is the open adapter_connections count of state under the nfs3
// label, which recorded cannot read: it sums counters and histograms, and
// this series is a gauge (RFC 20 section 10.1).
func connGauge(t *testing.T, m *metrics.Registry, state string) float64 {
	t.Helper()

	mfs, err := m.Registry().Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, mf := range mfs {
		if mf.GetName() != "dittofs_adapter_connections" {
			continue
		}
		for _, mt := range mf.GetMetric() {
			var proto, got string
			for _, lp := range mt.GetLabel() {
				switch lp.GetName() {
				case "protocol":
					proto = lp.GetValue()
				case "state":
					got = lp.GetValue()
				}
			}
			if proto == "nfs3" && got == state {
				return mt.GetGauge().GetValue()
			}
		}
	}

	return 0
}

// waitGauge waits for the open-connections gauge of state to reach want: a
// close's teardown moves it after the client has read the socket's end, so
// the assertion polls the real condition, a bounded wait and never a sleep
// alone.
func waitGauge(t *testing.T, m *metrics.Registry, state string, want float64) {
	t.Helper()

	for range 2000 {
		if connGauge(t, m, state) == want {
			return
		}
		time.Sleep(time.Millisecond)
	}

	t.Errorf("the %s gauge held %v, want %v", state, connGauge(t, m, state), want)
}

// recordingConn is a pass-through wrapper around a dialed connection that
// keeps every byte Read carried: it answers nothing in anyone's place, so
// what it holds tells where the server's bytes turned from RPC records to
// TLS ones.
type recordingConn struct {
	net.Conn
	mu    sync.Mutex
	reads []byte
}

func (c *recordingConn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)

	c.mu.Lock()
	c.reads = append(c.reads, b[:n]...)
	c.mu.Unlock()

	return n, err
}

// readAll is what the server wrote and Read carried, until now.
func (c *recordingConn) readAll() []byte {
	c.mu.Lock()
	defer c.mu.Unlock()

	return append([]byte(nil), c.reads...)
}

// probeCall is the upgrade probe: a NULL of the NFS program whose credential
// is AUTH_TLS with no body and whose verifier is AUTH_NONE with no body (RFC
// 9289 section 4.1).
func probeCall() nfsclient.Call {
	return nfsclient.Call{Prog: progNFS, Vers: 3, Cred: nfsclient.Auth{Flavour: authTLS}}
}

// starttlsReply is the bytes of the probe's accepted reply, the verifier the
// upgrade rides: an AUTH_NONE verifier whose body is STARTTLS, then SUCCESS,
// under the transaction ID xid (RFC 9289 section 4.1). It is what the wire
// package's AppendAcceptedStartTLS writes, spelled once here since a test of
// the adapter must read the reply rather than call its writer.
func starttlsReply(xid uint32) []byte {
	return append(append(words(xid, 1, 0, 0, 8), []byte("STARTTLS")...), words(0)...)
}

// replayingTLS serves the replay harness's tables with a live TLS holder in
// place of no supplier: NFSv3's NULL a cacheable mutating row, shaped by
// shape, over the range versions, whose connections' stages read the
// configuration the TLS setting names. It answers the service whose Mutations
// the row fills, the deps holding the metrics, and the server itself.
func replayingTLS(
	t *testing.T, versions settings.VersionRange, set settings.TLS, shape func(*replayShape),
) (*memory.Service, adapter.Deps, *core.Server) {
	t.Helper()

	d := leakChecked(t)
	mem := d.VFS.(*memory.Service)
	h := handlers(d)
	ts := tables(d, h)

	nfs3 := mutatingRow(mem)
	nfs3.Cacheable = true
	nfs3.Versions = core.Range{First: 3, Last: 3}
	ts.V3 = core.NewOpTable(ts.V3.Errors, false, nfs3)
	ts.V3.Protocol = "nfs3"

	s := &replayShape{t: t, mem: mem, ts: &ts, reg: h.Sessions}
	if shape != nil {
		shape(s)
	}

	holder := newTLSConfigs(nil)
	if _, err := holder.load(set); err != nil {
		t.Fatal(err)
	}

	full := nfsSettings(versions)
	full.TLS = set

	srv, err := core.NewServer(d, full, core.Listener{
		Services: []string{"nfs", "mount", "nlm", "nsm"},
		Network:  "tcp",
		Protocol: protocol.New(ts, d.Budgets, s.reg, hostClock{}, protocol.TLSConfigs(holder.get)),
	})
	if err != nil {
		t.Fatal(err)
	}

	start(t, srv)

	return mem, d, srv
}

// heldRow is a mutating NULL that announces itself on started and answers
// only once release closes, so a test holds its request in progress and lets
// it go. It announces every call, so a second call the blocked one's record
// carried reaches it too.
func heldRow(
	mem *memory.Service, started chan<- struct{}, release <-chan struct{},
) *core.Op {
	row := core.Row[void, void](0, "null", core.NeedsNothing,
		func(ctx context.Context, r *core.Request, _ void) (void, error) {
			_, _ = mem.Create(
				ctx,
				r.Call,
				mem.Store.Root,
				[]byte("f"),
				vfs.CreateArgs{Kind: vfs.CreateRegular},
			)

			started <- struct{}{}
			<-release

			return void{}, nil
		})
	row.Versions = core.Range{First: 3, Last: 3}

	return row
}

// The probe upgrades a connection of the opportunistic mode and the port goes
// on serving: the upgrade's reply is the STARTTLS verifier alone, the
// server's bytes after it are a TLS record, not an RPC reply in the clear,
// the negotiated protocol is sunrpc, and a plaintext NULL on another
// connection is still answered (RFC 9289 sections 4.1 and 5).
func TestProbeUpgradesAndServes(t *testing.T) {
	s, leaf := tlsSettings(t, "opportunistic", nil)
	srv := serve(t, leakChecked(t), s)
	addr := nfsAddr(t, srv)

	rec := &recordingConn{Conn: dial(t, srv)}
	c := nfsclient.Over(rec)
	t.Cleanup(func() {
		_ = c.Close()
	})

	if err := c.StartTLS(within(t), clientCfg(leaf, nil)); err != nil {
		t.Fatalf("the upgrade over the probe's reply: %v", err)
	}

	expectReply(t, "a NULL over the upgrade", c, 2, nullCall(), nfsclient.Reply{})

	// The probe's own reply is the 36 bytes of its mark and body. Whatever the
	// server wrote after them cannot parse as an RPC record: it begins with
	// 0x16 0x03, a TLS record's content type and version, whose first word as
	// a record mark names a fragment past the biggest record the peer reads.
	all := rec.readAll()
	if len(all) <= 36 ||
		!bytes.Equal(all[:36], append(words(lastFragment|32), starttlsReply(1)...)) {
		t.Fatalf("the recorder read %x, want the probe's 36-byte reply alone first", all)
	}
	if all[36] != 0x16 || all[37] != 0x03 {
		t.Errorf(
			"the server's bytes after the probe's reply begin %x, want a TLS record 0x16 0x03",
			all[36:38],
		)
	}

	if got := c.ConnectionState().NegotiatedProtocol; got != sunrpc {
		t.Errorf("the upgrade negotiated %q, want %q", got, sunrpc)
	}

	expectReply(
		t,
		"a NULL in the clear on another connection",
		client(t, addr),
		1,
		nullCall(),
		nfsclient.Reply{},
	)
}

// The three TLS modes over their own servers: off answers the probe as any
// flavour it does not serve; opportunistic serves a plaintext NULL and never
// upgrades on its own; require closes a plaintext NULL with no reply (RFC 21
// section 2.2).
func TestTheThreeModes(t *testing.T) {
	t.Run("off answers the probe AUTH_BADCRED", func(t *testing.T) {
		srv := serve(t, leakChecked(t), nfsSettings(allVersions))

		expectReply(t, "the probe under off", client(t, nfsAddr(t, srv)), 1, probeCall(),
			nfsclient.Reply{Denied: true, Stat: authBadCred})
	})

	t.Run("opportunistic serves a plaintext NULL", func(t *testing.T) {
		s, _ := tlsSettings(t, "opportunistic", nil)
		srv := serve(t, leakChecked(t), s)

		expectReply(
			t,
			"the NULL in the clear",
			client(t, nfsAddr(t, srv)),
			1,
			nullCall(),
			nfsclient.Reply{},
		)
	})

	t.Run("require closes a plaintext NULL", func(t *testing.T) {
		s, _ := tlsSettings(t, "require", nil)
		srv := serve(t, leakChecked(t), s)
		c := client(t, nfsAddr(t, srv))

		if got, err := c.Do(within(t), nullCall()); !errors.Is(err, io.EOF) {
			t.Errorf("the NULL in the clear answered %+v, %v, want the connection closed", got, err)
		}
	})
}

// Under require an AUTH_TLS credential on any procedure but NULL is answered
// MSG_DENIED AUTH_BADCRED and the connection then closed, so a client that
// misused the probe learns why (RFC 9289 section 4.1, RFC 21 section 2.2). A
// close that raced the reply's write would lose it on some connection, so
// fifty are read.
func TestRequireDeniesAnAUTHTLSCallThenCloses(t *testing.T) {
	s, _ := tlsSettings(t, "require", nil)
	srv := serve(t, leakChecked(t), s)
	addr := nfsAddr(t, srv)

	call := probeCall()
	call.Proc = 1 // GETATTR, a procedure the probe's NULL is not

	for xid := uint32(1); xid <= 50; xid++ {
		c := client(t, addr)
		if err := c.Send(nfsclient.Encode(xid, call)); err != nil {
			t.Fatal(err)
		}

		got, err := c.Read(within(t))
		if err != nil || !bytes.Equal(got, words(xid, 1, 1, 1, authBadCred)) {
			t.Fatalf("connection %d: read %x, %v, want MSG_DENIED AUTH_BADCRED", xid, got, err)
		}

		if got, err := c.Read(within(t)); !errors.Is(err, io.EOF) {
			t.Fatalf("connection %d: after the denial read %x, %v, want the close", xid, got, err)
		}
	}
}

// An AUTH_TLS GETATTR and a plaintext AUTH_SYS GETATTR sent in one write: the
// client reads the denial and then the close, and nothing of the second call.
func TestRequireServesNothingBehindAnAUTHTLSDenial(t *testing.T) {
	s, _ := tlsSettings(t, "require", nil)
	srv := serve(t, leakChecked(t), s)
	addr := nfsAddr(t, srv)

	denied := probeCall()
	denied.Proc = 1

	plain := nullCall()
	plain.Proc, plain.Cred = 1, nfsclient.AuthSys(0, 0)

	for xid := uint32(1); xid <= 50; xid++ {
		first, second := nfsclient.Encode(xid, denied), nfsclient.Encode(xid+1000, plain)
		both := append(words(lastFragment|uint32(len(first))), first...)
		both = append(both, words(lastFragment|uint32(len(second)))...)
		both = append(both, second...)

		c := client(t, addr)
		if err := c.Write(both); err != nil {
			t.Fatal(err)
		}

		got, err := c.Read(within(t))
		if err != nil || !bytes.Equal(got, words(xid, 1, 1, 1, authBadCred)) {
			t.Fatalf("connection %d: read %x, %v, want MSG_DENIED AUTH_BADCRED", xid, got, err)
		}

		if got, err := c.Read(within(t)); !errors.Is(err, io.EOF) {
			t.Fatalf("connection %d: after the denial read %x, %v, want the close", xid, got, err)
		}
	}
}

// Under require every other call in the clear is closed with no reply: nothing
// is served before the upgrade (RFC 21 section 2.2).
func TestRequireClosesAPlaintextCallWithNoReply(t *testing.T) {
	s, _ := tlsSettings(t, "require", nil)
	srv := serve(t, leakChecked(t), s)

	for _, proc := range []uint32{0, 1} {
		call := nullCall()
		call.Proc, call.Cred = proc, nfsclient.AuthSys(0, 0)

		got, err := client(t, nfsAddr(t, srv)).Do(within(t), call)
		if !errors.Is(err, io.EOF) {
			t.Errorf("procedure %d in the clear answered %+v, %v, want the close", proc, got, err)
		}
	}
}

// A client already on TLS that sends AUTH_TLS again is denied and keeps its
// connection, and with it its calls in flight: the close under require is for
// the clear alone (RFC 9289 section 4.1).
func TestAnAUTHTLSCallAfterTheUpgradeKeepsTheConnection(t *testing.T) {
	s, leaf := tlsSettings(t, "require", nil)
	srv := serve(t, leakChecked(t), s)
	c := client(t, nfsAddr(t, srv))

	if err := c.StartTLS(within(t), clientCfg(leaf, nil)); err != nil {
		t.Fatalf("the upgrade: %v", err)
	}

	getattr := probeCall()
	getattr.Proc = 1
	denied := nfsclient.Reply{Denied: true, Stat: authBadCred}

	expectReply(t, "an AUTH_TLS GETATTR over TLS", c, 2, getattr, denied)
	expectReply(t, "a second probe over TLS", c, 3, probeCall(), denied)
	expectReply(t, "a NULL over TLS", c, 4, nullCall(), nfsclient.Reply{})
}

// A probe whose credential body is not empty is refused as the probe's own
// shape demands, and the refusal starts no handshake: the NULL that follows
// on the same connection is answered in the clear (RFC 9289 section 4.1).
func TestRefusedProbeThenPlaintextNull(t *testing.T) {
	s, _ := tlsSettings(t, "opportunistic", nil)
	srv := serve(t, leakChecked(t), s)
	c := client(t, nfsAddr(t, srv))

	probe := probeCall()
	probe.Cred.Body = []byte{9}

	expectReply(t, "the probe of a non-empty credential", c, 1, probe,
		nfsclient.Reply{Denied: true, Stat: authBadCred})
	expectReply(t, "the NULL after the refused probe", c, 2, nullCall(), nfsclient.Reply{})
}

// A probe whose verifier body is not empty is refused as the probe's own
// shape demands, and the refusal starts no handshake: the NULL that follows
// on the same connection is answered in the clear (RFC 9289 section 4.1).
func TestRefusedProbeWithVerifierThenPlaintextNull(t *testing.T) {
	s, _ := tlsSettings(t, "opportunistic", nil)
	srv := serve(t, leakChecked(t), s)
	c := client(t, nfsAddr(t, srv))

	probe := probeCall()
	probe.Verf.Body = []byte{1}

	expectReply(t, "the probe of a non-empty verifier", c, 1, probe,
		nfsclient.Reply{Denied: true, Stat: authBadVerf})
	expectReply(t, "the NULL after the refused probe", c, 2, nullCall(), nfsclient.Reply{})
}

// Under require a refused probe counts as no upgrade: the probe of a
// non-empty credential is answered AUTH_BADCRED, and the NULL after it is
// closed with no reply, since the connection never began an upgrade (RFC 21
// section 2.2, RFC 9289 section 4.1).
func TestRequireRefusedProbeThenPlaintext(t *testing.T) {
	s, _ := tlsSettings(t, "require", nil)
	srv := serve(t, leakChecked(t), s)
	c := client(t, nfsAddr(t, srv))

	probe := probeCall()
	probe.Cred.Body = []byte{9}

	expectReply(t, "the probe of a non-empty credential", c, 1, probe,
		nfsclient.Reply{Denied: true, Stat: authBadCred})

	if got, err := c.Do(within(t), nullCall()); !errors.Is(err, io.EOF) {
		t.Errorf(
			"the NULL after the refused probe answered %+v, %v, want the connection closed",
			got,
			err,
		)
	}
}

// Under require a probe whose row core refuses after admission counts as no
// upgrade: the ask it queued is withdrawn when its call ends refused, so the
// connection reads on in plaintext, and the call after it is closed with no
// reply (RFC 20 section 5.5, RFC 21 section 2.2).
func TestRequireClosesAfterAWithdrawnAsk(t *testing.T) {
	s, _ := tlsSettings(t, "require", nil)
	s.DisabledOperations = []string{"null"}
	srv := serve(t, leakChecked(t), s)
	c := client(t, nfsAddr(t, srv))

	// The probe is answered, by a row the operator switched off: whatever the
	// refusal says, the ask it queued is withdrawn, and only a handshake would
	// count.
	if got, err := c.Do(within(t), probeCall()); err != nil {
		t.Fatalf("the probe of the switched-off row answered %+v, %v", got, err)
	}

	call := nullCall()
	call.Proc = 1 // GETATTR, a procedure the probe's NULL is not

	if got, err := c.Do(within(t), call); !errors.Is(err, io.EOF) {
		t.Errorf(
			"the call in the clear after the withdrawn ask answered %+v, %v, want the connection closed",
			got,
			err,
		)
	}
}

// A probe that arrives behind a call still running is answered AUTH_BADCRED
// while the earlier call is in flight, and no handshake starts: the earlier
// call's reply is written in the clear once its row returns, and the
// connection answers a later NULL too. The probe rides the connection's
// first record alone, whatever order its reader and the blocked call's
// goroutine run in (RFC 21 section 2.2).
func TestProbeBehindAcallStillRunning(t *testing.T) {
	set, _ := tlsSettings(t, "opportunistic", nil)

	started := make(chan struct{}, 4)
	release := make(chan struct{})
	var once sync.Once
	t.Cleanup(func() {
		once.Do(func() {
			close(release)
		})
	})

	mem, _, srv := replayingTLS(t, allVersions, set.TLS, func(s *replayShape) {
		s.ts.V3 = s.replace(s.ts.V3, heldRow(s.mem, started, release))
	})
	c := client(t, serving(t, srv))

	// The blocked call and its probe go out in one write, so the probe cannot
	// arrive after the call's row has answered.
	blocking := call(1, progNFS, 3, 0, none)
	probe := call(2, progNFS, 3, 0, words(authTLS, 0))
	if err := c.Write(append(fragments(blocking, 1), fragments(probe, 1)...)); err != nil {
		t.Fatal(err)
	}

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("the blocked call never reached its row")
	}

	got, err := c.Read(within(t))
	if err != nil || !bytes.Equal(got, words(2, 1, 1, 1, authBadCred)) {
		t.Fatalf("the probe behind the blocked call answered %x, %v, want AUTH_BADCRED", got, err)
	}

	once.Do(func() {
		close(release)
	})

	if got, err := c.Read(within(t)); err != nil || !bytes.Equal(got, words(1, 1, 0, 0, 0, 0)) {
		t.Fatalf("the blocked call's reply was %x, %v, want its accepted success", got, err)
	}

	wantCreates(t, "the blocked call", mem, 1)
	expectReply(t, "a NULL after both", c, 3, nullCall(), nfsclient.Reply{})
}

// A record the router refused still consumed the connection's first-record
// slot: a call of RPC version 3 is answered RPC_MISMATCH, the probe behind it
// in the same write is answered AUTH_BADCRED, never the STARTTLS verifier, and
// the NULL after both is served. The two refusals run in parallel, so either
// reply may be written first; each is searched for by its transaction ID (RFC
// 21 section 2.2).
func TestProbeBehindAnRPCv3Call(t *testing.T) {
	set, _ := tlsSettings(t, "opportunistic", nil)
	_, _, srv := replayingTLS(t, allVersions, set.TLS, nil)
	c := client(t, serving(t, srv))

	vers3 := words(300, 0, 3, progNFS, 3, 0, 0, 0, 0, 0)
	probe := call(301, progNFS, 3, 0, words(authTLS, 0))
	if err := c.Write(append(fragments(vers3, 1), fragments(probe, 1)...)); err != nil {
		t.Fatal(err)
	}

	// Both refusals run in parallel, so either reply may be written first;
	// each is told by its own transaction ID.
	var got300, got301 []byte
	for i := range 2 {
		got, err := c.Read(within(t))
		if err != nil {
			t.Fatalf("reply %d: %v", i, err)
		}

		switch binary.BigEndian.Uint32(got) {
		case 300:
			got300 = got
		case 301:
			got301 = got
		default:
			t.Fatalf("reply %d carries xid %d, want 300 or 301", i, binary.BigEndian.Uint32(got))
		}
	}
	if !bytes.Equal(got300, words(300, 1, 1, rpcMismatch, 2, 2)) {
		t.Errorf("RPC version 3 answered %x, want RPC_MISMATCH 2 to 2", got300)
	}
	if !bytes.Equal(got301, words(301, 1, 1, 1, authBadCred)) {
		t.Errorf("the probe behind the version-3 call answered %x, want AUTH_BADCRED", got301)
	}

	expectReply(t, "a NULL after both", c, 302, nullCall(), nfsclient.Reply{})
}

// A record too short to hold a transaction ID and a message type closes the
// connection with nothing answered, a probe pipelined behind it in the same
// write among it: the record that decodes no header is dropped before the
// reader serves any further record, so the probe is never read and never
// upgraded (RFC 21 section 11.5, RFC 9289 section 4.1).
func TestProbeAfterGarbage(t *testing.T) {
	s, _ := tlsSettings(t, "opportunistic", nil)
	srv := serve(t, leakChecked(t), s)
	c := client(t, nfsAddr(t, srv))

	probe := call(2, progNFS, 3, 0, words(authTLS, 0))
	if err := c.Write(append(fragments(make([]byte, 7), 1), fragments(probe, 1)...)); err != nil {
		t.Fatal(err)
	}

	if got, err := c.Read(within(t)); !errors.Is(err, io.EOF) {
		t.Errorf("after the garbage the connection answered %x, %v, want io.EOF", got, err)
	}
}

// Under off the probe is answered AUTH_BADCRED in the clear and the NULL
// after it is served: nothing of the upgrade path is left open. Three layers
// hold this, the supplier that answers no configuration under off, the
// stage's mode screen and its nil-configuration guard, so breaking one alone
// leaves the outcome green; the row pins what all three must produce (RFC 21
// section 2.2).
func TestProbeRefusedBehindOff(t *testing.T) {
	srv := serve(t, leakChecked(t), nfsSettings(allVersions))
	c := client(t, nfsAddr(t, srv))

	expectReply(t, "the probe under off", c, 1, probeCall(),
		nfsclient.Reply{Denied: true, Stat: authBadCred})
	expectReply(t, "the NULL after it", c, 2, nullCall(), nfsclient.Reply{})
}

// A call the client pipelines behind the probe is never served: its bytes are
// the TLS handshake's first input, the handshake fails and the connection
// closes, so the pipelined call runs nothing and stores nothing, while the
// probe alone runs the row it rides; the resend over a new upgraded connection
// runs and counts no replay hit, since the plaintext pipelined call never
// reached the cache (RFC 9289 section 4.1, RFC 21 section 11.2).
func TestProbeAndCreateInOneWrite(t *testing.T) {
	set, leaf := tlsSettings(t, "opportunistic", nil)
	mem, d, srv := replayingTLS(t, allVersions, set.TLS, nil)
	addr := serving(t, srv)

	hits := recorded(t, d.Metrics, "adapter_replay_hits_total", "nfs3")

	c := client(t, addr)
	probe := call(1, progNFS, 3, 0, words(authTLS, 0))
	null := call(1, progNFS, 3, 0, none) // the same transaction ID, resent later
	if err := c.Write(append(fragments(probe, 1), fragments(null, 1)...)); err != nil {
		t.Fatal(err)
	}

	if got, err := c.Read(within(t)); err != nil || !bytes.Equal(got, starttlsReply(1)) {
		t.Fatalf("the probe's reply read %x, %v, want its STARTTLS verifier", got, err)
	}

	// After the probe's reply the pipelined bytes feed the handshake, which
	// fails on them: the reads that follow end in the close, never in an RPC
	// record. The TLS alert the failed handshake writes may come first, bytes
	// a record framing refuses before the socket's end arrives, so the end
	// shows up as an EOF inside the alert's leftover byte or a clean one.
	for i := range 3 {
		got, err := c.Read(within(t))
		if err == nil {
			t.Fatalf(
				"after the probe's reply the connection answered %x, want the failed handshake's end",
				got,
			)
		}
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			break
		}
		if i == 2 {
			t.Fatalf(
				"after the probe's reply the reads ended with %v, want the closed connection",
				err,
			)
		}
	}

	// The one call the probe rode is the only one that ran: the pipelined
	// record never decoded, never routed, never stored.
	wantCreates(t, "the pipelined call", mem, 1)
	if got := recorded(t, d.Metrics, "adapter_replay_hits_total", "nfs3"); got != hits {
		t.Errorf("the cache counted %v hits, want none", got-hits)
	}

	up := client(t, addr)
	if err := up.StartTLS(within(t), clientCfg(leaf, nil)); err != nil {
		t.Fatalf("the resend's upgrade: %v", err)
	}

	expectReply(t, "the resent call over the upgrade", up, 1, nullCall(), nfsclient.Reply{})
	// The resend ran, and the probe it rode did: nothing answered either from
	// the cache, since no reply was stored for the pipelined plaintext call.
	wantCreates(t, "the resent call", mem, 3)
	if got := recorded(t, d.Metrics, "adapter_replay_hits_total", "nfs3"); got != hits {
		t.Errorf(
			"the cache counted %v hits, want none: nothing was stored for the pipelined call",
			got-hits,
		)
	}
}

// Under require a cacheable call answered over the upgrade is never answered
// to a plaintext resend: the mode's close comes before the duplicate-request
// cache is read, so the stored reply does not cross the upgrade's boundary,
// the resend runs nothing and counts no hit (RFC 21 section 11.2).
func TestCacheableCallResentPlaintext(t *testing.T) {
	set, leaf := tlsSettings(t, "require", nil)
	mem, d, srv := replayingTLS(t, allVersions, set.TLS, nil)
	addr := serving(t, srv)

	c := client(t, addr)
	if err := c.StartTLS(within(t), clientCfg(leaf, nil)); err != nil {
		t.Fatalf("the upgrade: %v", err)
	}

	xid := uint32(7)
	call := nullCall()
	call.XID = &xid

	if _, err := c.Do(within(t), call); err != nil {
		t.Fatal(err)
	}

	// Both the probe and the call it admitted ran: the connection carries one
	// probe and one call, each its own row run.
	wantCreates(t, "the call over the upgrade", mem, 2)

	hits := recorded(t, d.Metrics, "adapter_replay_hits_total", "nfs3")

	again := client(t, addr)
	if got, err := again.Do(within(t), call); !errors.Is(err, io.EOF) {
		t.Errorf("the plaintext resend answered %+v, %v, want the connection closed", got, err)
	}

	// The resend ran nothing: the mode's close comes before the cache is read,
	// so the stored reply answered nothing in the clear.
	wantCreates(t, "the plaintext resend", mem, 2)
	if got := recorded(t, d.Metrics, "adapter_replay_hits_total", "nfs3"); got != hits {
		t.Errorf("the cache counted %v hits, want none", got-hits)
	}
}

// The reply cache keys a call by its connection's TLS state, the state the
// handshake alone turns on. Two connections of one client share the key's
// address, so a reply kept over the upgrade answers no retransmission of the
// same bytes in the clear, and one kept in the clear answers nothing sent
// protected: each runs again (RFC 20 section 5.5, RFC 21 section 11.2).
func TestTheCacheKeyTellsTheTLSStatesApart(t *testing.T) {
	set, leaf := tlsSettings(t, "opportunistic", nil)
	mem, d, srv := replayingTLS(t, allVersions, set.TLS, nil)
	addr := serving(t, srv)

	up := client(t, addr)
	if err := up.StartTLS(within(t), clientCfg(leaf, nil)); err != nil {
		t.Fatalf("the upgrade: %v", err)
	}
	// The probe runs the row once, the upgrade that admits it.
	wantCreates(t, "the probe of the upgrade", mem, 1)

	seven := uint32(7)
	eight := uint32(8)
	over := nullCall()
	over.XID = &seven
	inTheClear := nullCall()
	inTheClear.XID = &eight

	if _, err := up.Do(within(t), over); err != nil {
		t.Fatal(err)
	}
	wantCreates(t, "the call over the upgrade", mem, 2)

	hits := recorded(t, d.Metrics, "adapter_replay_hits_total", "nfs3")

	// The control: the retransmission over the same upgrade is the same call
	// under the same key, answered from the cache.
	if _, err := up.Do(within(t), over); err != nil {
		t.Fatal(err)
	}
	wantCreates(t, "the retransmission over the upgrade", mem, 2)
	if got := recorded(t, d.Metrics, "adapter_replay_hits_total", "nfs3"); got != hits+1 {
		t.Errorf("the retransmission over the upgrade counted %v hits, want one", got-hits)
	}
	cached := recorded(t, d.Metrics, "adapter_replay_hits_total", "nfs3")

	// The same bytes from the same client's plaintext connection carry the
	// other state: the protected reply answers nothing in the clear, and the
	// call runs again.
	clear := client(t, addr)
	if _, err := clear.Do(within(t), over); err != nil {
		t.Fatal(err)
	}
	wantCreates(t, "the retransmission in the clear", mem, 3)
	if got := recorded(t, d.Metrics, "adapter_replay_hits_total", "nfs3"); got != cached {
		t.Errorf(
			"the retransmission in the clear counted %v hits, want none: "+
				"the protected reply stayed behind its key",
			got-cached,
		)
	}

	// The other direction: a reply kept in the clear answers nothing the
	// same client sends protected.
	if _, err := clear.Do(within(t), inTheClear); err != nil {
		t.Fatal(err)
	}
	wantCreates(t, "the call in the clear", mem, 4)

	if _, err := up.Do(within(t), inTheClear); err != nil {
		t.Fatal(err)
	}
	wantCreates(t, "the protected retransmission", mem, 5)
	if got := recorded(t, d.Metrics, "adapter_replay_hits_total", "nfs3"); got != cached {
		t.Errorf(
			"the protected retransmission counted %v hits, want none: the clear reply stayed behind its key",
			got-cached,
		)
	}
}

// A slot keys its reply by the connection's TLS state too: an NFSv4.1 reply a
// slot kept over the upgrade answers no plaintext resend on another
// connection, which is a false retry and runs nothing from the slot (RFC 8881
// section 2.10.6.1.3.1).
func TestASlotReplyKeptOverTLSIsNotSentInTheClear(t *testing.T) {
	set, leaf := tlsSettings(t, "opportunistic", nil)

	var (
		reg *protocol.Sessions
		mem *memory.Service
	)

	_, d, srv := replayingTLS(t, allVersions, set.TLS, func(s *replayShape) {
		reg, mem = s.reg, s.mem
		member := mutatingRow(s.mem)
		member.Name, member.Cacheable = "access", true
		member.Versions = core.Range{First: 0, Last: 2}
		s.member(opSpare, member)
	})
	sess := newSession(t, mem, reg)
	addr := serving(t, srv)

	up := client(t, addr)
	if err := up.StartTLS(within(t), clientCfg(leaf, nil)); err != nil {
		t.Fatalf("the upgrade: %v", err)
	}

	xid := uint32(50)
	call := sessionCall(sess, 1, 0, true, opSpare)
	call.XID = &xid

	if _, err := up.Do(within(t), call); err != nil {
		t.Fatal(err)
	}

	hits := recorded(t, d.Metrics, "adapter_replay_hits_total", "nfs3")

	// The control: the resend over the same upgrade is the same caller.
	if _, err := up.Do(within(t), call); err != nil {
		t.Fatal(err)
	}

	if got := recorded(t, d.Metrics, "adapter_replay_hits_total", "nfs3"); got != hits+1 {
		t.Fatalf("the resend over the upgrade counted %v hits, want one", got-hits)
	}

	hits++

	rep, err := client(t, addr).Do(within(t), call)
	if err != nil {
		t.Fatal(err)
	}

	if got := recorded(t, d.Metrics, "adapter_replay_hits_total", "nfs3"); got != hits {
		t.Errorf("the plaintext resend counted %v hits, want none: the slot kept its reply behind TLS",
			got-hits)
	}

	if got := sequenceStatus(t, rep); got != wire.NFS4ErrSeqFalseRetry {
		t.Errorf("the plaintext resend answered status %d, want SEQUENCE's false retry", got)
	}
}

// A CREATE_SESSION confirmed over an upgraded connection keeps its reply for a
// resend only on an upgraded connection: the same bytes in the clear, under
// another caller, are out of order and carry no session ID, while a resend over
// a new upgraded connection is answered the stored reply, and so is a resend
// over TLS of a reply stored in the clear (RFC 20 section 5.5, RFC 21 section 11.2).
func TestACreateSessionReplyKeptOverTLSIsNotSentInTheClear(t *testing.T) {
	set, leaf := tlsSettings(t, "opportunistic", nil)

	// The confirmed session stays charged to the connection budget, as in
	// TestCreateSessionOverTheWire, so only the goroutine leak check is armed.
	adaptertest.CheckLeaks(t, nil)

	d := adapter.Deps{
		VFS:     memory.New(t),
		Budgets: adaptertest.Budgets(),
		Metrics: metrics.New("test", "test"),
	}
	addr := nfsAddr(t, serve(t, d, set))

	upgraded := func() *nfsclient.Client {
		c := client(t, addr)
		if err := c.StartTLS(within(t), clientCfg(leaf, nil)); err != nil {
			t.Fatalf("the upgrade: %v", err)
		}

		return c
	}

	up := upgraded()

	rep, err := up.Do(within(t), exchangeIDCall(t, 100))
	if err != nil {
		t.Fatal(err)
	}

	cl := binary.BigEndian.Uint64(rep.Body[replyClientID:])
	seq := binary.BigEndian.Uint32(rep.Body[replySeqID:])

	first, err := up.Do(within(t), createSessionCall(100, cl, seq))
	if err != nil {
		t.Fatal(err)
	}

	if len(first.Body) != createReplyLen {
		t.Fatalf("the confirm over TLS answered %x, want a session", first.Body)
	}

	session := first.Body[replySession : replySession+16]

	clear, err := client(t, addr).Do(within(t), createSessionCall(4242, cl, seq))
	if err != nil {
		t.Fatal(err)
	}

	if got := binary.BigEndian.Uint32(clear.Body[replyStatus:]); got != wire.NFS4ErrSeqMisordered {
		t.Errorf("the resend in the clear answered status %d, want out of order", got)
	}

	if bytes.Contains(clear.Body, session) {
		t.Errorf("the resend in the clear carries the session ID: %x", clear.Body)
	}

	again, err := upgraded().Do(within(t), createSessionCall(100, cl, seq))
	if err != nil {
		t.Fatal(err)
	}

	if !bytes.Equal(again.Body, first.Body) {
		t.Errorf("the resend over a new upgrade answered %x, want the stored %x", again.Body, first.Body)
	}

	// The other way leaks nothing: a reply stored in the clear answers over TLS.
	d2 := adapter.Deps{
		VFS:     memory.New(t),
		Budgets: adaptertest.Budgets(),
		Metrics: metrics.New("test", "test"),
	}
	addr = nfsAddr(t, serve(t, d2, set))
	pc := client(t, addr)

	rep, err = pc.Do(within(t), exchangeIDCall(t, 100))
	if err != nil {
		t.Fatal(err)
	}

	cl2 := binary.BigEndian.Uint64(rep.Body[replyClientID:])
	seq2 := binary.BigEndian.Uint32(rep.Body[replySeqID:])

	stored, err := pc.Do(within(t), createSessionCall(100, cl2, seq2))
	if err != nil || len(stored.Body) != createReplyLen {
		t.Fatalf("the confirm in the clear answered %x (%v), want a session", stored.Body, err)
	}

	over, err := upgraded().Do(within(t), createSessionCall(100, cl2, seq2))
	if err != nil || !bytes.Equal(over.Body, stored.Body) {
		t.Errorf("the resend over TLS answered %x (%v), want the stored %x", over.Body, err, stored.Body)
	}
}

// A call that asked for no cache, resent over the same upgraded connection, is
// the same caller of its slot: the key SEQUENCE checks against the slot's is the
// one the slot stored, so the resend is not a false retry (RFC 8881 section
// 2.10.6.1.3.1).
func TestAnUncachedResendOverTLSIsNotAFalseRetry(t *testing.T) {
	set, leaf := tlsSettings(t, "opportunistic", nil)

	var (
		reg *protocol.Sessions
		mem *memory.Service
	)

	_, _, srv := replayingTLS(t, allVersions, set.TLS, func(s *replayShape) {
		reg, mem = s.reg, s.mem
		member := mutatingRow(s.mem)
		member.Name = "access"
		member.Versions = core.Range{First: 0, Last: 2}
		s.member(opSpare, member)
	})
	sess := newSession(t, mem, reg)
	addr := serving(t, srv)

	up := client(t, addr)
	if err := up.StartTLS(within(t), clientCfg(leaf, nil)); err != nil {
		t.Fatalf("the upgrade: %v", err)
	}

	xid := uint32(60)
	call := sessionCall(sess, 1, 0, false, opSpare)
	call.XID = &xid

	for i := 1; i <= 2; i++ {
		rep, err := up.Do(within(t), call)
		if err != nil {
			t.Fatal(err)
		}

		if got := sequenceStatus(t, rep); got == wire.NFS4ErrSeqFalseRetry {
			t.Fatalf("send %d over the upgrade answered a false retry, want the slot's own caller", i)
		}
	}
}

// A client CA replaced at its path while connections serve applies to the
// handshakes that follow: a client certificate the old CA signed fails the
// next handshake, one the new CA signs succeeds, and the connection upgraded
// before the replacement keeps serving (RFC 20 section 5.5's settings table).
func TestClientCaReplacedWhileServing(t *testing.T) {
	caFile, oldCA, oldKey := writeCA(t, 1)
	s, leaf := tlsSettings(t, "opportunistic", func(set *settings.TLS) {
		set.ClientCA = caFile
	})
	d := leakChecked(t)
	srv := serve(t, d, s)
	addr := nfsAddr(t, srv)

	c := client(t, addr)
	if err := c.StartTLS(within(t), clientCfg(leaf, certOf(t, oldCA, oldKey, 11))); err != nil {
		t.Fatalf("the upgrade under the old CA: %v", err)
	}
	expectReply(t, "a NULL over the upgrade", c, 1, nullCall(), nfsclient.Reply{})

	ca2, ca2key := genCert(t, 2, nil, nil, true, false)
	writePEM(t, caFile, "CERTIFICATE", ca2.Raw)
	// The rewrite moves the files away from the load's times by hand, which
	// a coarse clock can leave identical where the write put them.
	later := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(caFile, later, later)

	stale := client(t, addr)
	// A TLS 1.3 client may finish its handshake before the server verifies
	// the certificate it carried, so the refusal is named by the connection
	// serving nothing, whichever step surfaces it: the handshake call's own
	// error or the dead read the refusal leaves behind.
	if err := stale.StartTLS(within(t), clientCfg(leaf, certOf(t, oldCA, oldKey, 12))); err == nil {
		if _, err := stale.Do(within(t), nullCall()); err == nil {
			t.Error("the client the old CA signed was answered, want its handshake refused")
		}
	}

	fresh := client(t, addr)
	if err := fresh.StartTLS(within(t), clientCfg(leaf, certOf(t, ca2, ca2key, 13))); err != nil {
		t.Errorf("the client the new CA signed: %v, want it upgraded", err)
	}
	expectReply(t, "a NULL over the new CA's upgrade", fresh, 1, nullCall(), nfsclient.Reply{})

	expectReply(
		t,
		"the first connection after the replacement",
		c,
		2,
		nullCall(),
		nfsclient.Reply{},
	)
}

// Reconfigure moves a live server to require while it serves: the connection
// accepted before the move keeps its plaintext serving, a new connection
// closes a plaintext NULL with no reply, and its probe still upgrades (RFC 20
// section 5.5's settings table).
func TestReconfigureModes(t *testing.T) {
	for _, tc := range []struct{ name, from string }{
		{"from off", "off"},
		{"from opportunistic", "opportunistic"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var s settings.NFS
			if tc.from == "off" {
				s = nfsSettings(allVersions)
			} else {
				s, _ = tlsSettings(t, tc.from, nil)
			}
			d := leakChecked(t)
			srv := serve(t, d, s)

			open := client(t, nfsAddr(t, srv))
			expectReply(t, "the connection before the move", open, 1, nullCall(), nfsclient.Reply{})

			next, leaf := tlsSettings(t, "require", nil)
			if err := srv.Reconfigure(within(t), next); err != nil {
				t.Fatalf("Reconfigure to require: %v", err)
			}

			expectReply(
				t,
				"the same connection after the move",
				open,
				2,
				nullCall(),
				nfsclient.Reply{},
			)

			plain := client(t, nfsAddr(t, srv))
			if got, err := plain.Do(within(t), nullCall()); !errors.Is(err, io.EOF) {
				t.Errorf(
					"a new connection's NULL in the clear answered %+v, %v, want the close",
					got,
					err,
				)
			}

			up := client(t, nfsAddr(t, srv))
			if err := up.StartTLS(within(t), clientCfg(leaf, nil)); err != nil {
				t.Fatalf("the new connection's upgrade: %v", err)
			}
			expectReply(t, "a NULL over it", up, 1, nullCall(), nfsclient.Reply{})
		})
	}
}

// A Reconfigure that names a client CA applies it to the handshakes that
// follow and drops nothing: a client with no certificate is refused the
// handshake, one the CA signs upgrades, and the connection upgraded before
// the move keeps serving (RFC 20 section 5.5's settings table).
func TestReconfigureSetsClientCA(t *testing.T) {
	s, leaf := tlsSettings(t, "opportunistic", nil)
	d := leakChecked(t)
	srv := serve(t, d, s)
	addr := nfsAddr(t, srv)

	before := client(t, addr)
	if err := before.StartTLS(within(t), clientCfg(leaf, nil)); err != nil {
		t.Fatalf("the upgrade with no CA named: %v", err)
	}
	expectReply(t, "a NULL over it", before, 1, nullCall(), nfsclient.Reply{})

	caFile, ca, caKey := writeCA(t, 1)
	next, leaf2 := tlsSettings(t, "opportunistic", func(set *settings.TLS) {
		set.ClientCA = caFile
	})
	if err := srv.Reconfigure(within(t), next); err != nil {
		t.Fatalf("Reconfigure with a client CA: %v", err)
	}

	anon := client(t, addr)
	// A TLS 1.3 client may finish its handshake before the server sees it
	// carried no certificate, so the refusal is named by the connection
	// serving nothing, whichever step surfaces it.
	if err := anon.StartTLS(within(t), clientCfg(leaf2, nil)); err == nil {
		if _, err := anon.Do(within(t), nullCall()); err == nil {
			t.Error("a client with no certificate was answered, want its handshake refused")
		}
	}

	signed := client(t, addr)
	if err := signed.StartTLS(within(t), clientCfg(leaf2, certOf(t, ca, caKey, 21))); err != nil {
		t.Errorf("the client the CA signed: %v, want it upgraded", err)
	}
	expectReply(t, "a NULL over the CA's upgrade", signed, 1, nullCall(), nfsclient.Reply{})

	expectReply(t, "the first connection after the move", before, 2, nullCall(), nfsclient.Reply{})
}

// The configuration of the setting a Reconfigure replaced stays loaded one
// move longer, so a connection that setting accepted still reads the
// configuration its snapshot names after the move, and the move after it
// drops it (RFC 20 section 5.5's settings table).
func TestTheReplacedSettingKeepsItsConfigurationOneMove(t *testing.T) {
	caFile, _, _ := writeCA(t, 1)
	s, _ := tlsSettings(t, "opportunistic", func(set *settings.TLS) {
		set.ClientCA = caFile
	})
	d := leakChecked(t)
	srv := serve(t, d, s)
	holder := srv.tls

	ca2, _, _ := writeCA(t, 2)
	moved, _ := tlsSettings(t, "opportunistic", func(set *settings.TLS) {
		set.ClientCA = ca2
	})
	if err := srv.Reconfigure(within(t), moved); err != nil {
		t.Fatalf("Reconfigure to the second setting: %v", err)
	}
	if holder.get(s.TLS) == nil {
		t.Error("the replaced setting's configuration was dropped at its own move")
	}
	if holder.get(moved.TLS) == nil {
		t.Error("the second setting's configuration did not load")
	}

	ca3, _, _ := writeCA(t, 3)
	onward, _ := tlsSettings(t, "opportunistic", func(set *settings.TLS) {
		set.ClientCA = ca3
	})
	if err := srv.Reconfigure(within(t), onward); err != nil {
		t.Fatalf("Reconfigure to the third setting: %v", err)
	}
	if holder.get(s.TLS) != nil {
		t.Error("the first setting's configuration stayed past the move after its own")
	}
	if holder.get(moved.TLS) == nil {
		t.Error("the second setting's configuration was dropped at its own move")
	}
	if holder.get(onward.TLS) == nil {
		t.Error("the third setting's configuration did not load")
	}
}

// A client that offers TLS 1.2 alone fails the handshake under the NFS
// configuration's floor, before and after a client CA change at its path:
// the clone a client CA reload hands the handshake keeps the floor (RFC 21
// section 2.2, RFC 9289 section 5).
func TestTLS12Refused(t *testing.T) {
	caFile, ca, caKey := writeCA(t, 1)
	s, leaf := tlsSettings(t, "opportunistic", func(set *settings.TLS) {
		set.ClientCA = caFile
	})
	d := leakChecked(t)
	srv := serve(t, d, s)
	addr := nfsAddr(t, srv)

	cfg := clientCfg(leaf, certOf(t, ca, caKey, 31))
	cfg.MaxVersion = tls.VersionTLS12

	c := client(t, addr)
	if err := c.StartTLS(within(t), cfg); err == nil {
		t.Error("a TLS 1.2 client upgraded, want the handshake refused under the floor")
	}

	ca2, ca2key := genCert(t, 2, nil, nil, true, false)
	writePEM(t, caFile, "CERTIFICATE", ca2.Raw)

	afterCfg := clientCfg(leaf, certOf(t, ca2, ca2key, 32))
	afterCfg.MaxVersion = tls.VersionTLS12
	after := client(t, addr)
	if err := after.StartTLS(within(t), afterCfg); err == nil {
		t.Error("a TLS 1.2 client upgraded after the CA change, want the floor kept")
	}
}

// The certificate and key rewritten at their paths while connections serve
// reach the probes after the rewrite: a new connection is presented the new
// certificate, and the connection upgraded before the rewrite keeps serving
// (RFC 20 section 5.5's settings table).
func TestCertPairRotated(t *testing.T) {
	certFile, keyFile, first := writePair(t, 1)
	s := nfsSettings(allVersions)
	s.TLS = settings.TLS{Mode: "opportunistic", CertFile: certFile, KeyFile: keyFile}
	d := leakChecked(t)
	srv := serve(t, d, s)
	addr := nfsAddr(t, srv)

	c := client(t, addr)
	if err := c.StartTLS(within(t), clientCfg(first, nil)); err != nil {
		t.Fatalf("the upgrade under the first pair: %v", err)
	}
	expectReply(t, "a NULL over the first pair", c, 1, nullCall(), nfsclient.Reply{})

	second, secondKey := genCert(t, 2, nil, nil, false, false)
	writePEM(t, certFile, "CERTIFICATE", second.Raw)

	der, err := x509.MarshalECPrivateKey(secondKey)
	if err != nil {
		t.Fatal(err)
	}
	writePEM(t, keyFile, "EC PRIVATE KEY", der)
	// The rewrite moves the files away from the load's times by hand, which
	// a coarse clock can leave identical where the write put them.
	later := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(certFile, later, later)
	_ = os.Chtimes(keyFile, later, later)

	fresh := client(t, addr)
	if err := fresh.StartTLS(within(t), clientCfg(second, nil)); err != nil {
		t.Fatalf("the upgrade under the second pair: %v", err)
	}

	got := fresh.ConnectionState().PeerCertificates
	if len(got) == 0 || got[0].SerialNumber.Int64() != 2 {
		t.Errorf("the new connection was presented %v, want the second certificate, serial 2", got)
	}

	expectReply(t, "the first connection after the rotation", c, 2, nullCall(), nfsclient.Reply{})
}

// The probe leaves its connection in the handshake state until the
// ClientHello: between the probe's reply and the first handshake record the
// open connection counts under handshake, a silent client is closed at
// the handshake's deadline, and a connection whose handshake completed
// counts under established, which core marks at its own handoff (RFC 20
// section 10.1, RFC 9289 section 4.1).
func TestTheProbeLeavesTheConnectionInHandshake(t *testing.T) {
	t.Run("a client that goes silent is closed at the deadline", func(t *testing.T) {
		s, _ := tlsSettings(t, "opportunistic", nil)
		s.HandshakeTimeout = 250 * time.Millisecond
		d := leakChecked(t)
		srv := serve(t, d, s)

		c := nfsclient.Over(dial(t, srv))
		t.Cleanup(func() {
			_ = c.Close()
		})

		reply, err := c.Do(within(t), probeCall())
		if err != nil {
			t.Fatal(err)
		}
		if reply.Denied || reply.Stat != 0 { // accept_stat SUCCESS (RFC 5531 section 9)
			t.Fatalf(
				"the probe's reply is denied %t, stat %d, want accepted SUCCESS",
				reply.Denied,
				reply.Stat,
			)
		}
		if string(reply.Verf.Body) != "STARTTLS" {
			t.Fatalf("the probe's reply verifier is %q, want STARTTLS", reply.Verf.Body)
		}

		if got := connGauge(t, d.Metrics, "handshake"); got != 1 {
			t.Errorf("before the ClientHello %v connections count under handshake, want 1", got)
		}
		if got := connGauge(t, d.Metrics, "established"); got != 0 {
			t.Errorf(
				"before the ClientHello %v connections count under established, want none",
				got,
			)
		}

		// No ClientHello is sent, so the handshake's deadline is what closes:
		// a bounded wait on the real close, never the injected clock, since
		// the connection's deadline runs on the host's clock.
		if got, err := c.Read(within(t)); !errors.Is(err, io.EOF) {
			t.Errorf("a silent client's connection answered %x, %v, want io.EOF", got, err)
		}

		waitGauge(t, d.Metrics, "handshake", 0)
		waitGauge(t, d.Metrics, "established", 0)
	})

	t.Run("a handshake over it establishes the connection", func(t *testing.T) {
		s, leaf := tlsSettings(t, "opportunistic", nil)
		d := leakChecked(t)
		srv := serve(t, d, s)

		raw := dial(t, srv)
		c := nfsclient.Over(raw)
		t.Cleanup(func() {
			_ = c.Close()
		})

		reply, err := c.Do(within(t), probeCall())
		if err != nil {
			t.Fatal(err)
		}
		if reply.Denied || reply.Stat != 0 { // accept_stat SUCCESS (RFC 5531 section 9)
			t.Fatalf(
				"the probe's reply is denied %t, stat %d, want accepted SUCCESS",
				reply.Denied,
				reply.Stat,
			)
		}
		if string(reply.Verf.Body) != "STARTTLS" {
			t.Fatalf("the probe's reply verifier is %q, want STARTTLS", reply.Verf.Body)
		}

		if got := connGauge(t, d.Metrics, "handshake"); got != 1 {
			t.Errorf(
				"between the reply and the ClientHello %v connections count under handshake, want 1",
				got,
			)
		}
		if got := connGauge(t, d.Metrics, "established"); got != 0 {
			t.Errorf(
				"between the reply and the ClientHello %v connections count under established, want none",
				got,
			)
		}

		// The handshake runs from this half, whose socket the probe's reply
		// left the plain one: the server's handoff waits for the ClientHello
		// this call now sends.
		up := tls.Client(raw, clientCfg(leaf, nil))
		if err := up.HandshakeContext(within(t)); err != nil {
			t.Fatalf("the handshake: %v", err)
		}
		over := nfsclient.Over(up)
		t.Cleanup(func() {
			_ = over.Close()
		})

		expectReply(t, "a NULL over the upgrade", over, 1, nullCall(), nfsclient.Reply{})

		if got := connGauge(t, d.Metrics, "established"); got != 1 {
			t.Errorf(
				"after the call over the upgrade %v connections count under established, want 1",
				got,
			)
		}
		if got := connGauge(t, d.Metrics, "handshake"); got != 0 {
			t.Errorf(
				"after the call over the upgrade %v connections count under handshake, want none",
				got,
			)
		}
	})
}

// Overlapping Reconfigure calls hold their three steps together: whichever
// prunes last names the setting the holder serves, and the configuration of
// that setting is still loaded. Without the wrapper's lock a second move that
// runs between the first one's load and prune drops what the first has just
// loaded and is about to serve (RFC 20 sections 3.4 and 3.6). The second move
// is started there, by the adapter's hook: no clock reaches a mutex, so the
// bounded wait is how the test lets a move that is not held run to its end.
func TestOverlappingReconfiguresPruneNothingTheOtherApplies(t *testing.T) {
	s, _ := tlsSettings(t, "opportunistic", nil)
	first, _ := tlsSettings(t, "opportunistic", nil)
	second, _ := tlsSettings(t, "opportunistic", nil)
	srv := serve(t, leakChecked(t), s)
	n := srv

	ctx := within(t)
	moved := make(chan error, 1)

	var started atomic.Bool

	n.afterLoad = func() {
		if !started.CompareAndSwap(false, true) {
			return
		}

		done := make(chan struct{})

		go func() {
			defer close(done)

			moved <- srv.Reconfigure(ctx, second)
		}()

		select {
		case <-done:
		case <-time.After(silence):
		}
	}

	if err := srv.Reconfigure(ctx, first); err != nil {
		t.Fatalf("the first Reconfigure: %v", err)
	}

	if err := <-moved; err != nil {
		t.Fatalf("the second Reconfigure: %v", err)
	}

	n.tls.mu.Lock()
	cur, loaded := n.tls.cur, n.tls.cfgs[n.tls.cur]
	n.tls.mu.Unlock()

	if loaded == nil {
		t.Fatalf("the holder names the setting %+v and holds no configuration for it", cur)
	}
}

// No datagram is upgraded, there being no DTLS here: an AUTH_TLS probe sent in
// one is never answered STARTTLS under either live mode, which would invite a
// handshake nothing reads. Two things keep it so, the UDP protocol taking no
// TLS configuration and core refusing StartTLS on a datagram. Under
// opportunistic the probe is refused and NLM and NSM are served in plaintext
// (RFC 21 section 2.2).
func TestAUDPProbeIsNeverAnsweredSTARTTLS(t *testing.T) {
	for _, mode := range []string{"require", "opportunistic"} {
		t.Run(mode, func(t *testing.T) {
			set, _ := tlsSettings(t, mode, nil)
			srv := serve(t, leakChecked(t), set)
			udp := srv.Addrs()[adapter.Socket{Service: "nlm", Network: "udp"}][0]

			c, err := nfsclient.DialUDP(within(t), netip.Addr{}, udp)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = c.Close() })

			probe := nfsclient.Call{Prog: wire.ProgNLM, Vers: wire.VersNLM4, Cred: nfsclient.Auth{Flavour: authTLS}}

			if mode == "require" {
				ctx, cancel := context.WithTimeout(t.Context(), silence)
				defer cancel()

				rep, err := c.Do(ctx, probe)
				if err != nil && !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("an AUTH_TLS probe over UDP: %v", err)
				}

				if string(rep.Verf.Body) == "STARTTLS" {
					t.Errorf("an AUTH_TLS probe over UDP answered %+v", rep)
				}

				return
			}

			rep, err := c.Do(within(t), probe)
			if err != nil {
				t.Fatalf("an AUTH_TLS probe over UDP: %v", err)
			}

			if !rep.Denied || string(rep.Verf.Body) == "STARTTLS" {
				t.Errorf("an AUTH_TLS probe over UDP answered %+v, want it denied", rep)
			}

			answered(t, c, "NLM", wire.ProgNLM, wire.VersNLM4)
			answered(t, c, "NSM", wire.ProgNSM, wire.VersNSM1)
		})
	}
}

// Over UDP under require, an AUTH_TLS call off NULL to a program the listener
// serves is answered the same denial, and to any other program nothing (RFC
// 9289 section 4.1, RFC 21 section 2.2).
func TestRequireDeniesAnAUTHTLSDatagram(t *testing.T) {
	set, _ := tlsSettings(t, "require", nil)
	srv := serve(t, leakChecked(t), set)
	udp := srv.Addrs()[adapter.Socket{Service: "nlm", Network: "udp"}][0]

	c, err := nfsclient.DialUDP(within(t), netip.Addr{}, udp)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		_ = c.Close()
	})

	call := nfsclient.Call{Prog: progNFS, Vers: 3, Proc: 1, Cred: nfsclient.Auth{Flavour: authTLS}}

	ctx, cancel := context.WithTimeout(t.Context(), silence)
	defer cancel()

	if rep, err := c.Do(ctx, call); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("an AUTH_TLS NFS call over UDP got %+v, %v, want no reply", rep, err)
	}

	call.Prog, call.Vers = wire.ProgNLM, wire.VersNLM4

	expectReply(t, "an AUTH_TLS NLM call over UDP", c, 9, call,
		nfsclient.Reply{Denied: true, Stat: authBadCred})
}

// A datagram is judged by the TLS mode like any call, and it never upgrades:
// under require NLM's and NSM's NULL get no reply while the TCP side upgrades
// and is served, and under opportunistic and off both are answered (RFC 21
// section 2.2, RFC 20 section 5.5).
func TestUDPFollowsTheTLSMode(t *testing.T) {
	for _, mode := range []string{"off", "opportunistic", "require"} {
		t.Run(mode, func(t *testing.T) {
			s, leaf := tlsSettings(t, mode, nil)
			if mode == "off" {
				s = nfsSettings(allVersions)
			}

			srv := serve(t, leakChecked(t), s)
			udp := srv.Addrs()[adapter.Socket{Service: "nlm", Network: "udp"}][0]

			c, err := nfsclient.DialUDP(within(t), netip.Addr{}, udp)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = c.Close() })

			if mode != "require" {
				answered(t, c, "NLM", wire.ProgNLM, wire.VersNLM4)
				answered(t, c, "NSM", wire.ProgNSM, wire.VersNSM1)

				return
			}

			unanswered(t, c, "NLM", wire.ProgNLM, wire.VersNLM4)
			unanswered(t, c, "NSM", wire.ProgNSM, wire.VersNSM1)

			tcp := nfsclient.Over(dial(t, srv))
			t.Cleanup(func() { _ = tcp.Close() })

			if err := tcp.StartTLS(within(t), clientCfg(leaf, nil)); err != nil {
				t.Fatalf("the upgrade beside the silent datagrams: %v", err)
			}

			expectReply(t, "a NULL over the upgrade", tcp, 2, nullCall(), nfsclient.Reply{})
		})
	}
}
