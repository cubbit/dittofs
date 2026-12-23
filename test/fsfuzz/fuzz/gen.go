//go:build linux

package fuzz

import (
	"fmt"
	"path"
	"strings"

	"github.com/cubbit/dittofs/test/fsfuzz/sd"
)

// StepsPerPlan is the plan length (DESIGN.md §5.2).
const StepsPerPlan = 12

// LatestGen is the newest generator version, the default.
const LatestGen = 10

// Generate returns round's plan for a protocol and generator version.
//
// A released version stays fixed: its own code answers for the steps, and a
// shared option table entry cannot enter it before the generator that
// introduced it (the option's Since), so its pinned hash does not move.
// Version 2 draws the same steps and tree as version 1 and adds the client
// mount options, so a difference between the two is attributable to the
// mount. Version 3 adds the SMB dialect to those options. Version 4 draws
// symlink, readlink and mknod where the mount options carry them, and the
// mfsymlinks and sfu options that make them reach the server. Version 5 draws
// the same operations for NFS without a mount gate, and adds sock, chr and
// blk to the NFS node-type domain (chr and blk admin-only). Version 6 draws
// the NFS version per epoch; SMB plans are unchanged from version 5. Version 7
// adds the remaining NFSv3 client options (retrans, actimeo, acreg, acdir).
// Version 8 adds the server-side squash mode and limits squash=all NFS rounds
// to the root-owned roots. Version 9 adds NFSv4.2 to the NFS version domain
// and draws the v4.2-only operations (xattrs, fallocate, clone) when an epoch
// mounts with vers=4.2 (adding a vers value can move an epoch among 4.0, 4.1
// and 4.2, but never adds a v4.2 op to a non-4.2 round). SMB plans are
// unchanged from version 8. Version 10 widens the NFS value domains (large
// offsets, holes, non-UTF-8 and multi-byte names, a larger wide directory)
// and adds access, pathconf, readdirplus, opendir and getdents; SMB plans are
// unchanged from version 9.
func Generate(proto string, gen int, round uint64) (*Plan, error) {
	pr, err := ProtocolFor(proto)
	if err != nil {
		return nil, err
	}
	switch gen {
	case 1:
		return genV1(pr, round), nil
	case 2:
		return genV2(pr, round), nil
	case 3:
		return genV3(pr, round), nil
	case 4:
		return genV4(pr, round), nil
	case 5:
		return genV5(pr, round), nil
	case 6:
		return genV6(pr, round), nil
	case 7:
		return genV7(pr, round), nil
	case 8:
		return genV8(pr, round), nil
	case 9:
		return genV9(pr, round), nil
	case 10:
		return genV10(pr, round), nil
	}
	return nil, fmt.Errorf("unknown generator version %d", gen)
}

// mountSalt is the second word of the mount-option stream. It never changes:
// changing it would renumber every test's mount.
const mountSalt = 0x4D4F554E54535A32 // "MOUNTSZ2"

// MountEpoch is how many consecutive rounds share one drawn option set, so a
// night remounts once per epoch instead of once per round. It is part of
// generator 2 and so is frozen with it: changing it needs a new generator
// version whose draw path uses its own epoch. DESIGN.md §5.1 records why it is
// frozen; the round timing table (§12.3) measures the remount cost the
// nightly is sized from.
const MountEpoch = 10

// genV2 is genV1's plan plus the mount options the round drew. The steps and
// tree come from genV1 unchanged, on its own stream, so the same round has
// the same plan in both versions.
func genV2(pr *Protocol, round uint64) *Plan {
	p := genV1(pr, round)
	p.Gen = 2
	p.MountOptions = drawMountOptions(pr, 2, round)
	return p
}

// genV3 is genV1's plan plus gen 2's option table and the SMB dialect.
func genV3(pr *Protocol, round uint64) *Plan {
	p := genV1(pr, round)
	p.Gen = 3
	p.MountOptions = drawMountOptions(pr, 3, round)
	return p
}

// genV4 draws the mount options first, then the steps from the operations
// those options serve. Where an option that gates an operation is off, the
// steps are genV1's, so a difference is attributable to the mount.
func genV4(pr *Protocol, round uint64) *Plan {
	opts := drawMountOptions(pr, 4, round)
	p := genSteps(pr, 4, round, pr.OpsFor(4, opts), opts)
	p.MountOptions = opts
	return p
}

// genV5 is genV4 with the NFS link and node operations ungated. SMB draws
// the same steps and options as genV4.
func genV5(pr *Protocol, round uint64) *Plan {
	opts := drawMountOptions(pr, 5, round)
	p := genSteps(pr, 5, round, pr.OpsFor(5, opts), opts)
	p.MountOptions = opts
	return p
}

// genV7 is genV6 with the remaining NFSv3 client options.
func genV7(pr *Protocol, round uint64) *Plan {
	opts := drawMountOptions(pr, 7, round)
	p := genSteps(pr, 7, round, pr.OpsFor(7, opts), opts)
	p.MountOptions = opts
	return p
}

// genV8 adds the server-side squash mode and restricts roots under squash=all.
func genV8(pr *Protocol, round uint64) *Plan {
	opts := drawMountOptions(pr, 8, round)
	p := genSteps(pr, 8, round, pr.OpsFor(8, opts), opts)
	p.MountOptions = opts
	return p
}

// genV6 draws gen 5's steps and adds the NFS version to the option table.
func genV6(pr *Protocol, round uint64) *Plan {
	opts := drawMountOptions(pr, 6, round)
	p := genSteps(pr, 6, round, pr.OpsFor(6, opts), opts)
	p.MountOptions = opts
	return p
}

// genV9 draws gen 8's steps and options with the v4.2 version value and the
// gated v4.2 operations.
func genV9(pr *Protocol, round uint64) *Plan {
	opts := drawMountOptions(pr, 9, round)
	p := genSteps(pr, 9, round, pr.OpsFor(9, opts), opts)
	p.MountOptions = opts
	return p
}

