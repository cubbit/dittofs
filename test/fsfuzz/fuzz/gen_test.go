//go:build linux

package fuzz

import (
	"crypto/sha256"
	"encoding/hex"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/test/fsfuzz/sd"
)

func testResolver() *sd.Resolver {
	r := &sd.Resolver{Domain: sd.MustSID("S-1-5-21-1-2-3"), Accounts: map[string]sd.SID{}}
	for i, n := range []string{"alice", "bob", "carol", "Administrator", "devs", "engineering", "fuzzers"} {
		r.Accounts[n] = sd.MustSID("S-1-5-21-1-2-3-" + string(rune('0'+i)) + "100")
	}
	return r
}

// Every generated plan formats, parses back to the same text, and every
// value in it resolves: sizes evaluate, descriptors parse, flags are known.
func TestGeneratedPlansRoundTrip(t *testing.T) {
	res := testResolver()
	for _, proto := range []string{"smb", "nfs"} {
		for gen := 1; gen <= LatestGen; gen++ {
			for round := uint64(1); round <= 2000; round++ {
				p, _ := Generate(proto, gen, round)
				if len(p.Steps) != StepsPerPlan {
					t.Fatalf("%s gen %d round %d: %d steps", proto, gen, round, len(p.Steps))
				}
				users := map[string]bool{}
				for _, s := range p.Steps {
					users[s.User] = true
				}
				if len(users) < 2 {
					t.Fatalf("%s gen %d round %d names one user", proto, gen, round)
				}
				text := p.Format()
				q, err := ParsePlan(strings.NewReader(text))
				if err != nil {
					t.Fatalf("%s gen %d round %d: parse: %v\n%s", proto, gen, round, err, text)
				}
				if q.Format() != text {
					t.Fatalf("%s gen %d round %d: round trip differs:\n%s\n---\n%s", proto, gen, round, text, q.Format())
				}
				for _, s := range p.Steps {
					for _, k := range []string{"off", "off2", "len"} {
						if v, ok := s.Args[k]; ok {
							if _, err := EvalSize(v); err != nil {
								t.Fatalf("%s gen %d round %d: %v", proto, gen, round, err)
							}
						}
					}
					if v, ok := s.Args["sd"]; ok {
						if _, err := res.Parse(v); err != nil {
							t.Fatalf("%s gen %d round %d: sd %q: %v", proto, gen, round, v, err)
						}
					}
					if s.Op == "open" {
						if _, err := parseFlags(s.Args["flags"], openFlagNames); err != nil {
							t.Fatalf("%s gen %d round %d: %v", proto, gen, round, err)
						}
					}
					if s.Op == "setsparse" && s.User != "admin" {
						t.Fatalf("%s gen %d round %d: setsparse as %s", proto, gen, round, s.User)
					}
					if s.Op == "symlink" {
						if err := planPath(s.Args["target"]); err != nil {
							t.Fatalf("%s gen %d round %d: target %q: %v", proto, gen, round, s.Args["target"], err)
						}
					}
				}
			}
		}
	}
}

// Test N is always the same plan: the first 2000 rounds of generator 1 are
// pinned, enough that a small change to one draw's weight moves the hash.
// A change that moves this hash changes what every test number means and
// belongs in a new generator version.
func TestGeneratorV1IsFrozen(t *testing.T) {
	h := sha256.New()
	for round := uint64(1); round <= 2000; round++ {
		p, _ := Generate("smb", 1, round)
		// The pin covers the plan a released smbfuzz drew: only the header's
		// tool name changed with the rename, so it is normalized back.
		h.Write([]byte(strings.Replace(p.Format(), "# fsfuzz plan", "# smbfuzz plan", 1)))
	}
	got := hex.EncodeToString(h.Sum(nil))
	const want = "17b275b0a1becba7d425168d423fab989cde0ddb4ac3dfd3c55c251ea9ed0723"
	if got != want {
		t.Fatalf("generator 1 changed: hash %s, pinned %s", got, want)
	}
}

// Test N of generator 2 is fixed too: its tables are frozen with it, so
// reordering an option, or adding one without a Since above 2, is a silent
// renumbering.
func TestGeneratorV2IsFrozen(t *testing.T) {
	want := map[string]string{
		"smb": "316f0187daf323259d7809efa4d149b92a680def4782379afce524c8ca96c9e4",
		"nfs": "a75b60c2676072fd0e5e17a62b66d37bc71d770d94a7aeaa1b0357012bde2e26",
	}
	for proto, pin := range want {
		h := sha256.New()
		for round := uint64(1); round <= 2000; round++ {
			p, _ := Generate(proto, 2, round)
			h.Write([]byte(p.Format()))
		}
		if got := hex.EncodeToString(h.Sum(nil)); got != pin {
			t.Errorf("%s generator 2 changed: hash %s, pinned %s", proto, got, pin)
		}
	}
}

