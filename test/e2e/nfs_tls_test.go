//go:build e2e

package e2e

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/node/apiv1"
	"github.com/cubbit/dittofs/pkg/node/apiv1/client"
	"github.com/cubbit/dittofs/test/e2e/framework"
	"github.com/cubbit/dittofs/test/e2e/helpers"
)

// What a TLS row reads in a capture: the AUTH_TLS flavour and the NULL
// procedure of the client's upgrade probe (RFC 9289 section 4.1).
const (
	authTLS  = 7
	procNull = 0
)

// tlsWait bounds the application of a TLS setting and tlshd's start and
// stop, and tlsPoll is the pause between two looks at either.
const (
	tlsWait = time.Minute
	tlsPoll = 20 * time.Millisecond
)

// A test's certificates are valid from certBackdate before they are made,
// so a clock a little behind the test's accepts them, until certValid after.
const (
	certBackdate = time.Hour
	certValid    = 24 * time.Hour
)

// tlsSetting is the installation's setting holding the NFS adapter's TLS
// mode and the certificate and key files it serves.
const tlsSetting = "adapters.nfs.tls"

// netlinkGeneric is generic netlink's protocol number, as the kernel's
// table of netlink sockets lists it.
const netlinkGeneric = "16"

// The kernel's NFSv4.1 client over xprtsec=tls, against a server under TLS
// mode require: a file written through the mount reads back the same, and
// in the capture of the mount, the write and the read, the client's upgrade
// probe, a NULL call under AUTH_TLS, decodes, its connection carries bytes
// after the probe's reply, and no RPC message decodes from any of them; the
// bytes written are nowhere in the capture. Catches TLS dropped, and a
// capture that is empty or that tshark does not decode passing.
func TestTLSNFSv41Capture(t *testing.T) {
	s := helpers.Start(t)
	ca := newAuthority(t, "capture")
	files := newServerFiles(t)
	files.place(t, ca.issue(t, s.Addr))
	setTLS(t, "require", files)
	startTlshd(t, ca.pem)
	sh := writableShare(t, "tls-capture")

	stop := framework.Capture(t, s.NFSPort)
	m := mountTLS(t, sh, "4.1")
	f := filepath.Join(m.Path, "over-tls")
	want := []byte("written over TLS " + rand.Text() + rand.Text())
	if err := os.WriteFile(f, want, 0o644); err != nil {
		t.Fatalf("writing %s over xprtsec=tls: %v", f, err)
	}
	dropCaches(t)
	if got, err := os.ReadFile(f); err != nil || !bytes.Equal(got, want) {
		t.Errorf("reading %s back over xprtsec=tls: %q, %v; want %q", f, got, err, want)
	}
	pcap := stop()

	probes := framework.TsharkFields(t, pcap, s.NFSPort,
		fmt.Sprintf("rpc.msgtyp == %d && rpc.procedure == %d && rpc.auth.flavor == %d", rpcCall, procNull, authTLS), "tcp.stream", "rpc.xid")
	if len(probes) == 0 {
		t.Errorf("no NULL call under AUTH_TLS in the capture of the xprtsec=tls mount, want the client's upgrade probe decoded")
	}
	for _, p := range probes {
		stream, xid := p[0], p[1]
		replies := framework.TsharkFields(t, pcap, s.NFSPort,
			fmt.Sprintf("tcp.stream == %s && rpc.msgtyp == %d && rpc.xid == %s", stream, rpcReply, xid), "frame.number")
		if len(replies) != 1 {
			t.Errorf("replies to the upgrade probe %s in TCP stream %s: %v, want one", xid, stream, replies)
			continue
		}
		after := fmt.Sprintf("tcp.stream == %s && frame.number > %s", stream, replies[0][0])
		if payload := framework.TsharkFields(t, pcap, s.NFSPort, after+" && tcp.len > 0", "frame.number"); len(payload) == 0 {
			t.Errorf("no TCP payload in stream %s after the reply to the upgrade probe, want the mount's traffic there", stream)
		}
		if rpc := framework.TsharkFields(t, pcap, s.NFSPort, after+" && rpc.xid", "frame.number", "rpc.xid", "rpc.msgtyp"); len(rpc) > 0 {
			t.Errorf("RPC messages decode in stream %s after the reply to the upgrade probe (frame, xid, type): %v, want none", stream, rpc)
		}
	}
	raw, err := os.ReadFile(pcap)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, want) {
		t.Errorf("the capture of the xprtsec=tls mount holds the bytes written, %q, in clear", want)
	}
}