// genV10 is genV9 with the widened NFS domains and NFS-only operations.
func genV10(pr *Protocol, round uint64) *Plan {
	opts := drawMountOptions(pr, 10, round)
	p := genSteps(pr, 10, round, pr.OpsFor(10, opts), opts)
	p.MountOptions = opts
	return p
}

// drawMountOptions draws 0 to 3 deviations from the fixed set, from a stream
// separate from the plan's, so drawing them never moves a step. A quarter of
// the epochs keep the fixed set, which keeps the baseline exercised. An
// option is only eligible from the generator version that introduced it.
func drawMountOptions(pr *Protocol, gen int, round uint64) map[string]string {
	r := newRNG2(round/MountEpoch, mountSalt)
	if r.Chance(0.25) {
		return nil
	}
	drawn := map[string]string{}
	want := 1 + int(r.Below(3)) // 1..3
	// The eligible set is recomputed after each draw: an option whose Needs
	// fails with what is drawn so far is dropped by rule, not redrawn.
	for len(drawn) < want {
		var names []string
		for i := range pr.MountOptions {
			o := &pr.MountOptions[i]
			if _, ok := drawn[o.Name]; ok {
				continue
			}
			if o.Since > gen {
				continue
			}
			if o.Needs != nil && !o.Needs(pr.Effective(drawn)) {
				continue
			}
			if len(o.Values) < 2 {
				continue
			}
			names = append(names, o.Name)
		}
		if len(names) == 0 {
			break
		}
		name := names[r.Below(uint64(len(names)))]
		o := pr.MountOption(name)
		var vals []MountValue
		var ws []float64
		for _, mv := range o.Values {
			if mv.V == o.Default || mv.Since > gen {
				continue
			}
			vals = append(vals, mv)
			ws = append(ws, mv.W)
		}
		if len(vals) == 0 {
			break
		}
		drawn[name] = vals[r.Weighted(ws)].V
	}
	// A Needs rule may depend on an option drawn later, so re-check the whole
	// set once the draws are in and drop what no longer holds; dropping can
	// free another, so repeat until stable.
	for changed := true; changed; {
		changed = false
		eff := pr.Effective(drawn)
		for k := range drawn {
			if o := pr.MountOption(k); o != nil && o.Needs != nil && !o.Needs(eff) {
				delete(drawn, k)
				changed = true
			}
		}
	}
	if len(drawn) == 0 {
		return nil
	}
	return drawn
}

// RoundRoots are the descriptors a round directory starts with (DESIGN.md §10).
var RoundRoots = map[string]string{
	"open":       "D:(A;OICI;FA;;;WD)",
	"owner-only": "D:(A;OICIIO;FA;;;CO)(A;;0x1200a6;;;DU)(A;OICI;FA;;;DA)",
	"protected":  "D:P(A;;FA;;;alice)(A;OICI;FA;;;DA)",
	"empty":      "D:(A;OICI;FA;;;DA)",
}

// The admin-full entry on owner-only, protected and empty roots keeps the
// round removable by the admin's cleanup (DESIGN.md §10); without it an
// "empty" root would make cleanup take ownership on every round.

// opWeights are DESIGN.md §7.7's weights, flattened: group weight times the
// operation's share of its group.
var opWeights = func() []WeightedChoice[string] {
	groups := []struct {
		w   float64
		ops []WeightedChoice[string]
	}{
		{18, []WeightedChoice[string]{{"open", 3}, {"close", 1}}},
		{20, []WeightedChoice[string]{{"pread", 5}, {"pwrite", 6}, {"write", 2}, {"ftruncate", 2}, {"truncate", 1},
			{"fallocate", 3}, {"lseek", 1}, {"fsync", 0.5}, {"fdatasync", 0.5}, {"copy_file_range", 0.7},
			{"ficlone_range", 0.3}, {"setsparse", 0.5}}},
		{14, []WeightedChoice[string]{{"mkdir", 3}, {"rmdir", 1}, {"unlink", 2}, {"rename", 3}, {"link", 1}, {"readdir", 2}}},
		{12, []WeightedChoice[string]{{"stat", 4}, {"lstat", 1}, {"fstat", 2}, {"utimensat", 1}, {"getdosattr", 1.5},
			{"setdosattr", 2}, {"getbtime", 0.5}, {"setbtime", 0.5}, {"getxattr", 0.5}, {"setxattr", 0.5},
			{"removexattr", 0.5}, {"listxattr", 0.5}, {"statfs", 0.5}, {"chmod", 2}, {"chown", 1}}},
		{14, []WeightedChoice[string]{{"lock", 5}, {"unlock", 3}, {"testlock", 1}, {"flock", 1}}},
		{22, []WeightedChoice[string]{{"getacl", 4}, {"setacl", 3}, {"setowner", 1.5},
			{"aceadd", 2}, {"acedel", 1.5}, {"aceedit", 1.5}}},
	}
	var out []WeightedChoice[string]
	for _, g := range groups {
		var sum float64
		for _, o := range g.ops {
			sum += o.W
		}
		for _, o := range g.ops {
			out = append(out, WeightedChoice[string]{o.V, g.w * o.W / sum})
		}
	}
	return out
}()

type slotRef struct {
	user, slot, path string
	dir              bool
}

type lockRef struct{ path, off, len string }

type genState struct {
	r        *RNG
	proto    *Protocol
	gen      int
	slots    []slotRef
	paths    []string
	locks    []lockRef
	writes   []lockRef         // ranges pwrite and fallocate named, per path
	symlinks []string          // paths an earlier symlink created
	slotOf   map[string]string // slot -> path
	tree     Tree
	pool     []PoolObj
	specials []poolSpecialEntry
	touched  []string  // paths a namespace step changed, and their parents
	sdWrote  []slotRef // descriptor writes so far: who wrote which path
}

