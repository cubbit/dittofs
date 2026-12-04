package nfswire

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/adapter/settings"
)

// The statuses the in-process runs expect, each from its RFC: NFSv3's
// (RFC 1813 section 2.6) and MOUNT's (section 5.1.5) lead their replies,
// as a COMPOUND's own status leads its (RFC 8881 section 16.2.3).
const (
	stOK       = 0
	stNoEnt    = 2
	stExist    = 17
	stNotDir   = 20
	stNotEmpty = 66
	stNotSync  = 10002
	stBadCook  = 10003
	stTooSmall = 10005

	st4NotSupp     = 10004
	st4Denied      = 10010
	st4BadStateid  = 10025
	st4SeqMisorder = 10063
)

// setup41 is the steps that set an NFSv4.1 client up, each NFS4_OK, and
// teardown41 those that end it.
var (
	setup41    = []stepStatus{{"exchange-id", stOK}, {"create-session", stOK}, {"reclaim-complete", stOK}}
	teardown41 = []stepStatus{{"destroy-session", stOK}, {"destroy-clientid", stOK}}
)

// framed is setup41, steps, then teardown41.
func framed(steps ...stepStatus) []stepStatus {
	return append(append(append([]stepStatus(nil), setup41...), steps...), teardown41...)
}

// TestScriptsAgainstTheLoopbackServer runs each area script against the
// adapter over memory and reads every step's leading status against the
// one its RFC gives: a step that goes to the wrong procedure, carries
// arguments the server reads otherwise, or is answered another status fails
// here, naming the step, before any recording is made of it.
func TestScriptsAgainstTheLoopbackServer(t *testing.T) {
	for _, tc := range []struct {
		script string
		want   []stepStatus
		// unserved names the step at which the run stops today, answered
		// NFS4ERR_NOTSUPP because the adapter serves no row for its
		// operation yet. The steps before it are held to want; the day the
		// row lands the run passes the step, and this case fails until
		// unserved is cleared, so the full want is held from then on.
		unserved string
	}{
		{script: "v3-names", want: []stepStatus{
			{"mount-mnt", stOK}, {"mkdir", stOK}, {"lookup-noent", stNoEnt},
			{"create-unchecked", stOK}, {"create-guarded", stOK}, {"create-exclusive", stOK},
			{"create-guarded-exist", stExist}, {"lookup", stOK}, {"lookup-notdir", stNotDir},
			{"symlink", stOK}, {"readlink", stOK}, {"link", stOK}, {"mkdir-sub", stOK},
			{"create-in-sub", stOK}, {"rmdir-notempty", stNotEmpty}, {"rename", stOK},
			{"remove", stOK}, {"remove-in-sub", stOK}, {"rmdir", stOK},
		}},
		{script: "v3-attrs", want: []stepStatus{
			{"mount-mnt", stOK}, {"mkdir", stOK}, {"create", stOK}, {"setattr", stOK},
			{"getattr", stOK}, {"setattr-guard", stOK}, {"setattr-guard-stale", stNotSync},
			{"access", stOK}, {"fsstat", stOK}, {"fsinfo", stOK}, {"pathconf", stOK},
		}},
		{script: "v3-io", want: []stepStatus{
			{"mount-mnt", stOK}, {"mkdir", stOK}, {"create", stOK}, {"write-unstable", stOK},
			{"write-data-sync", stOK}, {"write-file-sync", stOK}, {"commit", stOK}, {"read", stOK},
		}},
		{script: "v3-readdir", want: []stepStatus{
			{"mount-mnt", stOK}, {"mkdir", stOK}, {"create-a", stOK}, {"create-b", stOK},
			{"create-c", stOK}, {"readdir", stOK}, {"readdir-one", stOK},
			{"readdir-toosmall", stTooSmall}, {"readdir-bad-verf", stBadCook},
			{"readdirplus", stOK}, {"readdirplus-one", stOK},
			{"readdirplus-toosmall", stTooSmall}, {"readdirplus-bad-verf", stBadCook},
		}},
		{script: "v41-session", want: framed(
			stepStatus{"sequence", stOK}, stepStatus{"sequence-replay", stOK},
			stepStatus{"sequence-misordered", st4SeqMisorder},
		)},
		{script: "v41-open-lock", want: framed(
			stepStatus{"open-create", stOK}, stepStatus{"open", stOK}, stepStatus{"lock", stOK},
			stepStatus{"lockt-conflict", st4Denied}, stepStatus{"locku", stOK},
			stepStatus{"test-stateid", stOK}, stepStatus{"free-stateid", stOK},
			stepStatus{"close-bad-seqid", st4BadStateid}, stepStatus{"close", stOK},
		), unserved: "lock"},
		{script: "v4-readdir", want: []stepStatus{
			{"create-dir", stOK}, {"create-a", stOK}, {"create-b", stOK}, {"create-c", stOK},
			{"readdir", stOK}, {"readdir-one", stOK}, {"readdir-toosmall", stTooSmall},
		}},
		{script: "v4-notsupp", want: framed(
			stepStatus{"openattr", st4NotSupp}, stepStatus{"delegpurge", st4NotSupp},
			stepStatus{"set-ssv", st4NotSupp}, stepStatus{"io-advise", st4NotSupp},
			stepStatus{"write-same", st4NotSupp},
		)},
	} {
		t.Run(tc.script, func(t *testing.T) {
			addr := serve(t, allVersions)
			steps, err := run(t.Context(), addr, addr, tc.script)
			if tc.unserved != "" {
				checkUnserved(t, steps, err, tc.want, tc.unserved)

				return
			}
			if err != nil {
				t.Fatalf("%s: %v", tc.script, err)
			}
			checkStatuses(t, steps, tc.want)
		})
	}
}

