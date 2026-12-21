//go:build linux

package fuzz

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// known.yaml's rule is enforced: each entry has a reason and an issue or a
// spec, and names a signature no other entry names.
func TestLoadKnownEnforcesTheRule(t *testing.T) {
	dir := t.TempDir()
	load := func(text string) error {
		p := filepath.Join(dir, "known.yaml")
		if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := LoadKnown(p)
		return err
	}
	for _, text := range []string{
		"divergences: []\n",
		"divergences:\n- {signature: getacl:owner:alice/bob, reason: r, issue: \"#123\"}\n",
		"divergences:\n- {signature: getacl:owner:alice/bob, reason: r, issue: https://github.com/cubbit/dittofs/issues/1}\n",
		"divergences:\n- {signature: stat:size:dir, reason: r, spec: RFC 22 §12.2}\n",
	} {
		if err := load(text); err != nil {
			t.Errorf("%q: %v", text, err)
		}
	}
	for _, x := range []struct{ text, want string }{
		{"divergences:\n- {signature: stat:size:dir, reason: noise}\n", "needs an issue"},
		{"divergences:\n- {signature: stat:size:dir, reason: r, issue: soon}\n", "neither a number nor a URL"},
		{"divergences:\n- {signature: stat:size:dir, reason: r, issue: \"1\"}\n- {signature: stat:size:dir, reason: s, issue: \"2\"}\n", "listed twice"},
		{"divergences:\n- {signature: stat:size:dir, reason: r, isue: \"1\"}\n", "not found"},
		{"divergences:\n- {signature: stat:size:dir, issue: \"1\"}\n", "a signature and a reason"},
	} {
		if err := load(x.text); err == nil || !strings.Contains(err.Error(), x.want) {
			t.Errorf("%q: %v, want an error saying %q", x.text, err, x.want)
		}
	}
	if err := load(""); err != nil {
		t.Errorf("an empty file: %v", err)
	}
	if _, err := LoadKnown("../known-smb.yaml", "smb"); err != nil {
		t.Errorf("the repository's SMB list: %v", err)
	}
	if _, err := LoadKnown("../known-nfs.yaml", "nfs"); err != nil {
		t.Errorf("the repository's NFS list: %v", err)
	}
}

// With a protocol, LoadKnown checks every where against the mount domain and
// requires one for mount:refused, so neither can mute every set.
func TestLoadKnownValidatesWhere(t *testing.T) {
	dir := t.TempDir()
	load := func(text string) error {
		p := filepath.Join(dir, "known.yaml")
		if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := LoadKnown(p, "smb")
		return err
	}
	if err := load("divergences:\n- {signature: stat:size:file, reason: r, issue: \"#1\", where: {cache: strict}}\n"); err != nil {
		t.Errorf("a valid where: %v", err)
	}
	for _, x := range []struct{ text, want string }{
		{"divergences:\n- {signature: stat:size:file, reason: r, issue: \"#1\", where: {}}\n", "where is empty"},
		{"divergences:\n- {signature: stat:size:file, reason: r, issue: \"#1\", where: {nope: strict}}\n", "not a smb mount value"},
		{"divergences:\n- {signature: stat:size:file, reason: r, issue: \"#1\", where: {cache: nope}}\n", "not a smb mount value"},
		{"divergences:\n- {signature: \"mount:refused\", reason: r, issue: \"#1\"}\n", "needs a where"},
	} {
		if err := load(x.text); err == nil || !strings.Contains(err.Error(), x.want) {
			t.Errorf("%q: %v, want %q", x.text, err, x.want)
		}
	}
}

// An NFS known entry can be scoped to a version, and a gen-5 plan on a 4.1
// base matches it through the effective set.
func TestKnownWhereNFSScopesVers(t *testing.T) {
	dir := t.TempDir()
	load := func(where string) error {
		p := filepath.Join(dir, "known.yaml")
		text := "divergences:\n- {signature: stat:size:file, reason: r, issue: \"#1\", where: {" + where + "}}\n"
		if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := LoadKnown(p, "nfs")
		return err
	}
	if err := load("vers: \"4.1\""); err != nil {
		t.Errorf("vers=4.1 where refused: %v", err)
	}
	if err := load("vers: \"4.2\""); err != nil {
		t.Errorf("vers=4.2 where refused: %v", err)
	}
	if err := load("vers: \"4.3\""); err == nil {
		t.Error("vers=4.3 where accepted")
	}
	pr, _ := ProtocolFor("nfs")
	eff := pr.EffectiveOn(map[string]string{"vers": "4.1"}, nil)
	k := &Known{Entries: []KnownEntry{{Signature: "stat:size:file", Reason: "r", Issue: "#1", Where: map[string]string{"vers": "4.1"}}}}
	if !k.Match("stat:size:file", eff) {
		t.Error("a gen 5 plan on a 4.1 base did not match where vers=4.1")
	}
}

// The repository's NFS list records the observed DittoFS divergences with
// exact signatures and scopes: the NLM flock difference is v3-only, and none
// of the entries mutes directory attributes or a neighbouring signature.
func TestKnownNFSDivergences(t *testing.T) {
	k, err := LoadKnown("../known-nfs.yaml", "nfs")
	if err != nil {
		t.Fatal(err)
	}
	pr, err := ProtocolFor("nfs")
	if err != nil {
		t.Fatal(err)
	}
	eff3 := pr.EffectiveOn(map[string]string{"vers": "3"}, nil)
	eff41 := pr.EffectiveOn(map[string]string{"vers": "4.1"}, nil)
	if !k.Match("flock:errno:ENOLCK/OK", eff3) {
		t.Error("flock:errno:ENOLCK/OK does not match under vers=3")
	}
	if k.Match("flock:errno:ENOLCK/OK", eff41) {
		t.Error("flock:errno:ENOLCK/OK matched under vers=4.1; it is an NLM/v3 difference")
	}
	for _, tc := range []struct{ sig, why string }{
		{"stat:size:dir", "directory size must stay a comparer note, not a known entry"},
		{"lstat:size:dir", "directory size must stay a comparer note, not a known entry"},
		{"fstat:size:dir", "directory size must stay a comparer note, not a known entry"},
		{"lstat:size:symlink", "a symlink's size is its target's length on both servers"},
		{"stat:size:file", "neighbouring signature"},
		{"lock:errno:ENOLCK/OK", "neighbouring signature"},
		{"flock:errno:EAGAIN/OK", "neighbouring signature"},
		{"flock:errno:OK/ENOLCK", "neighbouring signature"},
	} {
		if k.Match(tc.sig, eff3) {
			t.Errorf("%s matched; %s", tc.sig, tc.why)
		}
	}
}

// Every corpus plan is one this build reads and writes back the same: replay
// is by hand, so nothing else notices a plan the format has left behind.
func TestCorpusPlansParse(t *testing.T) {
	files, err := filepath.Glob("../corpus/*.plan")
	if err != nil || len(files) == 0 {
		t.Fatalf("corpus plans: %v, %v, want at least one", files, err)
	}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		p, err := ParsePlan(bytes.NewReader(b))
		if err != nil {
			t.Errorf("%s: %v", f, err)
			continue
		}
		if got := p.Format(); got != string(b) {
			t.Errorf("%s reads back as\n%swant\n%s", f, got, b)
		}
	}
}