func genV1(pr *Protocol, round uint64) *Plan {
	return genSteps(pr, 1, round, pr.Ops, nil)
}

// genSteps draws a plan of gen from ops on the round's step stream. Every
// generator shares this stream, so a version that draws the same operations
// draws the same plan.
func genSteps(pr *Protocol, gen int, round uint64, ops []WeightedChoice[string], opts map[string]string) *Plan {
	r := NewRNG(round)
	p := &Plan{Proto: pr.Name, Gen: gen, Round: round}
	p.Root = PickW(r, pr.RootsFor(gen, opts))
	g := &genState{r: r, proto: pr, gen: gen, slotOf: map[string]string{},
		pool: pr.PoolFor(gen), specials: pr.poolSpecialsFor(gen)}
	p.Tree = g.drawTree()
	g.tree = p.Tree
	for i := 0; i < StepsPerPlan; i++ {
		user := PickW(r, Users)
		op := PickW(r, ops)
		// A handle operation drawn before any open would only hit an empty
		// slot; it becomes an open with probability 0.8 (DESIGN.md §5.4).
		if spec := Ops[op]; spec.Handle && len(g.slots) == 0 && r.Chance(0.8) {
			if op == "getdents" {
				op = "opendir"
			} else {
				op = "open"
			}
		}
		if op == "getdents" && len(g.dirSlots()) == 0 {
			op = "opendir"
		}
		p.Steps = append(p.Steps, g.step(user, op))
	}
	// At least two distinct users: redraw the last step's user from the
	// others. The step keeps its operation and arguments; a handle step whose
	// slot belonged to the old user now names a slot of the new one.
	users := map[string]bool{}
	for _, s := range p.Steps {
		users[s.User] = true
	}
	if len(users) < 2 {
		last := &p.Steps[len(p.Steps)-1]
		if gen >= 5 && last.Op == "mknod" && nodeAdminOnly(last.Args["type"]) {
			// A device mknod is admin-only; redrawing its user would make a
			// plan ParsePlan and resolve refuse. Make the last step a FIFO,
			// which any user may create, before redrawing it.
			last.Args["type"] = "fifo"
		}
		var others []WeightedChoice[string]
		for _, u := range Users {
			if u.V != last.User {
				others = append(others, u)
			}
		}
		nu := PickW(r, others)
		for k, v := range last.Args {
			if (k == "slot" || k == "slot2") && SlotUser(v) == last.User {
				last.Args[k] = nu + strings.TrimPrefix(v, last.User)
			}
		}
		if last.Out != "" {
			last.Out = nu + strings.TrimPrefix(last.Out, last.User)
		}
		last.User = nu
	}
	return p
}

type objKind int

const (
	objAny objKind = iota
	objDir
	objFile
)

// poolPath draws a name from the pool (DESIGN.md §5.4): one the tree created
// with probability 0.7, one it did not otherwise; for an operation meant for
// one kind of object, a name of that kind with probability 0.8.
func (g *genState) poolPath(k objKind) string {
	if k != objAny && !g.r.Chance(0.8) {
		k = objAny
	}
	pick := func(created bool) []string {
		var out []string
		for _, o := range g.pool {
			if g.tree.Has(o.Path) != created || (k == objDir && !o.Dir) || (k == objFile && o.Dir) {
				continue
			}
			out = append(out, o.Path)
		}
		return out
	}
	created := g.r.Chance(0.7)
	cands := pick(created)
	if len(cands) == 0 {
		cands = pick(!created)
	}
	return Pick(g.r, cands)
}

// pathOf draws a path argument: with probability 0.5 one an earlier step
// named, otherwise a pool name (poolPath).
func (g *genState) pathOf(k objKind) string {
	if len(g.paths) > 0 && g.r.Chance(0.5) {
		return Pick(g.r, g.paths)
	}
	p := g.poolPath(k)
	g.paths = append(g.paths, p)
	return p
}

func (g *genState) path() string { return g.pathOf(objAny) }

// observed draws the path of an operation that reads attributes, a listing
// or a descriptor: with probability 0.5 one an earlier namespace step changed
// (its source, its target, their parents, the names that moved with it), so
// what a rename, link or unlink did to the objects around it is looked at.
func (g *genState) observed(k objKind) string {
	if len(g.touched) > 0 && g.r.Chance(0.5) {
		return Pick(g.r, g.touched)
	}
	return g.pathOf(k)
}

func (g *genState) touch(paths ...string) {
	for _, p := range paths {
		if p != "." && p != "" {
			g.touched = append(g.touched, p)
		}
	}
}

// poolFile reports whether the pool has p as a file.
func poolFile(p string) bool {
	for _, o := range Pool {
		if o.Path == p {
			return !o.Dir
		}
	}
	return false
}

func inPool(p string) bool {
	for _, o := range Pool {
		if o.Path == p {
			return true
		}
	}
	return false
}

func (g *genState) poolFile(p string) bool {
	for _, o := range g.pool {
		if o.Path == p {
			return !o.Dir
		}
	}
	return false
}

func (g *genState) inPool(p string) bool {
	for _, o := range g.pool {
		if o.Path == p {
			return true
		}
	}
	return false
}

func (g *genState) poolCreatable(p string) bool {
	for _, s := range g.specials {
		if s.obj.Path == p {
			return s.creatable
		}
	}
	return true
}

func (g *genState) dirSlots() []slotRef {
	var out []slotRef
	for _, s := range g.slots {
		if s.dir {
			out = append(out, s)
		}
	}
	return out
}

func joinRel(dir, name string) string {
	if dir == "." || dir == "" {
		return name
	}
	return dir + "/" + name
}

// sibling is another pool name of the same kind in the same directory.
func sibling(p string) string {
	return siblingIn(Pool, func(q string) bool { return inPool(q) }, p)
}

func (g *genState) sibling(p string) string {
	return siblingIn(g.pool, g.inPool, p)
}

