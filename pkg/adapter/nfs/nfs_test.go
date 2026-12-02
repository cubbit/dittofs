package nfs_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/pkg/adapter"
	"github.com/cubbit/dittofs/pkg/adapter/nfs"
	"github.com/cubbit/dittofs/pkg/adapter/settings"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest/memory"
)

func valid() settings.NFS {
	s := settings.DefaultNFS()
	s.Addrs = []netip.Addr{netip.MustParseAddr("127.0.0.1")}
	return s
}

// deps is the Deps New requires, VFS and Budgets, and nothing else. VFS is the
// filesystem over memory; Budgets holds only the connection count core
// requires.
func deps(t *testing.T) adapter.Deps {
	return adapter.Deps{VFS: memory.New(t), Budgets: &resources.Budgets{Conns: resources.NewConnLimit(1024)}}
}

// New refuses Deps missing VFS or Budgets with a nil adapter, naming every
// field missing and no other, and accepts every other field nil.
func TestNewRequiresVFSAndBudgets(t *testing.T) {
	adaptertest.CheckLeaks(t, nil)
	for _, c := range []struct {
		name         string
		d            adapter.Deps
		missing, set []string
	}{
		{"empty", adapter.Deps{}, []string{"Deps.VFS", "Deps.Budgets"}, nil},
		{"no VFS", adapter.Deps{Budgets: &resources.Budgets{}}, []string{"Deps.VFS"}, []string{"Deps.Budgets"}},
		{"no Budgets", adapter.Deps{VFS: deps(t).VFS}, []string{"Deps.Budgets"}, []string{"Deps.VFS"}},
	} {
		a, err := nfs.New(c.d, valid())
		if a != nil || err == nil {
			t.Errorf("%s: New: %v, %v; want a nil adapter, refused", c.name, a, err)
			continue
		}
		for _, f := range c.missing {
			if !strings.Contains(err.Error(), f) {
				t.Errorf("%s: New: %q, want it to name %s", c.name, err, f)
			}
		}
		for _, f := range c.set {
			if strings.Contains(err.Error(), f) {
				t.Errorf("%s: New: %q, want it not to name %s, which is set", c.name, err, f)
			}
		}
	}
	if a, err := nfs.New(deps(t), valid()); a == nil || err != nil {
		t.Errorf("New with only VFS and Budgets: %v, %v; want an adapter", a, err)
	}
}

// New refuses an invalid setting with a nil adapter and the validator's error,
// naming the field, and builds the adapter, configured, from a valid one.
func TestNewValidatesFirst(t *testing.T) {
	adaptertest.CheckLeaks(t, nil)
	bad := valid()
	bad.TLS.Mode = "always"
	if a, err := nfs.New(deps(t), bad); a != nil || err == nil || !strings.Contains(err.Error(), "TLS.Mode") {
		t.Errorf("New with a bad TLS.Mode: %v, %v; want a nil adapter and the validator's error naming TLS.Mode", a, err)
	}
	if a, err := nfs.New(deps(t), valid()); err != nil || a == nil || a.Health().State != adapter.StateConfigured {
		t.Errorf("New with valid settings: %v, %v; want an adapter, configured", a, err)
	}
}

// servingBudgets is the set core's request path charges, its leak check armed:
// called before the test starts anything.
func servingBudgets(t *testing.T) *resources.Budgets {
	t.Helper()
	b := &resources.Budgets{
		Receive:    resources.NewWaitBudget("receive", 8<<20),
		Reply:      resources.NewWaitBudget("reply", 8<<20),
		Connection: resources.NewBudget("connection", 1<<20),
		Hold:       resources.NewBudget("hold", 1<<20),
		Conns:      resources.NewConnLimit(1024),
	}
	adaptertest.CheckLeaks(t, b)
	return b
}

