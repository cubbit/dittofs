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

// An NFS plan draws only what the Linux NFS client can express: no ACE edit,
// DOS attribute or NFSv4.2-only operation, and one of the NFS roots.
func TestNFSPlansDrawOnlyNFSOps(t *testing.T) {
	for round := uint64(1); round <= 500; round++ {
		p, err := Generate("nfs", 1, round)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := NFSRoots[p.Root]; !ok {
			t.Fatalf("round %d: root %q is not an NFS root", round, p.Root)
		}
		for _, s := range p.Steps {
			if !nfsProtocol.Can(s.Op) {
				t.Fatalf("round %d: NFS plan draws %s", round, s.Op)
			}
			if smbOnlyOps[s.Op] {
				t.Fatalf("round %d: NFS plan draws SMB-only %s", round, s.Op)
			}
		}
	}
}

var smbOnlyOps = map[string]bool{
	"getacl": true, "setacl": true, "setowner": true, "aceadd": true, "acedel": true,
	"aceedit": true, "getdosattr": true, "setdosattr": true, "getbtime": true,
	"setbtime": true, "setsparse": true, "fallocate": true, "ficlone_range": true,
	"getxattr": true, "setxattr": true, "removexattr": true, "listxattr": true,
}

func TestParseRefusesOpOutsideProtocol(t *testing.T) {
	narrowProtocol(t)
	for op, step := range map[string]string{
		"aceadd":   "01 alice aceadd f0 part=dacl index=0 (D;;0x1;;;bob)\n",
		"setbtime": "01 alice setbtime f0 t=0\n",
	} {
		_, err := ParsePlan(strings.NewReader("# fsfuzz plan proto=narrow gen=1 round=1 root=open\n" + step))
		if err == nil || !strings.Contains(err.Error(), "expresses no "+op) {
			t.Errorf("%s: %v, want the operation refused", op, err)
		}
	}
}

func TestParseRefusesUnknownProtocol(t *testing.T) {
	_, err := ParsePlan(strings.NewReader("# fsfuzz plan proto=nope gen=1 round=1 root=open\n"))
	if err == nil || !strings.Contains(err.Error(), `unknown protocol "nope"`) {
		t.Fatalf("parse: %v, want the protocol refused", err)
	}
}

func TestParseRefusesMalformedMountOption(t *testing.T) {
	_, err := ParsePlan(strings.NewReader("# fsfuzz plan gen=1 round=1 root=open mount-options=vers\n"))
	if err == nil || !strings.Contains(err.Error(), "has no value") {
		t.Fatalf("parse: %v, want the option refused", err)
	}
}

func TestParseRefusesRootOutsideProtocol(t *testing.T) {
	_, err := ParsePlan(strings.NewReader("# fsfuzz plan gen=1 round=1 root=nonsense\n"))
	if err == nil || !strings.Contains(err.Error(), "not in the smb domain") {
		t.Fatalf("parse: %v, want the root refused", err)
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
	for op, s := range map[string]Step{
		"aceadd":   {Op: "aceadd", Args: map[string]string{"path": "f0"}},
		"setbtime": {Op: "setbtime", Args: map[string]string{"path": "f0", "t": "0"}},
	} {
		_, err := r.resolve(1, "r1", SideRef, 1, s)
		if err == nil || !strings.Contains(err.Error(), "expresses no "+op) {
			t.Errorf("%s: resolve: %v, want the operation refused", op, err)
		}
	}
}

func TestResolveRunsTreeSetupOutsideProtocol(t *testing.T) {
	narrowProtocol(t)
	r := &Runner{env: Env{Proto: "narrow", RefRoot: t.TempDir(), DutRoot: t.TempDir()}, resolver: testResolver()}
	// The tree's own steps are not plan steps: a protocol that draws no
	// setbtime still resolves the setup step that sets a tree object's.
	if _, err := r.resolveTree(1, "r1", SideRef, 1, Step{Op: "setbtime", Args: map[string]string{"path": "f0", "t": "1500000000.0"}}); err != nil {
		t.Fatalf("resolve tree step: %v, want it resolved", err)
	}
}