func siblingIn(pool []PoolObj, contains func(string) bool, p string) string {
	alt := map[string]string{"d0": "d1", "d1": "d0", "f0": "f1", "f1": "f0", "e0": "e1", "e1": "e0"}[path.Base(p)]
	if alt == "" {
		return ""
	}
	if q := joinRel(path.Dir(p), alt); contains(q) {
		return q
	}
	return ""
}

// elsewhere lists the pool names with p's base name in another directory at
// p's depth: where a move keeps every name below it in the pool.
func elsewhere(p string) []string {
	return elsewhereIn(Pool, p)
}

func (g *genState) elsewhere(p string) []string {
	return elsewhereIn(g.pool, p)
}

func elsewhereIn(pool []PoolObj, p string) []string {
	var out []string
	depth := strings.Count(p, "/")
	for _, o := range pool {
		if o.Path != p && path.Base(o.Path) == path.Base(p) && strings.Count(o.Path, "/") == depth {
			out = append(out, o.Path)
		}
	}
	return out
}

// openPaths are the paths earlier opens named.
func (g *genState) openPaths(nested bool) []string {
	var out []string
	for _, s := range g.slots {
		if s.dir {
			continue
		}
		if !nested || strings.Contains(s.path, "/") {
			out = append(out, s.path)
		}
	}
	return out
}

// renameArgs draws a rename's source and target (DESIGN.md §7.3). The source
// is, with probability 0.25, a directory above a file an earlier step opened
// (a directory with an open handle below it); with 0.15 a file an earlier
// step opened; with 0.35 a directory; otherwise any path. The target is
// renameTarget's.
func (g *genState) renameArgs() (string, string) {
	r := g.r
	var src string
	nested, open := g.openPaths(true), g.openPaths(false)
	switch x := r.Float(); {
	case x < 0.25 && len(nested) > 0:
		p := Pick(r, nested)
		var above []string
		for d := path.Dir(p); d != "."; d = path.Dir(d) {
			above = append(above, d)
		}
		src = Pick(r, above)
	case x < 0.4 && len(open) > 0:
		src = Pick(r, open)
	case x < 0.75:
		src = g.pathOf(objDir)
	default:
		src = g.path()
	}
	dst := g.renameTarget(src)
	g.touch(src, dst, path.Dir(src), path.Dir(dst))
	g.paths = append(g.paths, dst)
	// The names below the source move below the target: later steps name
	// them there.
	for _, o := range g.pool {
		if strings.HasPrefix(o.Path, src+"/") {
			if moved := dst + strings.TrimPrefix(o.Path, src); g.inPool(moved) {
				g.paths = append(g.paths, moved)
				g.touch(moved)
			}
		}
	}
	for slot, p := range g.slotOf {
		if p == src || strings.HasPrefix(p, src+"/") {
			g.slotOf[slot] = dst + strings.TrimPrefix(p, src)
		}
	}
	return src, dst
}

// renameTarget draws where src goes: with probability 0.3 another name of
// the same kind in its directory (which may exist: a file to replace, a
// directory empty or not); with 0.2 the same name in another directory at the
// same depth, so the subtree that moves stays named by the pool; with 0.1 a
// name inside src itself; with 0.05 src with its last name's case changed,
// when the pool has src as a file (poolSpecial says why not a directory);
// with 0.05 src itself; otherwise any path.
func (g *genState) renameTarget(src string) string {
	r := g.r
	switch x := r.Float(); {
	case x < 0.3:
		if s := g.sibling(src); s != "" {
			return s
		}
	case x < 0.5:
		if alts := g.elsewhere(src); len(alts) > 0 {
			return Pick(r, alts)
		}
	case x < 0.6:
		var inside []string
		for _, o := range g.pool {
			if strings.HasPrefix(o.Path, src+"/") {
				inside = append(inside, o.Path)
			}
		}
		if len(inside) > 0 {
			return Pick(r, inside)
		}
		return src + "/f0"
	case x < 0.65:
		if g.poolFile(src) {
			dir, base := path.Dir(src), path.Base(src)
			return joinRel(dir, strings.ToUpper(base[:1])+base[1:])
		}
	case x < 0.7:
		return src
	}
	return g.path()
}

// linkArgs draws a hard link's source, a file, and its new name: with
// probability 0.4 the same name in another directory, with 0.2 another name
// in the same directory, otherwise any file name.
func (g *genState) linkArgs() (string, string) {
	r := g.r
	src := g.pathOf(objFile)
	var dst string
	switch x := r.Float(); {
	case x < 0.4:
		if alts := g.elsewhere(src); len(alts) > 0 {
			dst = Pick(r, alts)
		}
	case x < 0.6:
		dst = g.sibling(src)
	}
	if dst == "" {
		dst = g.pathOf(objFile)
	}
	g.paths = append(g.paths, dst)
	g.touch(src, dst, path.Dir(dst))
	return src, dst
}

// slot picks a file slot for a handle operation and the user who runs it.
func (g *genState) slot(user string) (string, string) {
	var fileSlots []slotRef
	for _, s := range g.slots {
		if !s.dir {
			fileSlots = append(fileSlots, s)
		}
	}
	if len(fileSlots) > 0 && g.r.Chance(0.85) {
		s := Pick(g.r, fileSlots)
		return s.slot, s.user
	}
	return g.freshFileSlot(user), user
}

// freshFileSlot returns a slot name for user that is not an open directory
// slot; it consumes the same single draw as the old fallback for file slots.
func (g *genState) freshFileSlot(user string) string {
	name := fmt.Sprintf("%s.h%d", user, g.r.Below(4))
	if !g.isGen10NFS() {
		return name
	}
	isDir := false
	for _, s := range g.slots {
		if s.dir && s.slot == name {
			isDir = true
		}
	}
	if !isDir {
		return name
	}
	var avail []string
	for i := 0; i < 4; i++ {
		n := fmt.Sprintf("%s.h%d", user, i)
		dir := false
		for _, s := range g.slots {
			if s.dir && s.slot == n {
				dir = true
			}
		}
		if !dir {
			avail = append(avail, n)
		}
	}
	if len(avail) == 0 {
		return name
	}
	return Pick(g.r, avail)
}

