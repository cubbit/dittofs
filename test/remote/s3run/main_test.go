package main

import (
	"bytes"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// Fake keys, which no service knows; the secret holds each character
// URL encoding changes.
const (
	fakeID     = "AKIDFAKESTUB"
	fakeSecret = "fake/secret+stub="
	plant      = "dittofs-plant-canary"
)

// scwStub puts on PATH, alone, an scw that answers config get with the fake
// keys, a fault injected at the process edge in the CLI's place.
func scwStub(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the scw stub is a shell script")
	}
	dir := t.TempDir()
	body := "#!/bin/sh\ncase \"$3\" in\naccess-key) echo " + fakeID + " ;;\nsecret-key) echo '" + fakeSecret + "' ;;\nesac\n"
	if err := os.WriteFile(filepath.Join(dir, "scw"), []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
}

func TestLeaks(t *testing.T) {
	enc := url.QueryEscape(fakeSecret)
	for _, c := range []struct {
		name, data string
		want       bool
	}{
		{"clean output", "--- PASS: TestPut (0.10s)\nok  pkg 1.2s\n", false},
		{"the key ID", "id " + fakeID + " here", true},
		{"the secret", "secret " + fakeSecret, true},
		{"the secret URL-encoded, upper hex", "q=" + enc, true},
		{"the secret URL-encoded, lower hex", "q=" + strings.ToLower(enc), true},
		{"a signature", "Authorization: AWS4-HMAC-SHA256 Credential=x, Signature=abc", true},
		{"an echoed signature", "<SignatureProvided>abc</SignatureProvided>", true},
		{"the plant", "log: " + plant, true},
	} {
		if got := leaks([]byte(c.data), fakeID, fakeSecret, plant, ""); got != c.want {
			t.Errorf("leaks(%s) = %v, want %v", c.name, got, c.want)
		}
	}
	if !strings.Contains(enc, "%2F") || !strings.Contains(enc, "%2B") || !strings.Contains(enc, "%3D") {
		t.Fatalf("the fake secret's encoding %q escapes none of / + =, so the encoded rows check nothing", enc)
	}
}

// check, holding keys loaded from a source in its own memory, catches a
// planted key in a file and says so without the key; a clean file passes; and
// with no keys to search for it fails rather than passing vacuously.
func TestCheckCatchesAPlantedKey(t *testing.T) {
	scwStub(t)
	vars := map[string]string{"DITTOFS_TEST_S3_PROFILE": "scw", "DITTOFS_TEST_S3_PLANT": plant}
	lookup := func(k string) string { return vars[k] }
	dir := t.TempDir()
	for _, c := range []struct {
		name, data string
		want       int
	}{
		{"clean", "ok  github.com/cubbit/dittofs/pkg/remote/s3 12.3s\n", clean},
		{"the secret", "a log line " + fakeSecret + "\n", leaked},
		{"the secret URL-encoded", "GET /?X-Amz-Credential=" + url.QueryEscape(fakeSecret) + "\n", leaked},
		{"the key ID", "key " + fakeID + "\n", leaked},
		{"the plant", plant + "\n", leaked},
	} {
		file := filepath.Join(dir, c.name)
		if err := os.WriteFile(file, []byte(c.data), 0o600); err != nil {
			t.Fatal(err)
		}
		var stdout, stderr bytes.Buffer
		if got := run([]string{"check", file, "out.txt"}, lookup, &stdout, &stderr); got != c.want {
			t.Errorf("check of %s: exit %d, want %d", c.name, got, c.want)
		}
		if out := stdout.String() + stderr.String(); strings.Contains(out, fakeSecret) || strings.Contains(out, fakeID) {
			t.Errorf("check of %s printed a key", c.name)
		}
	}

	file := filepath.Join(dir, "clean")
	var stderr bytes.Buffer
	if got := run([]string{"check", file, "out.txt"}, func(string) string { return "" }, &bytes.Buffer{}, &stderr); got != failed {
		t.Errorf("check with no keys: exit %d, want %d (no pass with nothing to search for)", got, failed)
	}
	if got := run([]string{"check", filepath.Join(dir, "absent"), "out.txt"}, lookup, &bytes.Buffer{}, &stderr); got != failed {
		t.Errorf("check of a missing file: exit %d, want %d", got, failed)
	}
}

// A message s3run writes that holds a key is withheld.
func TestGuardedWithholdsAKey(t *testing.T) {
	var w bytes.Buffer
	g := guarded{&w, []string{fakeID, fakeSecret}}
	_, _ = g.Write([]byte("s3run: creating bucket b: api error: key " + fakeID + "\n"))
	_, _ = g.Write([]byte("s3run: removed bucket b\n"))
	if strings.Contains(w.String(), fakeID) || !strings.Contains(w.String(), "withheld") || !strings.Contains(w.String(), "removed bucket b") {
		t.Errorf("guarded output %q: want the key's message withheld and the other kept", w.String())
	}
}

// remove reaches only the buckets its ledger lists, refusing a listed name no
// run makes before any request, and takes a missing ledger as nothing made.
func TestRemoveRefusesANameNoRunMakes(t *testing.T) {
	scwStub(t)
	vars := map[string]string{
		"DITTOFS_TEST_S3_PROFILE": "scw", "DITTOFS_TEST_S3_ENDPOINT": "https://127.0.0.1:1", "DITTOFS_TEST_S3_REGION": "fr-par",
	}
	lookup := func(k string) string { return vars[k] }
	dir := t.TempDir()
	if got := run([]string{"remove", filepath.Join(dir, "absent")}, lookup, &bytes.Buffer{}, &bytes.Buffer{}); got != clean {
		t.Errorf("remove with no ledger: exit %d, want %d", got, clean)
	}
	ledger := filepath.Join(dir, "ledger")
	if err := os.WriteFile(ledger, []byte("someone-elses-bucket\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	if got := run([]string{"remove", ledger}, lookup, &bytes.Buffer{}, &stderr); got != failed || !strings.Contains(stderr.String(), "not removed") {
		t.Errorf("remove of someone-elses-bucket: exit %d, stderr %q; want %d and not removed", got, stderr.String(), failed)
	}
}