// Test N of generator 3 is fixed too: its tables are frozen with it, so a
// later change to a weight or a domain value is a generator 4.
func TestGeneratorV3IsFrozen(t *testing.T) {
	want := map[string]string{
		"smb": "a592049ffa1b015ae520e0165874faac9ff6df90f87bd7fd26880f7ed0872820",
		"nfs": "62477c63f09950051bfdf655071e6a6aa6e78f69190a834a51ee41e800df3b30",
	}
	for proto, pin := range want {
		h := sha256.New()
		for round := uint64(1); round <= 2000; round++ {
			p, err := Generate(proto, 3, round)
			if err != nil {
				t.Fatal(err)
			}
			h.Write([]byte(p.Format()))
		}
		if got := hex.EncodeToString(h.Sum(nil)); got != pin {
			t.Errorf("%s generator 3 changed: hash %s, pinned %s", proto, got, pin)
		}
	}
}

// Test N of generator 4 is fixed too: its step table depends on the options
// it drew, so a change to a weight, a domain or a gate is generator 5.
func TestGeneratorV4IsFrozen(t *testing.T) {
	want := map[string]string{
		"smb": "6a78947169ff21defbfd54ff915eff2a9726b68c18c6f43ffb07d3c17870e50b",
		"nfs": "de9c509b83e8045062d4bffee9308bea37a1e614adabcfebdad4dcff4deb5bce",
	}
	for proto, pin := range want {
		h := sha256.New()
		for round := uint64(1); round <= 2000; round++ {
			p, err := Generate(proto, 4, round)
			if err != nil {
				t.Fatal(err)
			}
			h.Write([]byte(p.Format()))
		}
		if got := hex.EncodeToString(h.Sum(nil)); got != pin {
			t.Errorf("%s generator 4 changed: hash %s, pinned %s", proto, got, pin)
		}
	}
}

// Test N of generator 5 is fixed too: NFS draws the link and node ops
// without a gate and its own node-type domain.
func TestGeneratorV5IsFrozen(t *testing.T) {
	want := map[string]string{
		"smb": "6470b66ff2d26e5837abdd0e2cd73b63364830ddc18a397b4f0c85e75c31be6e",
		"nfs": "db8e84a795727a37000bc46c1d175de008dd1428134461fb138ef2d584a573d7",
	}
	for proto, pin := range want {
		h := sha256.New()
		for round := uint64(1); round <= 2000; round++ {
			p, err := Generate(proto, 5, round)
			if err != nil {
				t.Fatal(err)
			}
			h.Write([]byte(p.Format()))
		}
		if got := hex.EncodeToString(h.Sum(nil)); got != pin {
			t.Errorf("%s generator 5 changed: hash %s, pinned %s", proto, got, pin)
		}
	}
}

// Test N of generator 6 is fixed too: NFS draws its version per epoch.
func TestGeneratorV6IsFrozen(t *testing.T) {
	want := map[string]string{
		"smb": "11aab6ba0c7a3c5650080944d30f632729a3ba9c2ad1d5f95feb7d43f979bd64",
		"nfs": "d11714f4dbe69abbbdad7d209ae016ef7216513911aee42e84ee6c3be4b374da",
	}
	for proto, pin := range want {
		h := sha256.New()
		for round := uint64(1); round <= 2000; round++ {
			p, err := Generate(proto, 6, round)
			if err != nil {
				t.Fatal(err)
			}
			h.Write([]byte(p.Format()))
		}
		if got := hex.EncodeToString(h.Sum(nil)); got != pin {
			t.Errorf("%s generator 6 changed: hash %s, pinned %s", proto, got, pin)
		}
	}
}

// Version 9 is fixed too: NFS adds the v4.2 version value and the
// v4.2-only operations.
func TestGeneratorV9IsFrozen(t *testing.T) {
	want := map[string]string{
		"smb": "f9aead1d9bb48e41ffe9994db66164ef59ade75e931d00ea37cd96eb8449c4a2",
		"nfs": "52821e1046930f165e7764495bc1fbb75105e6974e1bc6c4fc6afe54492f4b70",
	}
	for proto, pin := range want {
		h := sha256.New()
		for round := uint64(1); round <= 2000; round++ {
			p, err := Generate(proto, 9, round)
			if err != nil {
				t.Fatal(err)
			}
			h.Write([]byte(p.Format()))
		}
		if got := hex.EncodeToString(h.Sum(nil)); got != pin {
			t.Errorf("%s generator 9 changed: hash %s, pinned %s", proto, got, pin)
		}
	}
}