// slotAny picks any open slot, including a directory handle (close, fstat).
func (g *genState) slotAny(user string) (string, string) {
	if len(g.slots) > 0 && g.r.Chance(0.85) {
		s := Pick(g.r, g.slots)
		return s.slot, s.user
	}
	return fmt.Sprintf("%s.h%d", user, g.r.Below(4)), user
}

// dirSlot picks a directory handle slot for getdents.
func (g *genState) dirSlot(user string) (string, string) {
	if ds := g.dirSlots(); len(ds) > 0 && g.r.Chance(0.9) {
		s := Pick(g.r, ds)
		return s.slot, s.user
	}
	return fmt.Sprintf("%s.h%d", user, g.r.Below(4)), user
}

// slotOfUser picks a second file slot of the same user, for copy and clone.
func (g *genState) slotOfUser(user string) string {
	var mine []string
	for _, s := range g.slots {
		if s.user == user && !s.dir {
			mine = append(mine, s.slot)
		}
	}
	if len(mine) > 0 && g.r.Chance(0.85) {
		return Pick(g.r, mine)
	}
	return g.freshFileSlot(user)
}

func (g *genState) removeSlot(name string) {
	kept := g.slots[:0]
	for _, s := range g.slots {
		if s.slot != name {
			kept = append(kept, s)
		}
	}
	g.slots = kept
}

func (g *genState) point(maxValue int64) string {
	var w []WeightedChoice[string]
	for _, p := range g.proto.PointsFor(g.gen) {
		if p.Value > maxValue {
			continue
		}
		weight := 1.0
		if p.Value > 4*mib {
			weight = 0.1
		}
		w = append(w, WeightedChoice[string]{p.Name, weight})
	}
	return PickW(g.r, w)
}

func validSize(expr string) bool {
	v, err := EvalSize(expr)
	return err == nil && v >= 0
}

func (g *genState) isGen10NFS() bool { return g.gen >= 10 && g.proto.Name == "nfs" }

// size draws one point (0.5) or a sum of two (0.5). The second term of a sum
// is 1 or -1 with probability 0.25 each, so every point is as likely to be
// met by its neighbours as alone. 0 stays alone: a sum with it is another
// point, or below zero.
func (g *genState) size(maxPoint int64) string {
	a := g.point(maxPoint)
	if a == "0" || !g.r.Chance(0.5) {
		return a
	}
	switch x := g.r.Float(); {
	case x < 0.25:
		if expr := a + MinusOne.Name; validSize(expr) {
			return expr
		}
		return a
	case x < 0.5:
		if expr := a + "+1"; validSize(expr) {
			return expr
		}
		return a
	}
	if b := g.point(maxPoint); b != "0" {
		if expr := a + "+" + b; validSize(expr) {
			return expr
		}
	}
	return a
}

func (g *genState) offset() string {
	if g.isGen10NFS() {
		return g.size(int64(^uint64(0) >> 1))
	}
	return g.size(1 << 62)
}
func (g *genState) length() string { return g.size(8 * mib) }

// rangeFor draws off and len, overlapping an earlier lock on the slot's file
// with probability 0.5 (DESIGN.md §5.4).
func (g *genState) rangeFor(slot string) (string, string) {
	path := g.slotOf[slot]
	var mine []lockRef
	for _, l := range g.locks {
		if l.path == path && path != "" {
			mine = append(mine, l)
		}
	}
	if len(mine) > 0 && g.r.Chance(0.5) {
		l := Pick(g.r, mine)
		switch g.r.Below(4) {
		case 0, 1:
			return l.off, l.len
		case 2:
			return l.off, g.length()
		default:
			if expr := l.off + "+1"; validSize(expr) {
				return expr, l.len
			}
			return l.off, l.len
		}
	}
	return g.offset(), g.length()
}

// readRange draws a pread's off and len. On a file an earlier pwrite or
// fallocate named, by any user through any slot, it starts with probability
// 0.6 where that range starts, one byte into it or at its last byte (four
// cases: 0.5/0.25/0.25; NFS gen 10 adds one byte before in a fifth case), and
// reads that range's length or a fresh one with probability 0.5 each.
// Otherwise it is rangeFor's draw.
func (g *genState) readRange(slot string) (string, string) {
	path := g.slotOf[slot]
	var mine []lockRef
	for _, w := range g.writes {
		if w.path == path && path != "" {
			mine = append(mine, w)
		}
	}
	if len(mine) == 0 || !g.r.Chance(0.6) {
		return g.rangeFor(slot)
	}
	w := Pick(g.r, mine)
	off := w.off
	choices := uint64(4)
	if g.isGen10NFS() {
		choices = 5
	}
	switch g.r.Below(choices) {
	case 0, 1:
	case 2:
		if expr := w.off + "+1"; validSize(expr) {
			off = expr
		}
	case 3:
		if g.isGen10NFS() && w.off != "0" {
			if expr := w.off + "-1"; validSize(expr) {
				off = expr // straddle the hole boundary
			}
			break
		}
		fallthrough
	default:
		if last := w.off + "+" + w.len + "-1"; validSize(last) {
			off = last
		}
	}
	if g.r.Chance(0.5) {
		return off, w.len
	}
	return off, g.length()
}

func parentOf(p string) string { return path.Dir(p) }

// otherUser draws a user other than u, by weight.
func (g *genState) otherUser(u string) string {
	var others []WeightedChoice[string]
	for _, x := range Users {
		if x.V != u {
			others = append(others, x)
		}
	}
	return PickW(g.r, others)
}

