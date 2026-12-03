//go:build unix

package nfs

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// The holder reads a setting's certificate files outside its lock: get takes
// that lock for every connection accepted, so a slow disk during a settings
// change would stall them all. The certificate is a FIFO, whose write side
// opens only once load is reading it and whose read ends only once the test
// closes it.
func TestLoadReadsNoFileUnderTheLock(t *testing.T) {
	s, _ := tlsSettings(t, "require", nil)

	pem, err := os.ReadFile(s.TLS.CertFile)
	if err != nil {
		t.Fatal(err)
	}

	set := s.TLS

	set.CertFile = filepath.Join(t.TempDir(), "cert.fifo")
	if err := syscall.Mkfifo(set.CertFile, 0o600); err != nil {
		t.Fatal(err)
	}

	// A test that failed leaves no goroutine blocked on the FIFO: holding both
	// its sides lets an open that still waits for the other one return.
	t.Cleanup(func() {
		f, err := os.OpenFile(set.CertFile, os.O_RDWR|syscall.O_NONBLOCK, 0)
		if err == nil {
			_ = f.Close()
		}
	})

	holder := newTLSConfigs(nil)
	loaded := make(chan error, 1)

	go func() {
		_, err := holder.load(set)
		loaded <- err
	}()

	opened := make(chan *os.File, 1)

	go func() {
		w, err := os.OpenFile(set.CertFile, os.O_WRONLY, 0)
		if err != nil {
			t.Error(err)
		}

		opened <- w
	}()

	var w *os.File
	select {
	case w = <-opened:
	case err := <-loaded:
		t.Fatalf("load ended before it read the certificate file: %v", err)
	case <-within(t).Done():
		t.Fatal("load never opened the certificate file")
	}

	if w == nil {
		t.FailNow()
	}

	if holder.mu.TryLock() {
		holder.mu.Unlock()
	} else {
		t.Error("load holds the lock while it reads the certificate file")
	}

	// The file is written and closed whatever the lock said, so load ends.
	if _, err := w.Write(pem); err != nil {
		t.Fatal(err)
	}

	if err := w.Close(); err != nil {
		t.Fatal(err)
	}

	select {
	case err := <-loaded:
		if err != nil {
			t.Fatalf("load: %v", err)
		}
	case <-within(t).Done():
		t.Fatal("load did not end once the certificate file was closed")
	}

	// The configuration is kept: a second load of the setting reads nothing.
	if err := os.Remove(set.CertFile); err != nil {
		t.Fatal(err)
	}

	if _, err := holder.load(set); err != nil {
		t.Errorf("the second load of the setting: %v", err)
	}
}