// Generator 9 draws the v4.2-only operations only under vers=4.2, and draws
// each of them at least once.
func TestGeneratorV9DrawsV42Ops(t *testing.T) {
	v42Only := map[string]bool{
		"fallocate": true, "setxattr": true, "getxattr": true,
		"listxattr": true, "removexattr": true, "ficlone_range": true,
	}
	seen := map[string]bool{}
	for round := uint64(1); round <= 20000; round++ {
		p, err := Generate("nfs", 9, round)
		if err != nil {
			t.Fatal(err)
		}
		eff := nfsProtocol.Effective(p.MountOptions)
		vers := eff["vers"]
		if vers == "4.2" {
			seen["vers=4.2"] = true
		}
		for _, s := range p.Steps {
			if v42Only[s.Op] {
				if vers != "4.2" {
					t.Fatalf("round %d: %s drawn under vers=%s", round, s.Op, vers)
				}
				seen[s.Op] = true
			}
		}
	}
	for _, want := range []string{"vers=4.2", "fallocate", "setxattr", "getxattr", "listxattr", "removexattr", "ficlone_range"} {
		if !seen[want] {
			t.Errorf("20000 rounds never drew %s", want)
		}
	}
}

// Where the effective version is not 4.2, generator 9's steps, tree and root
// are generator 8's: a v4.2-only difference can never change a v3 plan.
func TestGeneratorV9KeepsV8StepsWithoutV42(t *testing.T) {
	for round := uint64(1); round <= 5000; round++ {
		p9, err := Generate("nfs", 9, round)
		if err != nil {
			t.Fatal(err)
		}
		if nfsProtocol.Effective(p9.MountOptions)["vers"] == "4.2" {
			continue
		}
		p8, err := Generate("nfs", 8, round)
		if err != nil {
			t.Fatal(err)
		}
		if p9.Root != p8.Root || !reflect.DeepEqual(p8.Tree, p9.Tree) || stepsText(p9) != stepsText(p8) {
			t.Fatalf("round %d: gen 9 differs from gen 8 without vers=4.2:\n%s\n---\n%s", round, stepsText(p8), stepsText(p9))
		}
	}
}

// Generator 9 changes no SMB step or option: its new behaviour is NFS-only.
func TestGeneratorV9KeepsSMBV8(t *testing.T) {
	for round := uint64(1); round <= 5000; round++ {
		p8, err := Generate("smb", 8, round)
		if err != nil {
			t.Fatal(err)
		}
		p9, err := Generate("smb", 9, round)
		if err != nil {
			t.Fatal(err)
		}
		if stepsText(p8) != stepsText(p9) || !maps.Equal(p8.MountOptions, p9.MountOptions) {
			t.Fatalf("round %d: SMB gen 9 differs from gen 8", round)
		}
	}
}

// Generator 4 draws the operations and the options that serve them together:
// no symlink or readlink without mfsymlinks, no mknod without sfu.
func TestGeneratorV4DrawsGatedOps(t *testing.T) {
	seen := map[string]bool{}
	for round := uint64(1); round <= 20000; round++ {
		p, err := Generate("smb", 4, round)
		if err != nil {
			t.Fatal(err)
		}
		eff := smbProtocol.Effective(p.MountOptions)
		for _, s := range p.Steps {
			if !smbProtocol.Can(s.Op) {
				continue
			}
			switch s.Op {
			case "symlink", "readlink":
				if eff["mfsymlinks"] != "yes" {
					t.Fatalf("round %d: %s without mfsymlinks", round, s.Op)
				}
			case "mknod":
				if eff["sfu"] != "yes" {
					t.Fatalf("round %d: mknod without sfu", round)
				}
			default:
				continue
			}
			seen[s.Op] = true
		}
		if eff["mfsymlinks"] == "yes" {
			seen["mfsymlinks"] = true
		}
		if eff["sfu"] == "yes" {
			seen["sfu"] = true
		}
	}
	for _, want := range []string{"symlink", "readlink", "mknod", "mfsymlinks", "sfu"} {
		if !seen[want] {
			t.Errorf("20000 rounds never drew %s", want)
		}
	}
}