func (g *genState) wideFilled() bool {
	for _, o := range g.tree {
		if o.Path == WideDir && o.Fill > 0 {
			return true
		}
	}
	return false
}

func (g *genState) data() string { return Pick(g.r, DataPatterns) }

func (g *genState) time() string {
	return Pick(g.r, TimeSeconds) + "." + Pick(g.r, TimeNanos)
}

func (g *genState) step(user, op string) Step {
	r := g.r
	s := Step{User: user, Op: op, Args: map[string]string{}}
	a := s.Args
	handle := func() string {
		slot, u := g.slot(user)
		s.User = u
		a["slot"] = slot
		return slot
	}
	handleAny := func() string {
		slot, u := g.slotAny(user)
		s.User = u
		a["slot"] = slot
		return slot
	}
	switch op {
	case "open":
		path := g.pathOf(objFile)
		a["path"] = path
		a["flags"] = g.openFlags()
		if strings.Contains(a["flags"], "O_CREAT") {
			g.touch(path, parentOf(path))
		}
		a["mode"] = Pick(r, Modes)
		s.Out = fmt.Sprintf("%s.h%d", user, r.Below(4))
		if g.isGen10NFS() {
			g.removeSlot(s.Out)
		}
		g.slots = append(g.slots, slotRef{user: user, slot: s.Out, path: path})
		g.slotOf[s.Out] = path
	case "opendir":
		if g.wideFilled() && r.Chance(0.3) {
			a["path"] = WideDir
		} else {
			a["path"] = g.observed(objDir)
		}
		s.Out = fmt.Sprintf("%s.h%d", user, r.Below(4))
		if g.isGen10NFS() {
			g.removeSlot(s.Out)
		}
		g.slots = append(g.slots, slotRef{user: user, slot: s.Out, path: a["path"], dir: true})
		g.slotOf[s.Out] = a["path"]
	case "getdents":
		slot, u := g.dirSlot(s.User)
		s.User = u
		a["slot"] = slot
		a["len"] = Pick(r, []string{"512", "1024", "4096", "65536", "262144"})
	case "access":
		a["path"] = g.observed(objAny)
		a["mode"] = PickW(r, []WeightedChoice[string]{
			{"F_OK", 15}, {"R_OK", 20}, {"W_OK", 15}, {"X_OK", 15},
			{"R_OK|W_OK", 10}, {"R_OK|X_OK", 10}, {"R_OK|W_OK|X_OK", 15},
		})
	case "pathconf":
		a["path"] = g.observed(objDir)
	case "readdirplus":
		if g.wideFilled() && r.Chance(0.3) {
			a["path"] = WideDir
		} else {
			a["path"] = g.observed(objDir)
		}
	case "close":
		slot := handleAny()
		if g.isGen10NFS() {
			g.removeSlot(slot)
		}
	case "fstat":
		handleAny()
	case "fsync", "fdatasync":
		handle()
	case "pread":
		slot := handle()
		a["off"], a["len"] = g.readRange(slot)
	case "pwrite":
		slot := handle()
		a["off"], a["len"] = g.rangeFor(slot)
		a["data"] = g.data()
		g.writes = append(g.writes, lockRef{g.slotOf[slot], a["off"], a["len"]})
	case "write":
		handle()
		a["len"] = g.length()
		a["data"] = g.data()
	case "lseek":
		handle()
		a["off"] = g.offset()
		a["whence"] = PickW(r, []WeightedChoice[string]{{"SEEK_END", 40}, {"SEEK_DATA", 30}, {"SEEK_HOLE", 30}})
	case "ftruncate":
		slot := handle()
		_, a["len"] = g.rangeFor(slot)
	case "truncate":
		a["path"] = g.pathOf(objFile)
		a["len"] = g.offset()
	case "fallocate":
		slot := handle()
		a["mode"] = PickW(r, []WeightedChoice[string]{{"0", 20}, {"KEEP_SIZE", 15}, {"PUNCH_HOLE|KEEP_SIZE", 30},
			{"ZERO_RANGE", 15}, {"ZERO_RANGE|KEEP_SIZE", 10}, {"COLLAPSE_RANGE", 5}, {"INSERT_RANGE", 5}})
		a["off"], a["len"] = g.rangeFor(slot)
		g.writes = append(g.writes, lockRef{g.slotOf[slot], a["off"], a["len"]})
	case "setsparse":
		s.User = "admin"
		a["path"] = g.path()
		a["on"] = Pick(r, []string{"true", "false"})
	case "copy_file_range", "ficlone_range":
		slot := handle()
		a["off"], a["len"] = g.rangeFor(slot)
		a["slot2"] = g.slotOfUser(s.User)
		a["off2"] = g.offset()
	case "mkdir":
		a["path"] = g.pathOf(objDir)
		a["mode"] = Pick(r, Modes)
		g.touch(a["path"], parentOf(a["path"]))
	case "symlink":
		a["path"] = g.pathOf(objFile)
		a["target"] = PickW(r, LinkTargets)
		g.symlinks = append(g.symlinks, a["path"])
		g.touch(a["path"], parentOf(a["path"]))
	case "readlink":
		if len(g.symlinks) > 0 && r.Chance(0.6) {
			a["path"] = Pick(r, g.symlinks)
		} else {
			a["path"] = g.observed(objAny)
		}
	case "mknod":
		a["path"] = g.pathOf(objFile)
		a["mode"] = Pick(r, Modes)
		a["type"] = Pick(r, g.proto.NodeTypesFor(g.gen))
		if nodeAdminOnly(a["type"]) {
			s.User = "admin"
		}
		g.touch(a["path"], parentOf(a["path"]))
	case "rmdir":
		a["path"] = g.pathOf(objDir)
		g.touch(parentOf(a["path"]))
	case "unlink":
		// An open file, with probability 0.3: the client renames it aside
		// and deletes it on close, and the server sees both.
		if open := g.openPaths(false); len(open) > 0 && r.Chance(0.3) {
			a["path"] = Pick(r, open)
		} else {
			a["path"] = g.pathOf(objFile)
		}
		g.touch(a["path"], parentOf(a["path"]))
	case "readdir":
		// The wide directory, when the tree filled it, with probability 0.3:
		// its listing spans several QUERY_DIRECTORY responses.
		if g.wideFilled() && r.Chance(0.3) {
			a["path"] = WideDir
		} else {
			a["path"] = g.observed(objDir)
		}
	case "stat", "lstat", "getdosattr", "getbtime", "listxattr":
		a["path"] = g.observed(objAny)
	case "statfs":
		a["path"] = g.path()
	case "rename":
		a["path"], a["path2"] = g.renameArgs()
		a["flags"] = PickW(r, []WeightedChoice[string]{{"0", 75}, {"RENAME_NOREPLACE", 25}})
	case "link":
		a["path"], a["path2"] = g.linkArgs()
	case "utimensat":
		a["path"] = g.path()
		a["atime"] = g.timeOrSpecial()
		a["mtime"] = g.timeOrSpecial()
	case "setdosattr":
		a["path"] = g.path()
		a["attrs"] = g.dosAttrs()
	case "setbtime":
		a["path"] = g.path()
		a["t"] = g.time()
	case "getxattr", "removexattr":
		a["path"] = g.path()
		a["name"] = Pick(r, XattrNames)
	case "setxattr":
		a["path"] = g.path()
		a["name"] = Pick(r, XattrNames)
		a["value"] = g.data() + ":" + Pick(r, XattrLens)
		a["flags"] = Pick(r, []string{"0", "XATTR_CREATE", "XATTR_REPLACE"})
	case "chmod":
		a["path"] = g.path()
		a["mode"] = Pick(r, Modes)
	case "chown":
		a["path"] = g.path()
		a["owner"] = g.ownerOrKeep()
		a["group"] = g.ownerOrKeep()
	case "lock", "testlock":
		slot := handle()
		a["kind"] = PickW(r, []WeightedChoice[string]{{"shared", 45}, {"excl", 55}})
		a["off"], a["len"] = g.rangeFor(slot)
		if op == "lock" {
			g.locks = append(g.locks, lockRef{g.slotOf[slot], a["off"], a["len"]})
		}
	case "unlock":
		slot := handle()
		a["off"], a["len"] = g.rangeFor(slot)
	case "flock":
		handle()
		a["how"] = PickW(r, []WeightedChoice[string]{{"LOCK_SH|LOCK_NB", 40}, {"LOCK_EX|LOCK_NB", 40}, {"LOCK_UN", 20}})
	case "getacl":
		// With probability 0.5 a path an earlier step wrote a descriptor on,
		// read, with probability 0.7, by a user other than the writer: whether
		// the descriptor just written lets them read it is part of the test.
		if len(g.sdWrote) > 0 && r.Chance(0.5) {
			w := Pick(r, g.sdWrote)
			a["path"] = w.path
			if s.User == w.user && r.Chance(0.7) {
				s.User = g.otherUser(w.user)
			}
		} else {
			a["path"] = g.observed(objAny)
		}
		a["part"] = PickW(r, []WeightedChoice[string]{{"dacl", 30}, {"ntsd", 50}, {"ntsd_full", 20}})
	case "setacl":
		a["path"] = g.path()
		part := PickW(r, []WeightedChoice[string]{{"dacl", 30}, {"ntsd", 50}, {"ntsd_full", 20}})
		a["part"] = part
		a["sd"] = g.descriptor(part)
		g.sdWrote = append(g.sdWrote, slotRef{user: s.User, path: a["path"]})
	case "setowner":
		a["path"] = g.path()
		a["owner"] = PickW(r, Owners)
		a["group"] = PickW(r, Owners)
		g.sdWrote = append(g.sdWrote, slotRef{user: s.User, path: a["path"]})
	case "aceadd", "acedel", "aceedit":
		// Edits favour a path whose descriptor an earlier step wrote, with
		// probability 0.5, so an entry is added to or taken from a list the
		// plan built, as well as from what the tree inherited.
		if len(g.sdWrote) > 0 && r.Chance(0.5) {
			a["path"] = Pick(r, g.sdWrote).path
		} else {
			a["path"] = g.path()
		}
		part := PickW(r, []WeightedChoice[string]{{"dacl", 50}, {"ntsd", 30}, {"ntsd_full", 20}})
		a["part"] = part
		if op == "aceadd" {
			a["index"] = PickW(r, []WeightedChoice[string]{{"0", 30}, {"1", 20}, {"last", 20}, {"end", 30}})
			a["ace"] = g.ace(part == "ntsd_full" && r.Chance(0.3))
		} else {
			a["index"] = PickW(r, []WeightedChoice[string]{{"0", 40}, {"1", 25}, {"last", 35}})
		}
		if op == "aceedit" {
			a["mask"] = fmt.Sprintf("0x%x", g.aceMask())
			a["aceflags"] = aceFlagText(g.aceFlags(false))
			if a["aceflags"] == "" {
				a["aceflags"] = "-"
			}
		}
		g.sdWrote = append(g.sdWrote, slotRef{user: s.User, path: a["path"]})
	default:
		panic("fuzz: no generator for " + op)
	}
	return s
}