// The kernel's NFSv4.1 client over xprtsec=tls across a replacement of the
// server's certificate files: with tlshd trusting a second authority alone,
// a new mount fails against the certificate the first authority issued,
// which the server presents; once the files hold a certificate the second
// authority issued, a new mount succeeds and reads, while the mount made
// before the replacement still reads its file. Catches the old certificate
// still presented after the replacement, and a client that verifies nothing.
//
// decision: the first mount is over NFSv4.1 and the new ones over NFSv4.2.
// The kernel's client shares one client, and its connection, between mounts
// of one server address at one minor version under one transport security
// policy, so a second NFSv4.1 mount would reuse the first one's connection
// and its handshake, and show nothing of the certificate the server presents
// now; another minor version makes a client of its own, which connects and
// shakes hands. The server binds one address, so another address cannot.
func TestTLSNFSv41CertificateReplaced(t *testing.T) {
	s := helpers.Start(t)
	old, next := newAuthority(t, "old"), newAuthority(t, "next")
	files := newServerFiles(t)
	files.place(t, old.issue(t, s.Addr))
	setTLS(t, "require", files)
	agent := startTlshd(t, old.pem)
	sh := writableShare(t, "tls-replace")

	first := mountTLS(t, sh, "4.1")
	f := filepath.Join(first.Path, "before")
	want := []byte("before the replacement " + rand.Text())
	if err := os.WriteFile(f, want, 0o644); err != nil {
		t.Fatalf("writing %s over xprtsec=tls: %v", f, err)
	}

	agent.trust(t, next.pem)
	if _, err := helpers.MountNFSWith(t, sh, tlsOptions(t, "4.2")); err == nil {
		t.Errorf("a new xprtsec=tls mount of %s with tlshd trusting the next authority alone succeeded against the old authority's certificate, want its handshake refused", sh.Name)
	}

	files.place(t, next.issue(t, s.Addr))
	second, err := helpers.MountNFSWith(t, sh, tlsOptions(t, "4.2"))
	if err != nil {
		t.Errorf("a new xprtsec=tls mount of %s after the server's certificate files were replaced by the next authority's: %v, want it served", sh.Name, err)
	} else if got, err := os.ReadFile(filepath.Join(second.Path, "before")); err != nil || !bytes.Equal(got, want) {
		t.Errorf("reading %s through the mount made after the replacement: %q, %v; want %q", f, got, err, want)
	}
	dropCaches(t)
	if got, err := os.ReadFile(f); err != nil || !bytes.Equal(got, want) {
		t.Errorf("reading %s through the mount made before the replacement: %q, %v; want %q", f, got, err, want)
	}
}