// Where neither gate is drawn, generator 4's steps are generator 1's: the
// only difference a version-4 round can show is its mount.
func TestGeneratorV4KeepsV1StepsWithoutGates(t *testing.T) {
	for round := uint64(1); round <= 5000; round++ {
		p4, _ := Generate("smb", 4, round)
		eff := smbProtocol.Effective(p4.MountOptions)
		if eff["mfsymlinks"] != "no" || eff["sfu"] != "no" {
			continue
		}
		p1, _ := Generate("smb", 1, round)
		if stepsText(p4) != stepsText(p1) {
			t.Fatalf("round %d: gen 4 differs from gen 1 without a gate:\n%s\n---\n%s", round, stepsText(p1), stepsText(p4))
		}
	}
}

// Generator 5 draws symlink, readlink and mknod for NFS without any mount
// gate, draws every NFS node type, keeps device nodes admin-only, and is
// deterministic.
func TestGeneratorV5DrawsNFSLinksAndNodes(t *testing.T) {
	seen := map[string]bool{}
	types := map[string]bool{}
	for round := uint64(1); round <= 20000; round++ {
		p, err := Generate("nfs", 5, round)
		if err != nil {
			t.Fatal(err)
		}
		q, err := Generate("nfs", 5, round)
		if err != nil {
			t.Fatal(err)
		}
		if p.Format() != q.Format() {
			t.Fatalf("round %d: a rerun drew a different plan", round)
		}
		for _, s := range p.Steps {
			if smbOnlyOps[s.Op] {
				t.Fatalf("round %d: NFS plan draws SMB-only %s", round, s.Op)
			}
			switch s.Op {
			case "symlink", "readlink", "mknod":
				seen[s.Op] = true
			}
			if s.Op == "mknod" {
				typ := s.Args["type"]
				if !slices.Contains([]string{"fifo", "sock", "chr", "blk"}, typ) {
					t.Fatalf("round %d: mknod type %q outside the NFS domain", round, typ)
				}
				types[typ] = true
				if (typ == "chr" || typ == "blk") && s.User != "admin" {
					t.Fatalf("round %d: %s node drawn as %s", round, typ, s.User)
				}
			}
		}
	}
	for _, want := range []string{"symlink", "readlink", "mknod"} {
		if !seen[want] {
			t.Errorf("20000 rounds never drew %s", want)
		}
	}
	for _, want := range []string{"fifo", "sock", "chr", "blk"} {
		if !types[want] {
			t.Errorf("20000 rounds never drew mknod type %s", want)
		}
	}
}

// Generator 5 changes no SMB step: its new operations are NFS-only.
func TestGeneratorV5KeepsSMBV4Steps(t *testing.T) {
	for round := uint64(1); round <= 5000; round++ {
		p4, err := Generate("smb", 4, round)
		if err != nil {
			t.Fatal(err)
		}
		p5, err := Generate("smb", 5, round)
		if err != nil {
			t.Fatal(err)
		}
		if stepsText(p4) != stepsText(p5) {
			t.Fatalf("round %d: SMB gen 5 steps differ from gen 4:\n%s\n---\n%s", round, stepsText(p4), stepsText(p5))
		}
		if !maps.Equal(p4.MountOptions, p5.MountOptions) {
			t.Fatalf("round %d: SMB gen 5 mount options differ: %v, want %v", round, p5.MountOptions, p4.MountOptions)
		}
	}
}

// Round 79698 is all admin until the device step is forced admin; the
// two-user redraw must keep the plan valid (the device becomes a FIFO).
func TestGeneratorV5TwoUserRedrawKeepsDeviceAdminOnly(t *testing.T) {
	p, err := Generate("nfs", 5, 79698)
	if err != nil {
		t.Fatal(err)
	}
	users := map[string]bool{}
	for _, s := range p.Steps {
		users[s.User] = true
		if s.Op == "mknod" && (s.Args["type"] == "chr" || s.Args["type"] == "blk") && s.User != "admin" {
			t.Fatalf("step %s: %s node as %s", FormatStep(0, s), s.Args["type"], s.User)
		}
	}
	if len(users) < 2 {
		t.Fatal("round 79698 names one user")
	}
	last := p.Steps[len(p.Steps)-1]
	if last.Op != "mknod" || last.Args["type"] != "fifo" {
		t.Fatalf("round 79698 last step = %s, want the device turn into a fifo mknod", FormatStep(0, last))
	}
	if _, err := ParsePlan(strings.NewReader(p.Format())); err != nil {
		t.Fatalf("round 79698 does not parse: %v\n%s", err, p.Format())
	}
}