func (g *genState) openFlags() string {
	r := g.r
	parts := []string{PickW(r, []WeightedChoice[string]{{"O_RDONLY", 40}, {"O_WRONLY", 25}, {"O_RDWR", 35}})}
	creat := r.Chance(0.5)
	if creat {
		parts = append(parts, "O_CREAT")
	}
	if (creat && r.Chance(0.3)) || (!creat && r.Chance(0.05)) {
		parts = append(parts, "O_EXCL")
	}
	for _, f := range []struct {
		n string
		p float64
	}{{"O_TRUNC", 0.2}, {"O_APPEND", 0.15}, {"O_DIRECTORY", 0.1}, {"O_NOFOLLOW", 0.05}, {"O_SYNC", 0.05}, {"O_DSYNC", 0.05}} {
		if r.Chance(f.p) {
			parts = append(parts, f.n)
		}
	}
	return strings.Join(parts, "|")
}

func (g *genState) timeOrSpecial() string {
	switch g.r.Below(10) {
	case 0:
		return "OMIT"
	case 1:
		return "NOW"
	}
	return g.time()
}

func (g *genState) ownerOrKeep() string {
	if g.r.Chance(0.3) {
		return "-1"
	}
	return PickW(g.r, Owners)
}

func (g *genState) dosAttrs() string {
	if g.r.Chance(0.1) {
		return "0"
	}
	var parts []string
	for _, f := range dosAttrNames {
		p := 0.05
		if settableDOS[f.name] {
			p = 0.25
		}
		if g.r.Chance(p) {
			parts = append(parts, f.name)
		}
	}
	if g.r.Chance(0.05) {
		parts = append(parts, "0x400000")
	}
	if len(parts) == 0 {
		return "0"
	}
	return strings.Join(parts, "|")
}