// The kernel's NFSv4.1 client mounting in the clear, without xprtsec: the
// mount is refused while the server's TLS mode is require, and the same
// mount succeeds once the mode is opportunistic. Catches require serving a
// call in the clear, and opportunistic refusing one.
//
// decision: the mount in the clear waits one second for an answer, and
// retries once. The server closes a call in the clear under require with no
// reply, and the client, unanswered, connects again and resends it in a
// loop until its timeout, which at the defaults outlasts the mount's own
// two-minute bound.
func TestTLSNFSv41Require(t *testing.T) {
	s := helpers.Start(t)
	ca := newAuthority(t, "require")
	files := newServerFiles(t)
	files.place(t, ca.issue(t, s.Addr))
	setTLS(t, "require", files)
	sh := writableShare(t, "tls-require")
	plain := fmt.Sprintf("vers=4.1,port=%d,sec=sys,actimeo=0,retry=0,timeo=10,retrans=1", s.NFSPort)

	if _, err := helpers.MountNFSWith(t, sh, plain); err == nil {
		t.Errorf("a mount of %s in the clear succeeded under TLS mode require, want it refused", sh.Name)
	}
	setTLS(t, "opportunistic", files)
	if _, err := helpers.MountNFSWith(t, sh, plain); err != nil {
		t.Errorf("a mount of %s in the clear under TLS mode opportunistic: %v, want it served", sh.Name, err)
	}
}

// mountTLS mounts sh at version vers over xprtsec=tls, failing t when it
// cannot.
func mountTLS(t *testing.T, sh helpers.Share, vers string) *framework.Mount {
	t.Helper()
	m, err := helpers.MountNFSWith(t, sh, tlsOptions(t, vers))
	if err != nil {
		t.Fatalf("mounting %s over NFSv%s xprtsec=tls: %v", sh.Name, vers, err)
	}
	return m
}

// tlsOptions are the options of a mount at version vers over AUTH_SYS whose
// connection the client upgrades to TLS, verifying the server's certificate.
func tlsOptions(t *testing.T, vers string) string {
	t.Helper()
	return fmt.Sprintf("vers=%s,port=%d,sec=sys,xprtsec=tls,actimeo=0,retry=0", vers, helpers.Start(t).NFSPort)
}

// authority is a certificate authority a test makes: its certificate, its
// key, and its certificate as PEM, a trust store holding it alone.
type authority struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pem  []byte
}

// newAuthority makes a self-signed certificate authority named name.
func newAuthority(t *testing.T, name string) authority {
	t.Helper()
	key := newKey(t)
	tmpl := &x509.Certificate{
		SerialNumber:          serial(t),
		Subject:               pkix.Name{CommonName: "dittofs e2e " + name + " authority"},
		NotBefore:             time.Now().Add(-certBackdate),
		NotAfter:              time.Now().Add(certValid),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("making the %s authority's certificate: %v", name, err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return authority{cert: cert, key: key, pem: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})}
}

// keyPair is a certificate and its key, both as PEM.
type keyPair struct{ cert, key []byte }

// issue is a server certificate for the address addr that a signs, with its
// key.
func (a authority) issue(t *testing.T, addr string) keyPair {
	t.Helper()
	k := newKey(t)
	tmpl := &x509.Certificate{
		SerialNumber: serial(t),
		Subject:      pkix.Name{CommonName: addr},
		NotBefore:    time.Now().Add(-certBackdate),
		NotAfter:     time.Now().Add(certValid),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP(addr)},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, a.cert, &k.PublicKey, a.key)
	if err != nil {
		t.Fatalf("issuing the server's certificate for %s: %v", addr, err)
	}
	kder, err := x509.MarshalPKCS8PrivateKey(k)
	if err != nil {
		t.Fatal(err)
	}
	return keyPair{cert: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), key: pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kder})}
}

func newKey(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// serialBits is a certificate serial number's size, within the 20 octets
// RFC 5280 section 4.1.2.2 allows.
const serialBits = 128

// serial is a random certificate serial number.
func serial(t *testing.T) *big.Int {
	t.Helper()
	n, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), serialBits))
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// serverFiles are the certificate and key files the server's TLS setting
// names, in a directory of the test's.
type serverFiles struct{ cert, key string }

func newServerFiles(t *testing.T) serverFiles {
	t.Helper()
	dir := t.TempDir()
	return serverFiles{cert: filepath.Join(dir, "server.crt"), key: filepath.Join(dir, "server.key")}
}

