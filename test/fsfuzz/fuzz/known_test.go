//go:build linux

package fuzz

import (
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

// An NFS known entry can be scoped to a drawn version, and a gen-5 plan on a
// 4.1 base matches it through the effective set.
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
	if err := load("vers: \"4.2\""); err == nil {
		t.Error("vers=4.2 where accepted")
	}
	pr, _ := ProtocolFor("nfs")
	eff := pr.EffectiveOn(map[string]string{"vers": "4.1"}, nil)
	k := &Known{Entries: []KnownEntry{{Signature: "stat:size:file", Reason: "r", Issue: "#1", Where: map[string]string{"vers": "4.1"}}}}
	if !k.Match("stat:size:file", eff) {
		t.Error("a gen 5 plan on a 4.1 base did not match where vers=4.1")
	}
}