// stepStatus is one step's name and the status its reply leads with.
type stepStatus struct {
	name   string
	status uint32
}

// checkStatuses holds steps to want, in order: each step's name and the
// status word its body starts with.
func checkStatuses(t *testing.T, steps []step, want []stepStatus) {
	t.Helper()

	if len(steps) != len(want) {
		t.Fatalf("the run sent steps %v, want %d steps", stepNames(steps), len(want))
	}
	for i, w := range want {
		s := steps[i]
		if s.name != w.name {
			t.Fatalf("step %d is %q, want %q", i, s.name, w.name)
		}
		got, err := NewReader(s.body).Uint32()
		if err != nil {
			t.Fatalf("%s: the status: %v", s.name, err)
		}
		if got != w.status {
			t.Errorf("%s answered status %d, want %d", s.name, got, w.status)
		}
	}
}

// checkUnserved holds a run that stops at the step unserved, answered
// NFS4ERR_NOTSUPP: the run's error names the step and the status, and every
// step sent up to it is want's.
func checkUnserved(t *testing.T, steps []step, err error, want []stepStatus, unserved string) {
	t.Helper()

	stop := fmt.Sprintf("%s answered status %d", unserved, st4NotSupp)
	if err == nil || !strings.Contains(err.Error(), stop) {
		t.Fatalf("the run ended with %v, want it stopped at %q: if the adapter now serves the step, clear unserved", err, stop)
	}
	at := slices.IndexFunc(want, func(w stepStatus) bool { return w.name == unserved })
	if at < 0 {
		t.Fatalf("want holds no step %q", unserved)
	}
	sent := append([]stepStatus(nil), want[:at+1]...)
	sent[at].status = st4NotSupp
	checkStatuses(t, steps, sent)
}

// TestTLSProbeAgainstTheLoopbackServer runs tls-probe against the adapter
// offering RPC-with-TLS over a certificate of its own: the probe is
// answered with the STARTTLS verifier, which the script judges. Under the
// adapter's default, TLS off, the same probe is refused, so the script fails
// naming its step rather than recording a refusal as the probe's answer.
func TestTLSProbeAgainstTheLoopbackServer(t *testing.T) {
	t.Run("offered", func(t *testing.T) {
		s := nfsSettings(allVersions)
		s.TLS = settings.TLS{Mode: "opportunistic"}
		s.TLS.CertFile, s.TLS.KeyFile = writeSelfSigned(t)
		addr := serveWith(t, s)

		steps, err := run(t.Context(), addr, addr, "tls-probe")
		if err != nil {
			t.Fatalf("tls-probe over TLS offered: %v", err)
		}
		if len(steps) != 1 || steps[0].name != "nfs4-null-tls" {
			t.Fatalf("the run sent %v, want the one step nfs4-null-tls", stepNames(steps))
		}
	})
	t.Run("off", func(t *testing.T) {
		addr := serve(t, allVersions)
		if _, err := run(t.Context(), addr, addr, "tls-probe"); err == nil {
			t.Fatal("tls-probe passed against a server offering no TLS, want the probe refused")
		} else if !strings.Contains(err.Error(), "nfs4-null-tls") {
			t.Fatalf("the refused probe's error %q does not name its step", err)
		}
	})
}

// writeSelfSigned writes a self-signed ECDSA certificate for localhost and
// its key under t.TempDir(), PEM-encoded, and answers their paths.
func writeSelfSigned(t *testing.T) (certFile, keyFile string) {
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
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	certFile, keyFile = filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")
	for path, block := range map[string]*pem.Block{
		certFile: {Type: "CERTIFICATE", Bytes: der},
		keyFile:  {Type: "EC PRIVATE KEY", Bytes: keyDER},
	} {
		if err := os.WriteFile(path, pem.EncodeToMemory(block), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	return certFile, keyFile
}