// place puts p's certificate and key in the files, each renamed over its
// file whole, as an operator rotating them does.
func (f serverFiles) place(t *testing.T, p keyPair) {
	t.Helper()
	for _, w := range []struct {
		path string
		b    []byte
	}{{f.key, p.key}, {f.cert, p.cert}} {
		tmp := w.path + ".new"
		if err := os.WriteFile(tmp, w.b, 0o600); err != nil {
			t.Fatalf("writing %s: %v", tmp, err)
		}
		if err := os.Rename(tmp, w.path); err != nil {
			t.Fatalf("replacing %s: %v", w.path, err)
		}
	}
}

// setTLS sets the NFS adapter's TLS mode to mode, serving the certificate
// and key files f names, and waits until the node applied it. The first call
// of a test sets the mode off again when the test ends, waiting until the
// node applied that too, so the next test mounts in the clear, and then
// removes the setting, which leaves the default, off.
func setTLS(t *testing.T, mode string, f serverFiles) {
	t.Helper()
	settings := helpers.Start(t).API.Settings(client.ScopeInstallation, "")
	ctx, cancel := context.WithTimeout(context.Background(), tlsWait)
	defer cancel()
	_, err := settings.Get(ctx, tlsSetting)
	if notFound(err) {
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), tlsWait)
			defer cancel()
			etag, err := putTLS(ctx, settings, map[string]string{"mode": "off"})
			if err == nil {
				_, err = settings.Delete(ctx, tlsSetting, etag)
			}
			if err != nil {
				t.Errorf("setting the NFS adapter's TLS mode off again: %v", err)
			}
		})
	} else if err != nil {
		t.Fatalf("reading the NFS adapter's TLS setting: %v", err)
	}
	if _, err := putTLS(ctx, settings, map[string]string{"mode": mode, "cert_file": f.cert, "key_file": f.key}); err != nil {
		t.Fatalf("setting the NFS adapter's TLS mode %s: %v", mode, err)
	}
}

// putTLS writes value as the TLS setting, over the one there or as a new
// one, and returns its tag once every node reporting it applied it.
func putTLS(ctx context.Context, settings client.SettingResource, value map[string]string) (string, error) {
	b, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	etag := "*"
	cur, err := settings.Get(ctx, tlsSetting)
	switch {
	case err == nil:
		etag = cur.ETag
	case !notFound(err):
		return "", err
	}
	if _, err := settings.Put(ctx, tlsSetting, apiv1.SettingSpec{Value: b}, etag); err != nil {
		return "", err
	}
	for {
		st, err := settings.Get(ctx, tlsSetting)
		if a := st.Status.Applied; err == nil && a != nil && a.Of > 0 && a.Nodes == a.Of {
			return st.ETag, nil
		}
		select {
		case <-ctx.Done():
			return "", fmt.Errorf("%s %s not applied (status %+v, %v): %w", tlsSetting, b, st.Status, err, ctx.Err())
		case <-time.After(tlsPoll):
		}
	}
}

// notFound reports whether err is the API's 404.
func notFound(err error) bool {
	var p *apiv1.Problem
	return errors.As(err, &p) && p.Status == http.StatusNotFound
}

// tlshd is the kernel's TLS handshake agent as a test runs it: a process of
// its own, whose client handshakes trust the certificates in its trust store
// file alone, which it reads at each handshake.
type tlshd struct{ store string }

