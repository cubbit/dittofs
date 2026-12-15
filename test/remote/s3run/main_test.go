package main

import (
	"bytes"
	"net"
	"net/url"
	"os"
	"path/filepath"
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

// keyVars are the key variables holding the fake keys.
func keyVars(more map[string]string) func(string) string {
	vars := map[string]string{"DITTOFS_TEST_S3_ACCESS_KEY_ID": fakeID, "DITTOFS_TEST_S3_SECRET_ACCESS_KEY": fakeSecret}
	for k, v := range more {
		vars[k] = v
	}
	return func(k string) string { return vars[k] }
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

// check, holding the run's keys in its own memory, catches a
// planted key in a file and says so without the key; a clean file passes; and
// with no keys to search for it fails rather than passing vacuously.
func TestCheckCatchesAPlantedKey(t *testing.T) {
	lookup := keyVars(map[string]string{"DITTOFS_TEST_S3_PLANT": plant})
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

// remove reaches only the buckets its ledger lists in a shape a run makes,
// refusing any other name before any request, takes a missing ledger as
// nothing made, and fails on a bucket it could not remove.
func TestRemoveRefusesANameNoRunMakes(t *testing.T) {
	// An address nothing listens on, so a request sent by mistake fails fast.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	lookup := keyVars(map[string]string{"DITTOFS_TEST_S3_ENDPOINT": "https://" + addr, "DITTOFS_TEST_S3_REGION": "fr-par"})
	dir := t.TempDir()
	if got := run([]string{"remove", filepath.Join(dir, "absent")}, lookup, &bytes.Buffer{}, &bytes.Buffer{}); got != clean {
		t.Errorf("remove with no ledger: exit %d, want %d", got, clean)
	}
	for _, name := range []string{
		"someone-elses-bucket", "dittofs-prod", "dittofs-run-0123456789abcde", "dittofs-run-0123456789ABCDEF",
		"dittofs-test-abcdefghijklmnopqrstuvwxy", "dittofs-test-abcdefghijklmnopqrstuvwxy1",
	} {
		ledger := filepath.Join(dir, "ledger")
		if err := os.WriteFile(ledger, []byte(header(lookup)+"\n"+name+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		var stderr bytes.Buffer
		if got := run([]string{"remove", ledger}, lookup, &bytes.Buffer{}, &stderr); got != failed || !strings.Contains(stderr.String(), "not removed") {
			t.Errorf("remove of %s: exit %d, stderr %q; want %d and not removed", name, got, stderr.String(), failed)
		}
	}

	// A bucket of a run's shape that cannot be removed, the endpoint being
	// dead, fails remove, the status run.sh keeps the ledger on; remove
	// leaves the ledger as it was.
	ledger := filepath.Join(dir, "ledger")
	const name = "dittofs-run-0123456789abcdef"
	if err := os.WriteFile(ledger, []byte(header(lookup)+"\n"+name+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	if got := run([]string{"remove", ledger}, lookup, &bytes.Buffer{}, &stderr); got != failed || !strings.Contains(stderr.String(), "removing bucket "+name) {
		t.Errorf("remove of %s on a dead endpoint: exit %d, stderr %q; want %d from removing the bucket", name, got, stderr.String(), failed)
	}
	if data, err := os.ReadFile(ledger); err != nil || string(data) != header(lookup)+"\n"+name+"\n" {
		t.Errorf("ledger after a failed remove: %q, %v; want it kept, listing %s", data, err, name)
	}
}

// create starts a ledger with the service's endpoint and region, before the
// bucket it records; remove refuses a ledger naming another service, or none,
// before any request, and leaves it as it was.
func TestRemoveRefusesAnotherServicesLedger(t *testing.T) {
	// An address nothing listens on, so create's request fails after the
	// ledger is written, and a request remove sent by mistake fails too.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	endpoint := "https://" + l.Addr().String()
	_ = l.Close()
	made := keyVars(map[string]string{"DITTOFS_TEST_S3_ENDPOINT": endpoint, "DITTOFS_TEST_S3_REGION": "fr-par"})
	ledger := filepath.Join(t.TempDir(), "ledger")
	if got := run([]string{"create", ledger}, made, &bytes.Buffer{}, &bytes.Buffer{}); got != failed {
		t.Fatalf("create on a dead endpoint: exit %d, want %d", got, failed)
	}
	lines, err := readLines(ledger)
	if err != nil || len(lines) != 2 || lines[0] != "endpoint "+endpoint+" fr-par" || !ours(lines[1]) {
		t.Fatalf("ledger create started: %q, %v; want the endpoint line, then one bucket of a run's shape", lines, err)
	}
	before, _ := os.ReadFile(ledger)

	// A space in the region would write a header readLines reads back
	// trimmed, which no later remove matches: create refuses it first.
	spaced := keyVars(map[string]string{"DITTOFS_TEST_S3_ENDPOINT": endpoint, "DITTOFS_TEST_S3_REGION": "fr-par "})
	unwritten := filepath.Join(t.TempDir(), "ledger")
	if got := run([]string{"create", unwritten}, spaced, &bytes.Buffer{}, &bytes.Buffer{}); got != failed {
		t.Errorf("create with a space in the region: exit %d, want %d", got, failed)
	}
	if _, err := os.Stat(unwritten); !os.IsNotExist(err) {
		t.Errorf("ledger after create with a space in the region: %v, want none written", err)
	}

	for _, c := range []struct {
		name, endpoint, region, why string
	}{
		{"another endpoint", "https://s3.example.invalid", "fr-par", "not on the variables'"},
		{"another region", endpoint, "nl-ams", "not on the variables'"},
	} {
		other := keyVars(map[string]string{"DITTOFS_TEST_S3_ENDPOINT": c.endpoint, "DITTOFS_TEST_S3_REGION": c.region})
		var stderr bytes.Buffer
		if got := run([]string{"remove", ledger}, other, &bytes.Buffer{}, &stderr); got != failed || !strings.Contains(stderr.String(), c.why) || strings.Contains(stderr.String(), "removing bucket") {
			t.Errorf("remove with %s: exit %d, stderr %q; want %d and %q, before any request", c.name, got, stderr.String(), failed, c.why)
		}
		if after, err := os.ReadFile(ledger); err != nil || !bytes.Equal(after, before) {
			t.Errorf("ledger after remove with %s: %q, %v; want it as it was, %q", c.name, after, err, before)
		}
	}

	if err := os.WriteFile(ledger, []byte(lines[1]+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	if got := run([]string{"remove", ledger}, made, &bytes.Buffer{}, &stderr); got != failed || !strings.Contains(stderr.String(), "names no endpoint") {
		t.Errorf("remove of a ledger with no endpoint line: exit %d, stderr %q; want %d and names no endpoint", got, stderr.String(), failed)
	}
	if after, err := os.ReadFile(ledger); err != nil || string(after) != lines[1]+"\n" {
		t.Errorf("ledger with no endpoint line after remove: %q, %v; want it as it was", after, err)
	}
}

// create refuses a ledger another service's endpoint line starts before it
// sends a request, leaving the ledger as it was.
func TestCreateRefusesAnotherServicesLedger(t *testing.T) {
	// An address nothing listens on, so a request create sent by mistake
	// fails, and the exit alone does not show the refusal.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	endpoint := "https://" + l.Addr().String()
	_ = l.Close()
	held := "endpoint https://s3.example.invalid fr-par\n" + runPrefix + "0123\n"
	ledger := filepath.Join(t.TempDir(), "ledger")
	if err := os.WriteFile(ledger, []byte(held), 0o600); err != nil {
		t.Fatal(err)
	}
	vars := keyVars(map[string]string{"DITTOFS_TEST_S3_ENDPOINT": endpoint, "DITTOFS_TEST_S3_REGION": "fr-par"})
	var stderr bytes.Buffer
	if got := run([]string{"create", ledger}, vars, &bytes.Buffer{}, &stderr); got != failed || !strings.Contains(stderr.String(), "first line") || strings.Contains(stderr.String(), "creating bucket") {
		t.Errorf("create on another service's ledger: exit %d, stderr %q; want %d and a refusal naming its first line, before any request", got, stderr.String(), failed)
	}
	if after, err := os.ReadFile(ledger); err != nil || string(after) != held {
		t.Errorf("ledger after a refused create: %q, %v; want it as it was, %q", after, err, held)
	}
}

// ours takes the two shapes runs make, and nothing else.
func TestOursTakesOnlyTheShapesRunsMake(t *testing.T) {
	for name, want := range map[string]bool{
		"dittofs-run-0123456789abcdef":            true,
		"dittofs-test-abcdefghijklmnopqrstuvwxyz": true,
		"dittofs-run-0123456789abcde":             false,
		"dittofs-run-0123456789abcdefa":           false,
		"dittofs-run-0123456789abcdef01":          false,
		"dittofs-run-0123456789ABCDEF":            false,
		"dittofs-run-0123456789abcdeg":            false,
		"dittofs-test-abcdefghijklmnopqrstuvwxy":  false,
		"dittofs-prod":                            false,
		"dittofs-":                                false,
	} {
		if got := ours(name); got != want {
			t.Errorf("ours(%q) = %v, want %v", name, got, want)
		}
	}
}
