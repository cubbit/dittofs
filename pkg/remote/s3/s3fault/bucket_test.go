package s3fault

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Record starts a ledger with its header, appends under the same header, and
// refuses, leaving the file as it was, a ledger another service's line, or no
// header, starts.
func TestRecordChecksTheLedgersHeader(t *testing.T) {
	ours := LedgerHeader("https://s3.example.com", "fr-par")
	ledger := filepath.Join(t.TempDir(), "ledger")
	for _, name := range []string{"dittofs-test-a", "dittofs-test-b"} {
		if err := Record(ledger, ours, name); err != nil {
			t.Fatalf("Record(%s) under its own header: %v, want nil", name, err)
		}
	}
	// A header ending in a space, as a variable may, matches its own
	// trimmed line.
	if err := Record(ledger, ours+" ", "dittofs-test-b"); err != nil {
		t.Fatalf("Record(dittofs-test-b) under its own header and a space: %v, want nil", err)
	}
	want := ours + "\ndittofs-test-a\ndittofs-test-b\ndittofs-test-b\n"
	if got, err := os.ReadFile(ledger); err != nil || string(got) != want {
		t.Fatalf("ledger after the Records: %q, %v; want %q", got, err, want)
	}

	for _, c := range []struct{ name, held string }{
		{"another endpoint", LedgerHeader("https://s3.other.example", "fr-par") + "\ndittofs-test-a\n"},
		{"another region", LedgerHeader("https://s3.example.com", "nl-ams") + "\ndittofs-test-a\n"},
		{"no header", "dittofs-test-a\n"},
	} {
		file := filepath.Join(t.TempDir(), "ledger")
		if err := os.WriteFile(file, []byte(c.held), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := Record(file, ours, "dittofs-test-c"); err == nil || !strings.Contains(err.Error(), "first line") {
			t.Errorf("Record on a ledger of %s: %v, want an error naming its first line", c.name, err)
		}
		if got, err := os.ReadFile(file); err != nil || string(got) != c.held {
			t.Errorf("ledger of %s after a refused Record: %q, %v; want it as it was, %q", c.name, got, err, c.held)
		}
	}
}