// descriptor draws a security descriptor for a set of the given part
// (DESIGN.md §8), as SDDL with symbolic trustees.
func (g *genState) descriptor(part string) string {
	r := g.r
	var b strings.Builder
	if part != "dacl" && r.Chance(0.5) {
		b.WriteString("O:" + PickW(r, Owners))
		b.WriteString("G:" + PickW(r, Owners))
	}
	b.WriteString("D:")
	if r.Chance(0.3) {
		b.WriteString("P")
	}
	if r.Chance(0.1) {
		b.WriteString("AR")
	}
	if r.Chance(0.3) {
		b.WriteString("AI")
	}
	switch {
	case r.Chance(0.03):
		b.WriteString("NO_ACCESS_CONTROL")
	case r.Chance(0.03):
		// empty DACL
	default:
		n := g.aceCount()
		for i := 0; i < n; i++ {
			b.WriteString(g.ace(false))
		}
	}
	if part == "ntsd_full" && !r.Chance(0.3) {
		b.WriteString("S:")
		if r.Chance(0.3) {
			b.WriteString("P")
		}
		if r.Chance(0.3) {
			b.WriteString("AI")
		}
		n := int(Pick(r, []int{0, 1, 2, 3, 4, 8, 16}))
		for i := 0; i < n; i++ {
			b.WriteString(g.ace(true))
		}
	}
	return b.String()
}

func (g *genState) aceCount() int {
	r := g.r
	switch r.Below(10) {
	case 0:
		return Pick(r, []int{128, 256, 512, 1000})
	case 1:
		return Pick(r, []int{8, 12, 16, 32, 64, 100})
	}
	return Pick(r, []int{1, 2, 3, 4, 5, 6})
}

var rightBits = []uint32{
	0x1, 0x2, 0x4, 0x8, 0x10, 0x20, 0x40, 0x80, 0x100,
	0x10000, 0x20000, 0x40000, 0x80000, 0x100000,
}

func (g *genState) ace(sacl bool) string {
	r := g.r
	if sacl && r.Chance(0.15) {
		label := Pick(r, []string{"LW", "ME", "HI", "SI"})
		var mask uint32
		for _, bit := range []uint32{1, 2, 4} {
			if r.Chance(0.5) {
				mask |= bit
			}
		}
		return fmt.Sprintf("(ML;;0x%x;;;%s)", mask, label)
	}
	typ := "A"
	if sacl {
		typ = "AU"
	} else if r.Chance(0.4) {
		typ = "D"
	}
	mask := g.aceMask()
	flags := g.aceFlags(sacl)
	return fmt.Sprintf("(%s;%s;0x%x;;;%s)", typ, aceFlagText(flags), mask, PickW(r, Trustees))
}

// aceMask draws an ACE's access mask (DESIGN.md §8.1).
func (g *genState) aceMask() uint32 {
	r := g.r
	var mask uint32
	for _, bit := range rightBits {
		if r.Chance(0.35) {
			mask |= bit
		}
	}
	if mask == 0 {
		mask = Pick(r, rightBits)
	}
	if r.Chance(0.1) {
		mask |= Pick(r, []uint32{0x10000000, 0x80000000, 0x40000000, 0x20000000})
	}
	if r.Chance(0.03) {
		mask |= 0x200
	}
	return mask
}

// aceFlags draws an ACE's flags (DESIGN.md §8.1); an audit entry's also say
// which outcomes it audits.
func (g *genState) aceFlags(sacl bool) byte {
	r := g.r
	var flags byte
	for _, f := range []struct {
		bit byte
		p   float64
	}{{sd.ObjectInherit, 0.3}, {sd.ContainerInherit, 0.3}, {sd.NoPropagateInherit, 0.15}, {sd.InheritOnly, 0.15}, {sd.Inherited, 0.1}} {
		if r.Chance(f.p) {
			flags |= f.bit
		}
	}
	if sacl {
		if r.Chance(0.6) {
			flags |= sd.SuccessfulAccess
		}
		if r.Chance(0.6) {
			flags |= sd.FailedAccess
		}
	}
	return flags
}

func aceFlagText(f byte) string {
	names := []struct {
		bit byte
		n   string
	}{{sd.ObjectInherit, "OI"}, {sd.ContainerInherit, "CI"}, {sd.NoPropagateInherit, "NP"},
		{sd.InheritOnly, "IO"}, {sd.Inherited, "ID"}, {sd.SuccessfulAccess, "SA"}, {sd.FailedAccess, "FA"}}
	var b strings.Builder
	for _, n := range names {
		if f&n.bit != 0 {
			b.WriteString(n.n)
		}
	}
	return b.String()
}
