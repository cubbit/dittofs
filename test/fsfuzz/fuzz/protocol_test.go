//go:build linux

package fuzz

import (
	"strings"
	"testing"

	"golang.org/x/sys/unix"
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

// An NFS plan draws only what the Linux NFS client can express: no ACE edit
// or DOS attribute, v4.2-only operations only under vers=4.2, and one of the
// NFS roots.
func TestNFSPlansDrawOnlyNFSOps(t *testing.T) {
	for gen := 1; gen <= LatestGen; gen++ {
		for round := uint64(1); round <= 500; round++ {
			p, err := Generate("nfs", gen, round)
			if err != nil {
				t.Fatal(err)
			}
			if _, ok := NFSRoots[p.Root]; !ok {
				t.Fatalf("nfs gen %d round %d: root %q is not an NFS root", gen, round, p.Root)
			}
			for _, s := range p.Steps {
				if !nfsProtocol.Can(s.Op) {
					t.Fatalf("nfs gen %d round %d: plan draws %s", gen, round, s.Op)
				}
				if smbOnlyOps[s.Op] {
					t.Fatalf("nfs gen %d round %d: plan draws SMB-only %s", gen, round, s.Op)
				}
			}
		}
	}
}

var smbOnlyOps = map[string]bool{
	"getacl": true, "setacl": true, "setowner": true, "aceadd": true, "acedel": true,
	"aceedit": true, "getdosattr": true, "setdosattr": true, "getbtime": true,
	"setbtime": true, "setsparse": true,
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

// A gated operation is refused unless the plan's generator and mount
// options can draw it.
func TestParseRefusesUngatedOp(t *testing.T) {
	for _, tc := range []struct {
		name  string
		head  string
		step  string
		valid bool
	}{
		{"gen 3 symlink", "# fsfuzz plan gen=3 round=1 root=open mount-options=mfsymlinks=yes", "01 alice symlink f0 target=f1", false},
		{"gen 4 symlink without mfsymlinks", "# fsfuzz plan gen=4 round=1 root=open", "01 alice symlink f0 target=f1", false},
		{"gen 4 symlink with mfsymlinks", "# fsfuzz plan gen=4 round=1 root=open mount-options=mfsymlinks=yes", "01 alice symlink f0 target=f1", true},
		{"gen 4 mknod without sfu", "# fsfuzz plan gen=4 round=1 root=open", "01 alice mknod f0 0644 type=fifo", false},
		{"gen 4 mknod with sfu", "# fsfuzz plan gen=4 round=1 root=open mount-options=sfu=yes", "01 alice mknod f0 0644 type=fifo", true},
		{"nfs symlink", "# fsfuzz plan proto=nfs gen=4 round=1 root=open", "01 alice symlink f0 target=f1", false},
		{"nfs gen 5 symlink", "# fsfuzz plan proto=nfs gen=5 round=1 root=open", "01 alice symlink f0 target=f1", true},
		{"nfs gen 4 mknod", "# fsfuzz plan proto=nfs gen=4 round=1 root=open", "01 alice mknod f0 0644 type=fifo", false},
		{"nfs gen 5 mknod fifo", "# fsfuzz plan proto=nfs gen=5 round=1 root=open", "01 alice mknod f0 0644 type=fifo", true},
		{"nfs gen 5 mknod sock", "# fsfuzz plan proto=nfs gen=5 round=1 root=open", "01 alice mknod f0 0644 type=sock", true},
		{"nfs gen 5 mknod chr as alice", "# fsfuzz plan proto=nfs gen=5 round=1 root=open", "01 alice mknod f0 0644 type=chr", false},
		{"nfs gen 5 mknod chr as admin", "# fsfuzz plan proto=nfs gen=5 round=1 root=open", "01 admin mknod f0 0644 type=chr", true},
		{"nfs gen 5 mknod blk as admin", "# fsfuzz plan proto=nfs gen=5 round=1 root=open", "01 admin mknod f0 0644 type=blk", true},
		{"nfs gen 9 setxattr without 4.2", "# fsfuzz plan proto=nfs gen=9 round=1 root=open", "01 alice setxattr f0 name=user.a value=seq:1 flags=0", false},
		{"nfs gen 9 setxattr with 4.1", "# fsfuzz plan proto=nfs gen=9 round=1 root=open mount-options=vers=4.1", "01 alice setxattr f0 name=user.a value=seq:1 flags=0", false},
		{"nfs gen 9 setxattr with 4.2", "# fsfuzz plan proto=nfs gen=9 round=1 root=open mount-options=vers=4.2", "01 alice setxattr f0 name=user.a value=seq:1 flags=0", true},
		{"nfs gen 6 setxattr with 4.2", "# fsfuzz plan proto=nfs gen=6 round=1 root=open mount-options=vers=4.2", "01 alice setxattr f0 name=user.a value=seq:1 flags=0", false},
		{"empty target", "# fsfuzz plan gen=4 round=1 root=open mount-options=mfsymlinks=yes", "01 alice symlink f0 target=", false},
		{"overlong target", "# fsfuzz plan gen=4 round=1 root=open mount-options=mfsymlinks=yes", "01 alice symlink f0 target=" + strings.Repeat("x", maxSymlinkTarget+1), false},
	} {
		_, err := ParsePlan(strings.NewReader(tc.head + "\n" + tc.step + "\n"))
		if tc.valid && err != nil {
			t.Errorf("%s: %v, want it accepted", tc.name, err)
		}
		if !tc.valid && err == nil {
			t.Errorf("%s: accepted, want it refused", tc.name)
		}
	}
}

// A node type outside the domain is refused at parse, not at run time.
func TestParseRefusesMknodTypeOutsideDomain(t *testing.T) {
	head := "# fsfuzz plan gen=4 round=1 root=open mount-options=sfu=yes\n"
	if _, err := ParsePlan(strings.NewReader(head + "01 alice mknod f0 0644 type=sock\n")); err == nil {
		t.Fatal("type=sock parsed, want it refused")
	}
}

// StepAllowed keeps the generator gate apart from the mount gate.
func TestStepAllowedNeedsBothGenerationAndOption(t *testing.T) {
	opts := map[string]string{"mfsymlinks": "yes"}
	if smbProtocol.StepAllowed("symlink", 3, opts) {
		t.Error("generator 3 allowed a symlink")
	}
	if !smbProtocol.StepAllowed("symlink", 4, opts) {
		t.Error("generator 4 refused a symlink with mfsymlinks")
	}
	if smbProtocol.StepAllowed("symlink", 4, nil) {
		t.Error("generator 4 allowed a symlink without mfsymlinks")
	}
}

// A gated operation resolved against a mount that does not carry it is
// refused, so a plan built in code cannot smuggle one past the parser.
func TestResolveRefusesGatedOpWithoutOption(t *testing.T) {
	r := &Runner{env: Env{Proto: "smb", RefRoot: t.TempDir(), DutRoot: t.TempDir()}, resolver: testResolver()}
	for _, s := range []Step{
		{Op: "symlink", Args: map[string]string{"path": "f0", "target": "f1"}},
		{Op: "mknod", Args: map[string]string{"path": "f0", "mode": "0644", "type": "fifo"}},
	} {
		if _, err := r.resolve(1, "r1", SideRef, 1, s); err == nil {
			t.Errorf("%s resolved without its option, want it refused", s.Op)
		}
	}
}

// An NFSv4.2 gated operation is refused unless the effective mount options
// name vers=4.2, including the fixture's base version when the plan drew none.
func TestResolveNFSV42Gate(t *testing.T) {
	step := Step{User: "alice", Op: "setxattr", Args: map[string]string{
		"path": "f0", "name": "user.a", "value": "seq:1", "flags": "0",
	}}
	no := &Runner{env: Env{Proto: "nfs", Vers: "4.1", RefRoot: t.TempDir(), DutRoot: t.TempDir()}, resolver: testResolver()}
	if _, err := no.resolve(1, "r1", SideRef, 1, step); err == nil {
		t.Error("setxattr resolved on a 4.1 fixture without vers=4.2")
	}
	// Generated gen 6+ runs require a --vers 3 base, so this covers the
	// resolve gate with a base-filled version for a manually built plan.
	base := &Runner{env: Env{Proto: "nfs", Vers: "4.2", RefRoot: t.TempDir(), DutRoot: t.TempDir()}, resolver: testResolver()}
	if _, err := base.resolve(1, "r1", SideRef, 1, step); err != nil {
		t.Errorf("setxattr on a 4.2 base fixture: %v", err)
	}
	mounted := &Runner{env: Env{Proto: "nfs", Vers: "3", RefRoot: t.TempDir(), DutRoot: t.TempDir()}, resolver: testResolver()}
	mounted.mount.done(map[string]string{"vers": "4.2"})
	if _, err := mounted.resolve(1, "r1", SideRef, 1, step); err != nil {
		t.Errorf("setxattr with vers=4.2 mounted: %v", err)
	}
}

// A gated operation resolves with its option mounted, and mknod carries the
// FIFO type bits.
func TestResolveGatedOpsWithOption(t *testing.T) {
	r := &Runner{env: Env{Proto: "smb", RefRoot: t.TempDir(), DutRoot: t.TempDir()}, resolver: testResolver()}
	r.mount.done(map[string]string{"mfsymlinks": "yes", "sfu": "yes"})
	req, err := r.resolve(1, "r1", SideRef, 1, Step{Op: "symlink", Args: map[string]string{"path": "f1", "target": "f0"}})
	if err != nil || req.Target != "f0" {
		t.Fatalf("symlink: %+v, %v", req, err)
	}
	req, err = r.resolve(1, "r1", SideRef, 1, Step{Op: "mknod", Args: map[string]string{"path": "p0", "mode": "0644", "type": "fifo"}})
	if err != nil {
		t.Fatal(err)
	}
	if req.Mode&unix.S_IFIFO == 0 || req.Mode&0o777 != 0o644 {
		t.Fatalf("mknod mode %#o, want 0644|S_IFIFO", req.Mode)
	}
}

// NFS resolves every node type in its domain, keeps devices admin-only and
// bounds opens so a FIFO cannot wait for a peer.
func TestResolveNFSNodeTypesAndBoundedOpen(t *testing.T) {
	r := &Runner{env: Env{Proto: "nfs", RefRoot: t.TempDir(), DutRoot: t.TempDir()}, resolver: testResolver()}
	for typ, want := range map[string]uint32{
		"fifo": unix.S_IFIFO, "sock": unix.S_IFSOCK, "chr": unix.S_IFCHR, "blk": unix.S_IFBLK,
	} {
		user := "alice"
		if typ == "chr" || typ == "blk" {
			user = "admin"
		}
		req, err := r.resolve(1, "r1", SideRef, 1, Step{User: user, Op: "mknod", Args: map[string]string{
			"path": "p0", "mode": "0644", "type": typ}})
		if err != nil {
			t.Fatalf("mknod %s: %v", typ, err)
		}
		if req.Mode&unix.S_IFMT != want || req.Mode&0o777 != 0o644 {
			t.Errorf("mknod %s mode %#o, want 0644|%#o", typ, req.Mode, want)
		}
	}
	if _, err := r.resolve(1, "r1", SideRef, 1, Step{User: "alice", Op: "mknod", Args: map[string]string{
		"path": "p0", "mode": "0644", "type": "chr"}}); err == nil {
		t.Error("non-admin chr resolved, want it refused")
	}
	req, err := r.resolve(1, "r1", SideRef, 1, Step{Op: "open", Args: map[string]string{
		"path": "f0", "flags": "O_RDONLY", "mode": "0644"}, Out: "alice.h0"})
	if err != nil {
		t.Fatal(err)
	}
	if !req.NoBlock {
		t.Error("NFS open is not bounded")
	}
}

// The NFS drawable mount options never drop nodev or nosymfollow, so a
// symlink cannot leave the round directory and a device cannot be opened.
func TestNFSMountOptionsKeepNodevAndNosymfollow(t *testing.T) {
	badDrop := map[string]bool{"nodev": true, "nosymfollow": true, "nosuid": true}
	badAdd := map[string]bool{"dev": true, "symfollow": true, "suid": true}
	for _, o := range nfsMountOptions {
		for _, v := range o.Values {
			for _, tok := range v.Drop {
				if badDrop[tok] {
					t.Errorf("option %s=%s drops %s", o.Name, v.V, tok)
				}
			}
			for _, tok := range v.Add {
				if badAdd[tok] || strings.HasPrefix(tok, "dev=") || strings.HasPrefix(tok, "suid=") {
					t.Errorf("option %s=%s adds %s", o.Name, v.V, tok)
				}
			}
		}
	}
}

// A node type outside the domain is also refused at resolve.
func TestResolveRefusesMknodTypeOutsideDomain(t *testing.T) {
	r := &Runner{env: Env{Proto: "smb", RefRoot: t.TempDir(), DutRoot: t.TempDir()}, resolver: testResolver()}
	r.mount.done(map[string]string{"sfu": "yes"})
	s := Step{Op: "mknod", Args: map[string]string{"path": "f0", "mode": "0644", "type": "sock"}}
	if _, err := r.resolve(1, "r1", SideRef, 1, s); err == nil {
		t.Fatal("type=sock resolved, want it refused")
	}
}

// A link target cannot escape the round directory, at parse or at resolve.
func TestParseRefusesEscapingLinkTarget(t *testing.T) {
	head := "# fsfuzz plan gen=4 round=1 root=open mount-options=mfsymlinks=yes\n"
	r := &Runner{env: Env{Proto: "smb", RefRoot: t.TempDir(), DutRoot: t.TempDir()}, resolver: testResolver()}
	r.mount.done(map[string]string{"mfsymlinks": "yes"})
	for _, target := range []string{"../x", "/etc/passwd", "d0/../../x"} {
		step := "01 alice symlink f0 target=" + target + "\n"
		if _, err := ParsePlan(strings.NewReader(head + step)); err == nil {
			t.Errorf("%s: parsed, want it refused", target)
		}
		s := Step{User: "alice", Op: "symlink", Args: map[string]string{"path": "f0", "target": target}}
		if _, err := r.resolve(1, "r1", SideRef, 1, s); err == nil {
			t.Errorf("%s: resolved, want it refused", target)
		}
	}
}

// The minimiser never removes an option a remaining step needs.
func TestMountOptionShrinksKeepGatedOps(t *testing.T) {
	p := &Plan{Proto: "smb", Gen: 4, Root: "open",
		MountOptions: map[string]string{"mfsymlinks": "yes", "rsize": "4096"},
		Steps:        []Step{{User: "alice", Op: "symlink", Args: map[string]string{"path": "f0", "target": "f1"}}}}
	for _, cand := range mountOptionShrinks(p) {
		if _, ok := cand.MountOptions["mfsymlinks"]; !ok {
			t.Fatalf("shrank away mfsymlinks while a symlink step remains: %v", cand.MountOptions)
		}
	}
}

// Under sfu every open is bounded: an SFU FIFO is a SYSTEM file, so a
// blocking open could wait for a peer the plan never supplies.
func TestResolveBoundsOpensUnderSFU(t *testing.T) {
	r := &Runner{env: Env{Proto: "smb", RefRoot: t.TempDir(), DutRoot: t.TempDir()}, resolver: testResolver()}
	r.mount.done(map[string]string{"sfu": "yes"})
	req, err := r.resolve(1, "r1", SideRef, 1, Step{Op: "open", Args: map[string]string{
		"path": "f0", "flags": "O_RDONLY", "mode": "0644"}, Out: "alice.h0"})
	if err != nil {
		t.Fatal(err)
	}
	if !req.NoBlock {
		t.Error("open under sfu is not bounded")
	}
	r.mount.done(map[string]string{"sfu": "no"})
	req, err = r.resolve(1, "r1", SideRef, 1, Step{Op: "open", Args: map[string]string{
		"path": "f0", "flags": "O_RDONLY", "mode": "0644"}, Out: "alice.h0"})
	if err != nil {
		t.Fatal(err)
	}
	if req.NoBlock {
		t.Error("open without sfu is bounded")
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

// NFS vers is a drawable domain at generator 6, and EffectiveOn keeps a gen
// <=5 run on a v4 fixture honest about the version it mounted.
func TestNFSVersDomainAndEffectiveOn(t *testing.T) {
	pr, err := ProtocolFor("nfs")
	if err != nil {
		t.Fatal(err)
	}
	o := pr.MountOption("vers")
	if o == nil || o.Default != "3" || o.Since != 6 {
		t.Fatalf("vers option %+v, want Default 3 Since 6", o)
	}
	for _, v := range []string{"3", "4.0", "4.1", "4.2"} {
		if !pr.HasMountValue("vers", v) {
			t.Errorf("vers=%s is not in the domain", v)
		}
	}
	for _, v := range []string{"2", "4", "4.3", "5", ""} {
		if pr.HasMountValue("vers", v) {
			t.Errorf("vers=%q should not be in the domain", v)
		}
	}
	if got := pr.EffectiveOn(map[string]string{"vers": "4.1"}, nil)["vers"]; got != "4.1" {
		t.Errorf("gen 5 on a 4.1 base: effective vers %q, want 4.1", got)
	}
	if got := pr.EffectiveOn(map[string]string{"vers": "4.1"}, map[string]string{"vers": "4.0"})["vers"]; got != "4.0" {
		t.Errorf("drawn vers did not win: %q, want 4.0", got)
	}
	if got := pr.EffectiveOn(map[string]string{"vers": "4.2"}, nil)["vers"]; got != "4.2" {
		t.Errorf("base 4.2: effective vers %q, want 4.2", got)
	}
	if got := pr.EffectiveOn(map[string]string{"vers": "9"}, nil)["vers"]; got != "3" {
		t.Errorf("base outside the domain took effect: %q, want the default 3", got)
	}
	smb, _ := ProtocolFor("smb")
	if got := smb.EffectiveOn(nil, map[string]string{"cache": "strict"})["vers"]; got != "3.1.1" {
		t.Errorf("SMB with an empty base: vers %q, want its default", got)
	}
}