// startTlshd starts tlshd trusting the certificates in trust alone, and
// returns once it listens for the kernel's handshake requests; the test's
// end stops it, and logs what it wrote when the test failed. A missing tlshd
// fails t, and so does one already running, which would take the handshakes
// of the test's mounts.
func startTlshd(t *testing.T, trust []byte) *tlshd {
	t.Helper()
	bin, err := exec.LookPath("tlshd")
	if err != nil {
		t.Fatalf("tlshd, which the kernel's client asks to shake hands for an xprtsec=tls mount: %v", err)
	}
	if pids := processes(t, "tlshd"); len(pids) > 0 {
		t.Fatalf("tlshd already runs, as pids %v, and would take the handshakes of this test's mounts: stop it", pids)
	}
	dir := t.TempDir()
	h := &tlshd{store: filepath.Join(dir, "trust.pem")}
	h.trust(t, trust)
	conf := filepath.Join(dir, "tlshd.conf")
	if err := os.WriteFile(conf, []byte("[debug]\nloglevel=1\n\n[authenticate.client]\nx509.truststore="+h.store+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bin, "-s", "-c", conf)
	var out lockedBuffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		t.Fatalf("starting tlshd: %v", err)
	}
	exited := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(exited)
	}()
	t.Cleanup(func() {
		_ = cmd.Process.Signal(syscall.SIGTERM)
		select {
		case <-exited:
		case <-time.After(tlsWait):
			_ = cmd.Process.Kill()
			<-exited
		}
		if t.Failed() {
			t.Logf("tlshd's log:\n%s", out.String())
		}
	})
	deadline := time.Now().Add(tlsWait)
	for {
		ok, err := listening(cmd.Process.Pid)
		if err != nil {
			t.Fatalf("reading tlshd's netlink sockets: %v", err)
		}
		if ok {
			return h
		}
		select {
		case <-exited:
			t.Fatalf("tlshd exited before it listened for handshake requests: %s", out.String())
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("tlshd did not listen for handshake requests within %s: %s", tlsWait, out.String())
		}
		time.Sleep(tlsPoll)
	}
}

// trust makes the certificates in pem the trust store's whole content.
func (h *tlshd) trust(t *testing.T, pem []byte) {
	t.Helper()
	tmp := h.store + ".new"
	if err := os.WriteFile(tmp, pem, 0o644); err != nil {
		t.Fatalf("writing tlshd's trust store: %v", err)
	}
	if err := os.Rename(tmp, h.store); err != nil {
		t.Fatalf("replacing tlshd's trust store: %v", err)
	}
}

// listening reports whether the process pid holds a generic netlink socket
// that joined a multicast group, as tlshd's does once it listens for the
// kernel's handshake requests.
func listening(pid int) (bool, error) {
	fds, err := os.ReadDir(fmt.Sprintf("/proc/%d/fd", pid))
	if err != nil {
		return false, err
	}
	sockets := map[string]bool{}
	for _, fd := range fds {
		link, err := os.Readlink(fmt.Sprintf("/proc/%d/fd/%s", pid, fd.Name()))
		if ino, ok := strings.CutPrefix(link, "socket:["); err == nil && ok {
			sockets[strings.TrimSuffix(ino, "]")] = true
		}
	}
	table, err := os.ReadFile("/proc/net/netlink")
	if err != nil {
		return false, err
	}
	// The columns: sk, Eth (the protocol), Pid, Groups, Rmem, Wmem, Dump,
	// Locks, Drops, Inode.
	const eth, groups, inode, columns = 1, 3, 9, 10
	for line := range strings.Lines(string(table)) {
		f := strings.Fields(line)
		if len(f) < columns || f[eth] != netlinkGeneric || !sockets[f[inode]] {
			continue
		}
		if g, err := strconv.ParseUint(f[groups], 16, 32); err == nil && g != 0 {
			return true, nil
		}
	}
	return false, nil
}

// processes are the pids of the processes whose command is name.
func processes(t *testing.T, name string) []int {
	t.Helper()
	entries, err := os.ReadDir("/proc")
	if err != nil {
		t.Fatalf("listing the processes: %v", err)
	}
	var pids []int
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		if comm, err := os.ReadFile(filepath.Join("/proc", e.Name(), "comm")); err == nil && strings.TrimSpace(string(comm)) == name {
			pids = append(pids, pid)
		}
	}
	return pids
}

// lockedBuffer is a buffer a process writes while the test reads it.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}
