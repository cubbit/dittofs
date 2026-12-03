//go:build foundationdb

package fdbkv_test

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/metadata/kv"
	"github.com/cubbit/dittofs/pkg/metadata/kv/fdbkv"
	"github.com/cubbit/dittofs/pkg/metadata/kv/fdbkv/fdbkvtest"
)

// tlsChildEnv names, in a test's own process, the test that process runs.
const tlsChildEnv = "DITTOFS_FDB_TLS_TEST"

const (
	// childWait bounds a test's own process, start to exit.
	childWait = 2 * time.Minute
	// connectWait bounds an Open over TLS, so a failed handshake fails the
	// test on its assertion rather than running into childWait.
	connectWait = 30 * time.Second
	// refuseWait bounds an Open whose handshake the cluster refuses.
	refuseWait = 5 * time.Second
)

// tlsCluster is the TLS cluster's cluster file and the client's TLS files,
// from the directory DITTOFS_FDB_TLS_DIR names, as test/fdb/cluster.sh's TLS
// mode writes it: fdb.cluster, cert.pem, key.pem, ca.pem and other-ca.pem, a
// CA that signed nothing. Without it the test is skipped.
func tlsCluster(t *testing.T) (clusterFile string, tls fdbkv.TLS, otherCA string) {
	dir := os.Getenv("DITTOFS_FDB_TLS_DIR")
	if dir == "" {
		t.Skip("no FoundationDB over TLS: run through FDB_TLS=1 test/fdb/cluster.sh test, which sets DITTOFS_FDB_TLS_DIR")
	}
	return filepath.Join(dir, "fdb.cluster"),
		fdbkv.TLS{CertFile: filepath.Join(dir, "cert.pem"), KeyFile: filepath.Join(dir, "key.pem"), CAFile: filepath.Join(dir, "ca.pem")},
		filepath.Join(dir, "other-ca.pem")
}

// ownProcess reports whether t runs in a process of its own. The client reads
// its TLS files once per process, when its network starts, so each TLS test
// needs a fresh one: called first, it runs t again in a child process of this
// test binary and fails t if the child fails or never runs t.
func ownProcess(t *testing.T) bool {
	if os.Getenv(tlsChildEnv) == t.Name() {
		return true
	}
	ctx, cancel := context.WithTimeout(t.Context(), childWait)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^"+t.Name()+"$", "-test.count=1", "-test.v")
	cmd.Env = append(os.Environ(), tlsChildEnv+"="+t.Name())
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s in a process of its own: %v, want it to pass:\n%s", t.Name(), err, out)
	}
	if !strings.Contains(string(out), "--- PASS: "+t.Name()) {
		t.Fatalf("%s in a process of its own did not pass, want it run and passed:\n%s", t.Name(), out)
	}
	return false
}

// A store opened with the cluster's CA, certificate and key completes the
// handshake: a value written is read back.
func TestOpenOverTLS(t *testing.T) {
	cf, tls, _ := tlsCluster(t)
	if !ownProcess(t) {
		return
	}
	ctx, cancel := context.WithTimeout(t.Context(), connectWait)
	defer cancel()
	s, err := fdbkv.Open(ctx, fdbkv.Options{ClusterFile: cf, TLS: tls, Prefix: fdbkvtest.Prefix()})
	if err != nil {
		t.Fatalf("Open over TLS with the cluster's CA: %v, want a store", err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	key, want := []byte{0x01, 't', 'l', 's'}, []byte("over tls")
	if err := s.Update(t.Context(), func(tx kv.Txn) error { return tx.Set(key, want) }); err != nil {
		t.Fatalf("Update over TLS: %v", err)
	}
	t.Cleanup(func() {
		if err := s.Update(context.Background(), func(tx kv.Txn) error { return tx.Delete(key) }); err != nil {
			t.Error(err)
		}
	})
	var got []byte
	if err := s.View(t.Context(), func(r kv.Reader) error {
		var err error
		got, err = r.Get(key)
		return err
	}); err != nil {
		t.Fatalf("View over TLS: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("Get over TLS = %q, want %q", got, want)
	}
}

// A client whose CA did not sign the cluster's certificate cannot verify the
// servers, so its Open gives up when its context ends rather than connecting.
func TestOpenOverTLSRefusesAnotherCA(t *testing.T) {
	cf, tls, otherCA := tlsCluster(t)
	if !ownProcess(t) {
		return
	}
	tls.CAFile = otherCA
	ctx, cancel := context.WithTimeout(t.Context(), refuseWait)
	defer cancel()
	s, err := fdbkv.Open(ctx, fdbkv.Options{ClusterFile: cf, TLS: tls, Prefix: fdbkvtest.Prefix()})
	if err == nil {
		_ = s.Close()
		t.Fatalf("Open over TLS with a CA that did not sign the cluster's certificate (%s): a store, want an error", otherCA)
	}
}