// certPair writes a self-signed certificate and its key in a directory of the
// test's own, as a settings' cert_file and key_file, and returns their paths.
func certPair(t *testing.T) (certFile, keyFile string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "localhost"},
		DNSNames:     []string{"localhost"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	derKey, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	certFile, keyFile = filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")
	for path, block := range map[string]*pem.Block{
		certFile: {Type: "CERTIFICATE", Bytes: der},
		keyFile:  {Type: "PRIVATE KEY", Bytes: derKey},
	} {
		if err := os.WriteFile(path, pem.EncodeToMemory(block), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return certFile, keyFile
}

// framed wraps body as one whole record (RFC 5531 section 11).
func framed(body []byte) []byte {
	return append(binary.BigEndian.AppendUint32(nil, uint32(len(body))|0x80000000), body...)
}

// readRecord reads one whole reply record and answers its body.
func readRecord(t *testing.T, c net.Conn) []byte {
	t.Helper()
	var mark [4]byte
	if _, err := io.ReadFull(c, mark[:]); err != nil {
		t.Fatalf("reading a reply's record mark: %v", err)
	}
	m := binary.BigEndian.Uint32(mark[:])
	if m&0x80000000 == 0 {
		t.Fatalf("a reply's record mark %#x lacks the last-fragment bit", m)
	}
	body := make([]byte, m&^uint32(0x80000000))
	if _, err := io.ReadFull(c, body); err != nil {
		t.Fatalf("reading a reply of %d bytes: %v", len(body), err)
	}
	return body
}

// askNull sends one AUTH_NONE NULL of the NFS program over c and answers the
// reply record it reads.
func askNull(t *testing.T, c net.Conn) []byte {
	t.Helper()
	null := binary.BigEndian.AppendUint32(nil, 0x11223344)
	for _, v := range []uint32{0, 2, 100003, 3, 0} { // CALL, RPC 2, program, version, NULL
		null = binary.BigEndian.AppendUint32(null, v)
	}
	for _, v := range []uint32{0, 0, 0, 0} { // credential flavour and body, verifier flavour and body
		null = binary.BigEndian.AppendUint32(null, v)
	}
	if _, err := c.Write(framed(null)); err != nil {
		t.Fatal(err)
	}
	return readRecord(t, c)
}

// acceptedNull is the reply a served NULL is answered: an accepted success
// with an empty AUTH_NONE verifier and nothing after it.
func acceptedNull() []byte {
	b := binary.BigEndian.AppendUint32(nil, 0x11223344)
	for _, v := range []uint32{1, 0, 0, 0, 0} {
		b = binary.BigEndian.AppendUint32(b, v)
	}
	return b
}

// dialAdapter opens a connection to a serving adapter's nfs listener, closed
// when the test ends, with a deadline that is a backstop for a server that
// neither answers nor closes.
func dialAdapter(t *testing.T, a adapter.Adapter) net.Conn {
	t.Helper()
	addrs := a.Addrs()[adapter.Socket{Service: "nfs", Network: "tcp"}]
	if len(addrs) == 0 {
		t.Fatal("no address serves nfs over tcp")
	}
	c, err := net.Dial("tcp", addrs[0].String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	if err := c.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	return c
}

// New loads the certificate and key its settings name before it serves, and
// Reconfigure loads the next pair before it applies anything: a file that
// does not load is refused with the load's own error, New with a nil adapter,
// and a refused Reconfigure leaves the server serving what it had, so a
// broken certificate never reaches a live handshake and a failing load never
// drops the server (RFC 20 sections 3.4 and 3.6).
func TestNewRefusesAnUnreadableCertFile(t *testing.T) {
	bad := valid()
	bad.Port = 0
	bad.TLS = settings.TLS{
		Mode:     "opportunistic",
		CertFile: filepath.Join(t.TempDir(), "unreadable.pem"),
		KeyFile:  filepath.Join(t.TempDir(), "unreadable.key"),
	}
	a, err := nfs.New(deps(t), bad)
	if a != nil || err == nil {
		t.Fatalf("New with an unreadable certificate: %v, %v; want a nil adapter, refused", a, err)
	}
	if !strings.Contains(err.Error(), bad.TLS.CertFile) {
		t.Errorf("New with an unreadable certificate: %q, want the load's error naming %s",
			err, bad.TLS.CertFile)
	}

	certFile, keyFile := certPair(t)
	s := valid()
	s.Port = 0
	s.TLS = settings.TLS{Mode: "opportunistic", CertFile: certFile, KeyFile: keyFile}
	serving, err := nfs.New(adapter.Deps{VFS: memory.New(t), Budgets: servingBudgets(t)}, s)
	if err != nil || serving == nil {
		t.Fatalf("New over a loadable pair: %v, %v; want an adapter", serving, err)
	}
	if err := serving.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := serving.Stop(context.Background()); err != nil {
			t.Errorf("Stop: %v", err)
		}
	})
	c := dialAdapter(t, serving)
	if got, want := askNull(t, c), acceptedNull(); !bytes.Equal(got, want) {
		t.Fatalf("a NULL in the clear: %x, want an accepted success %x", got, want)
	}
	next := s
	next.TLS.CertFile = filepath.Join(t.TempDir(), "rotated-away.pem")
	err = serving.Reconfigure(t.Context(), next)
	if err == nil || !strings.Contains(err.Error(), next.TLS.CertFile) {
		t.Errorf(
			"Reconfigure with an unreadable certificate: %v, want refused with the load's error naming it",
			err,
		)
	}
	if got, want := askNull(t, c), acceptedNull(); !bytes.Equal(got, want) {
		t.Errorf("a NULL after the refused Reconfigure: %x, want the server serving what it had %x",
			got, want)
	}
}
