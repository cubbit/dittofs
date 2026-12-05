//go:build linux

package fuzz

import (
	"strings"
	"testing"
)

// narrowProtocol is a protocol table that expresses only stat, so the
// refusal at parse and resolve has a step it must reject.
func narrowProtocol(t *testing.T) {
	t.Helper()
	Protocols["narrow"] = &Protocol{
		Name:  "narrow",
		Ops:   []WeightedChoice[string]{{"stat", 1}},
		Roots: []WeightedChoice[string]{{"open", 1}},
	}
	t.Cleanup(func() { delete(Protocols, "narrow") })
}

func TestParseRefusesOpOutsideProtocol(t *testing.T) {
	narrowProtocol(t)
	_, err := ParsePlan(strings.NewReader("# fsfuzz plan proto=narrow gen=1 round=1 root=open\n" +
		"01 alice aceadd f0 part=dacl index=0 (D;;0x1;;;bob)\n"))
	if err == nil || !strings.Contains(err.Error(), "expresses no aceadd") {
		t.Fatalf("parse: %v, want the operation refused", err)
	}
}

func TestParseRefusesUnknownProtocol(t *testing.T) {
	_, err := ParsePlan(strings.NewReader("# fsfuzz plan proto=nope gen=1 round=1 root=open\n"))
	if err == nil || !strings.Contains(err.Error(), `unknown protocol "nope"`) {
		t.Fatalf("parse: %v, want the protocol refused", err)
	}
}

func TestParseRefusesMountOptionOutsideDomain(t *testing.T) {
	for _, opt := range []string{"vers=9", "nonsense=1"} {
		_, err := ParsePlan(strings.NewReader("# fsfuzz plan gen=1 round=1 root=open mount-options=" + opt + "\n"))
		if err == nil || !strings.Contains(err.Error(), "not in the smb domain") {
			t.Errorf("%s: %v, want the mount option refused", opt, err)
		}
	}
}

func TestResolveRefusesOpOutsideProtocol(t *testing.T) {
	narrowProtocol(t)
	r := &Runner{env: Env{Proto: "narrow", RefRoot: t.TempDir(), DutRoot: t.TempDir()}, resolver: testResolver()}
	_, err := r.resolve(1, "r1", SideRef, 1, Step{Op: "aceadd", Args: map[string]string{"path": "f0"}})
	if err == nil || !strings.Contains(err.Error(), "expresses no aceadd") {
		t.Fatalf("resolve: %v, want the operation refused", err)
	}
}