// A plan's drawn mount options are printed in its header and read back, so a
// round that failed with them replays with the same client.
func TestMountOptionsRoundTrip(t *testing.T) {
	p := &Plan{Proto: "smb", Gen: 1, Round: 7, Root: "open",
		MountOptions: map[string]string{"cache": "none", "rsize": "4096"}}
	q, err := ParsePlan(strings.NewReader(p.Format()))
	if err != nil {
		t.Fatal(err)
	}
	if !maps.Equal(p.MountOptions, q.MountOptions) {
		t.Errorf("mount options %v, want %v", q.MountOptions, p.MountOptions)
	}
}

// stepsText renders a plan's steps without its header, tree or options.
func stepsText(p *Plan) string {
	var b strings.Builder
	for i, s := range p.Steps {
		b.WriteString(FormatStep(i+1, s) + "\n")
	}
	return b.String()
}

func TestEvalSize(t *testing.T) {
	for expr, want := range map[string]int64{
		"0": 0, "4096+1": 4097, "2^20+2^13": 1<<20 + 8192, "chunk.max+1": 16<<20 + 1,
		"chunk.max-1": 16<<20 - 1, "block-1+4097": 8<<20 - 1 + 4097,
		"4096-1": 4095, "2^20+2^13-1": 1<<20 + 8191,
	} {
		got, err := EvalSize(expr)
		if err != nil || got != want {
			t.Errorf("%s = %d, %v; want %d", expr, got, err, want)
		}
	}
}

func TestParseQuotedPath(t *testing.T) {
	p, err := ParsePlan(strings.NewReader("01 alice open \"a b\" O_RDONLY 0644 -> alice.h0\n02 bob pwrite bob.h1 off=4096+1 len=1 data=seq\n"))
	if err != nil {
		t.Fatal(err)
	}
	if p.Steps[0].Args["path"] != "a b" || p.Steps[1].Args["off"] != "4096+1" || p.Steps[0].Out != "alice.h0" {
		t.Fatalf("%+v", p.Steps)
	}
}

// Test N of generator 7 is fixed: its tables are frozen with it.
func TestGeneratorV7IsFrozen(t *testing.T) {
	want := map[string]string{"smb": "8c985b1acb3f07452abce23274027022a45207bee9b4324455eab7ff11933d66", "nfs": "c7e803559f29ba9952a7a976fe21e358f57b9670ff6e1373f41db4cb5a8c7448"}
	for proto, pin := range want {
		h := sha256.New()
		for round := uint64(1); round <= 2000; round++ {
			p, err := Generate(proto, 7, round)
			if err != nil {
				t.Fatal(err)
			}
			h.Write([]byte(p.Format()))
		}
		if got := hex.EncodeToString(h.Sum(nil)); got != pin {
			t.Errorf("%s generator 7 changed: hash %s, pinned %s", proto, got, pin)
		}
	}
}

// Test N of generator 8 is fixed: its tables are frozen with it.
func TestGeneratorV8IsFrozen(t *testing.T) {
	want := map[string]string{"smb": "6e2ee6e895b968825ec1d25341c0d76ae8f7d8d8076874100d51e3a031837398", "nfs": "5c9c93ee50042511f790b8ac9827bfbdd53f5929f907abb7c9776d6487fd80e4"}
	for proto, pin := range want {
		h := sha256.New()
		for round := uint64(1); round <= 2000; round++ {
			p, err := Generate(proto, 8, round)
			if err != nil {
				t.Fatal(err)
			}
			h.Write([]byte(p.Format()))
		}
		if got := hex.EncodeToString(h.Sum(nil)); got != pin {
			t.Errorf("%s generator 8 changed: hash %s, pinned %s", proto, got, pin)
		}
	}
}

// Test N of generator 9 is fixed: its widened NFS tables are frozen with it.
func TestGeneratorV9IsFrozen(t *testing.T) {
	want := map[string]string{
		"smb": "f9aead1d9bb48e41ffe9994db66164ef59ade75e931d00ea37cd96eb8449c4a2",
		"nfs": "d53f59690470dd2d773b774082fccef527122eb85860315af49c91f5f9c5e050",
	}
	for proto, pin := range want {
		h := sha256.New()
		for round := uint64(1); round <= 2000; round++ {
			p, err := Generate(proto, 9, round)
			if err != nil {
				t.Fatal(err)
			}
			h.Write([]byte(p.Format()))
		}
		if got := hex.EncodeToString(h.Sum(nil)); got != pin {
			t.Errorf("%s generator 9 changed: hash %s, pinned %s", proto, got, pin)
		}
	}
}
