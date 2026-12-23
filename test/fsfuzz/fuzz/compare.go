//go:build linux

package fuzz

import (
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"maps"
	"math"
	pathpkg "path"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"golang.org/x/sys/unix"

	"github.com/cubbit/dittofs/test/fsfuzz/sd"
)

// Divergence is the first difference of a round.
type Divergence struct {
	Step  string // "03" or "S"
	Sig   string // "open:errno:EACCES/OK"
	Field string
	Ref   string
	Dut   string
}

// comparer compares one round's results, keeping the per-side state the
// relative comparisons need (DESIGN.md §9.4).
type comparer struct {
	profile    string
	proto      string
	vers       string // NFS effective vers (default "3"); empty for other protocols
	ownerBits  bool   // compare uid, gid and permissions
	cached     bool   // the drawn mount options let the client cache attributes
	fold       bool   // names compare without case (SMB; NFS exports ext4, case-sensitive)
	noFollow   bool   // the mount carries nosymfollow (NFS): no path resolution follows a link
	nfs        bool   // NFS leaves a directory's size to the server's allocation
	res        *sd.Resolver
	prev       [2]map[string]int64  // side -> "path|field" -> last value, in 100 ns units
	ino        [2]map[string]uint64 // side -> path -> inode
	slotPath   map[string]string
	dirty      map[string]bool            // path written since its last attribute look
	written    map[string]bool            // path whose data a step wrote this round
	links      map[string]map[string]bool // path -> other names of the same object
	symlink    map[string]string          // link path -> the path its target names
	symlinkRaw map[string]string          // link path -> the target as written
	dirs       map[string]*dirAccum       // getdents accumulation per directory slot
}

type dirAccum struct {
	dir     string
	count   [2]map[string]int
	types   [2]map[string]string
	eof     [2]bool
	done    bool
	mutated map[string]bool // expanded paths changed while this slot was open
}

func newComparer(proto, profile string, res *sd.Resolver, opts ...map[string]string) *comparer {
	c := &comparer{
		profile:    profile,
		proto:      proto,
		ownerBits:  proto == "nfs" || profile == "posix",
		fold:       proto != "nfs",
		noFollow:   proto == "nfs",
		nfs:        proto == "nfs",
		res:        res,
		prev:       [2]map[string]int64{{}, {}},
		ino:        [2]map[string]uint64{{}, {}},
		slotPath:   map[string]string{},
		dirty:      map[string]bool{},
		written:    map[string]bool{},
		links:      map[string]map[string]bool{},
		symlink:    map[string]string{},
		symlinkRaw: map[string]string{},
		dirs:       map[string]*dirAccum{},
	}
	if pr, err := ProtocolFor(proto); err == nil {
		var drawn map[string]string
		if len(opts) > 0 {
			drawn = opts[0]
			c.cached = pr.CachesAttributes(drawn)
		}
		if proto == "nfs" {
			c.vers = pr.Effective(drawn)["vers"]
		}
	}
	return c
}

// isAttributeLook reports whether op reads attributes through the cache.
func isAttributeLook(op string) bool {
	switch op {
	case "stat", "lstat", "fstat", "readdirplus":
		return true
	}
	return false
}

// takeDirty reports whether path was written since its last look and clears
// the marks, matching a case alias too (the share compares names without
// case, so F0 and f0 are the same file).
func (c *comparer) takeDirty(path string) bool {
	dirty := c.dirty[path]
	if c.fold {
		for k := range c.dirty {
			if strings.EqualFold(k, path) {
				dirty = true
			}
		}
	}
	// Clear only the name looked at: another alias's mark is still a write
	// that this name has not observed.
	delete(c.dirty, path)
	return dirty
}

// samePath reports whether p and q name the same entry, not the same
// subtree: a directory is not a symlink because a link sits below it.
func (c *comparer) samePath(p, q string) bool {
	if p == q {
		return true
	}
	return c.fold && strings.EqualFold(p, q)
}

// linkTarget returns the path p's link names, matching a case alias and a
// hard link of the link too. A hard link in another directory resolves the
// same relative target below its own directory.
func (c *comparer) linkTarget(p string) (string, bool) {
	if t, ok := c.symlink[p]; ok {
		return t, true
	}
	for l, t := range c.symlink {
		if c.samePath(l, p) {
			return t, true
		}
	}
	for q := range c.links[c.linkKey(p)] {
		l, t, ok := c.symlinkAt(q)
		if !ok {
			continue
		}
		if raw, ok := c.symlinkRaw[l]; ok && pathpkg.Dir(p) != pathpkg.Dir(l) {
			return joinRel(pathpkg.Dir(p), raw), true
		}
		return t, true
	}
	return "", false
}

// symlinkAt returns the link entry at q, exactly or by case alias.
func (c *comparer) symlinkAt(q string) (string, string, bool) {
	if t, ok := c.symlink[q]; ok {
		return q, t, true
	}
	for l, t := range c.symlink {
		if c.samePath(l, q) {
			return l, t, true
		}
	}
	return "", "", false
}

// wasWritten reports whether the object path names had its data written this
// round. Only such a path can show a flush-timing difference; a path that was
// never written and reports a moved mtime is a server fact.
func (c *comparer) wasWritten(path string) bool {
	if c.written[path] {
		return true
	}
	if c.fold {
		for k := range c.written {
			if strings.EqualFold(k, path) {
				return true
			}
		}
	}
	for q := range c.links[c.linkKey(path)] {
		if c.written[q] {
			return true
		}
	}
	if !c.noFollow {
		if t, ok := c.linkTarget(path); ok && c.written[t] {
			return true
		}
		for l, t := range c.symlink {
			if c.samePath(t, path) && c.written[l] {
				return true
			}
		}
	}
	return false
}

// markAliases marks every known name of the same object: a case alias of p,
// and any path already related to p's inode on either side. A hard link whose
// other name has not been looked at yet cannot be known, and stays strict.
func (c *comparer) markAliases(p string) {
	for i := range c.ino {
		ino, known := c.ino[i][p]
		for q, qino := range c.ino[i] {
			if (c.fold && strings.EqualFold(q, p)) || (known && qino == ino) {
				c.dirty[q], c.written[q] = true, true
			}
		}
	}
}

// addLink records that a and b are two names of one object, merging the
// groups either already belonged to. The relation lasts until a name is
// unlinked or renamed, so a write through one name keeps a look at the other
// strict even if the two were never looked at together.
func (c *comparer) linkKey(p string) string {
	if c.fold {
		return strings.ToLower(p)
	}
	return p
}

func (c *comparer) addLink(a, b string) {
	a, b = c.linkKey(a), c.linkKey(b)
	if a == "" || b == "" || a == b {
		return
	}
	group := map[string]bool{a: true, b: true}
	for q := range c.links[a] {
		group[q] = true
	}
	for q := range c.links[b] {
		group[q] = true
	}
	for x := range group {
		for y := range group {
			if x == y {
				continue
			}
			if c.links[x] == nil {
				c.links[x] = map[string]bool{}
			}
			c.links[x][y] = true
		}
	}
	// A name linked after its object was written is written too.
	if c.written[a] || c.written[b] {
		for x := range group {
			c.written[x] = true
			c.dirty[x] = true
		}
	}
}

// markWrites records every path whose mtime this step makes the next look
// observe: the data destination of a write or copy, the file an O_TRUNC or
// O_CREAT open changes, and the directory a namespace step changes. Missing
// one would let a server that does not advance that mtime pass as a caching
// note.
func (c *comparer) markWrites(s Step, okv ...bool) {
	ok := true
	if len(okv) > 0 {
		ok = okv[0]
	}
	// mark records a data write: the only kind whose flush timing can make a
	// later mtime look lie.
	mark := func(p string) {
		if p != "" && p != "." {
			c.dirty[p], c.written[p] = true, true
			c.markAliases(p)
			// A hard link's other names are the same object, even when its
			// inode has not been looked at yet.
			for q := range c.links[c.linkKey(p)] {
				c.dirty[q], c.written[q] = true, true
				c.markAliases(q)
			}
			// A write through a symlink is a write to its target, and a
			// direct write to a target is seen through its link. Under
			// nosymfollow (NFS) no path resolution follows a link.
			if !c.noFollow {
				if t, ok := c.linkTarget(p); ok {
					c.dirty[t], c.written[t] = true, true
					c.markAliases(t)
					for q := range c.links[c.linkKey(t)] {
						c.dirty[q], c.written[q] = true, true
						c.markAliases(q)
					}
				}
				for l, t := range c.symlink {
					if c.samePath(t, p) {
						c.dirty[l], c.written[l] = true, true
					}
				}
			}
		}
	}
	// strict keeps the next look strict without making the path one a flush
	// can excuse: a namespace or metadata step changes the server's mtime,
	// but there is no buffered data whose flush could explain a difference.
	strict := func(p string) {
		if p != "" && p != "." {
			c.dirty[p] = true
			for q := range c.links[c.linkKey(p)] {
				c.dirty[q] = true
			}
		}
	}
	data := func(p string) {
		if ok {
			mark(p)
		} else {
			// A failed write leaves no data whose flush could explain a
			// later mtime, but the next look must still be strict.
			strict(p)
		}
	}
	mutate := func(p string) {
		if ok {
			c.markMutated(p)
		}
	}
	switch s.Op {
	case "pwrite", "write", "truncate", "ftruncate", "fallocate", "setsparse":
		data(c.pathOf(s))
	case "utimensat":
		strict(c.pathOf(s))
	case "copy_file_range", "ficlone_range":
		// Slot is the source, Slot2 the destination (DESIGN.md §7.4).
		data(c.slotPath[s.Args["slot2"]])
	case "mkdir", "rmdir", "unlink":
		mutate(c.pathOf(s))
		strict(parentOf(c.pathOf(s)))
	case "symlink", "mknod":
		mutate(s.Args["path"])
		strict(s.Args["path"])
		strict(parentOf(s.Args["path"]))
	case "link":
		// path is the source, path2 the new name in the directory that
		// changes (DESIGN.md §7.4). Both names are the same object, so both
		// stay strict, though nothing was written.
		mutate(s.Args["path2"])
		strict(parentOf(s.Args["path2"]))
		strict(s.Args["path"])
		strict(s.Args["path2"])
	case "rename":
		mutate(s.Args["path"])
		mutate(s.Args["path2"])
		strict(parentOf(s.Args["path"]))
		strict(parentOf(s.Args["path2"]))
		strict(s.Args["path2"])
	case "open":
		flags := s.Args["flags"]
		if strings.Contains(flags, "O_TRUNC") {
			data(s.Args["path"])
		}
		if strings.Contains(flags, "O_CREAT") {
			// decision: O_CREAT is treated as a possible namespace change
			// without a pre-open probe, so each step stays one syscall; a
			// missing entry opened with O_CREAT is a note. Overturn if a
			// pre-stat is worth the extra lookup.
			mutate(s.Args["path"])
			strict(s.Args["path"])
			strict(parentOf(s.Args["path"]))
		}
	case "chmod", "chown", "setowner", "setacl", "aceadd", "acedel", "aceedit",
		"setdosattr", "setxattr", "removexattr", "setbtime":
		strict(c.pathOf(s))
	}
}

// cachingNote downgrades the one mtime relation a caching client makes
// time-dependent: a look at a file with no write since its last look may see
// "unchanged" or "advanced" depending on when the client flushed, and that is
// the client's cache, not a server difference. Size, type and errno are still
// compared exactly, and a go-back is never excused. dirty reports a write
// since the last look: then the advance is the server's fact and stays strict.
func (c *comparer) cachingNote(s Step, dv *Divergence, dirty, written bool) (string, bool) {
	// Only a path this round wrote can show a flush-timing difference. A
	// path never written that reports a moved mtime is a server fact, and a
	// write since the last look must be seen on both sides.
	if !c.cached || dirty || !written || dv == nil || dv.Field != "mtime" || !isAttributeLook(s.Op) {
		return "", false
	}
	rel := strings.TrimPrefix(dv.Sig, s.Op+":mtime:")
	if rel != "advanced/unchanged" && rel != "unchanged/advanced" {
		return "", false
	}
	return fmt.Sprintf("mtime relation %s under attribute caching: %s", rel, dv.Sig), true
}

func (c *comparer) pathOf(s Step) string {
	if p, ok := s.Args["path"]; ok {
		return p
	}
	if slot, ok := s.Args["slot"]; ok {
		return c.slotPath[slot]
	}
	return ""
}

func div(s Step, field, ref, dut string) *Divergence {
	return &Divergence{Sig: s.Op + ":" + field, Field: field, Ref: ref, Dut: dut}
}

// classed is div with the signature narrowed by class, so that a known entry
// for it names one situation rather than every difference in the field
// (DESIGN.md §12.2).
func classed(s Step, field, class, ref, dut string) *Divergence {
	d := div(s, field, ref, dut)
	d.Sig += ":" + class
	return d
}

// under maps p to its place under to when p is from or below it.
func under(p, from, to string) (string, bool) {
	if p == from {
		return to, true
	}
	if strings.HasPrefix(p, from+"/") {
		return to + p[len(from):], true
	}
	return "", false
}

// aliasOf reports whether p is of, or below it, compared without case,
// component by component.
func aliasOf(p, of string) bool {
	pc, oc := strings.Split(p, "/"), strings.Split(of, "/")
	if len(pc) < len(oc) {
		return false
	}
	for i := range oc {
		if !strings.EqualFold(pc[i], oc[i]) {
			return false
		}
	}
	return true
}

// sameObject reports whether p is of, or below it, under this protocol's
// name rule: case-insensitively on SMB, exactly on NFS's ext4 export.
func (c *comparer) sameObject(p, of string) bool {
	if c.fold {
		return aliasOf(p, of)
	}
	return p == of || strings.HasPrefix(p, of+"/")
}

// forget drops what the comparer knows about paths whose object went away,
// every path below them, and every name that differs from them only in case.
//
// decision: names are matched without case whatever the share's case rule.
// Both shares are mounted without POSIX extensions, so both servers compare
// names without case, and a file's case alias (F0 of f0) names the object
// that went away; a stale entry for it would relate a number one server
// reuses to a name gone. On a case-sensitive server the match only forgets
// more than needed, which loses a comparison and never makes one up.
func (c *comparer) forget(paths ...string) {
	for _, p := range paths {
		for i := range c.ino {
			for k := range c.ino[i] {
				if aliasOf(k, p) {
					delete(c.ino[i], k)
				}
			}
			for k := range c.prev[i] {
				kp, _, _ := strings.Cut(k, "|")
				if aliasOf(kp, p) {
					delete(c.prev[i], k)
				}
			}
		}
		for k := range c.dirty {
			if c.sameObject(k, p) {
				delete(c.dirty, k)
			}
		}
		for k := range c.written {
			if c.sameObject(k, p) {
				delete(c.written, k)
			}
		}
		for a := range c.links {
			if c.sameObject(a, p) {
				delete(c.links, a)
				continue
			}
			for b := range c.links[a] {
				if c.sameObject(b, p) {
					delete(c.links[a], b)
				}
			}
		}
		// A stat of a link follows it to the target's inode, so a name that
		// went away must not leave the other end related to a reused number.
		for l, t := range c.symlink {
			if c.sameObject(l, p) {
				delete(c.symlink, l)
				delete(c.symlinkRaw, l)
				continue
			}
			if !c.sameObject(t, p) {
				continue
			}
			// The link still names the path, but its borrowed number was
			// the target's, and the target is gone: a reused number must
			// not be related to the link.
			for i := range c.ino {
				for k := range c.ino[i] {
					if c.sameObject(k, l) {
						delete(c.ino[i], k)
					}
				}
				for k := range c.prev[i] {
					if kp, _, _ := strings.Cut(k, "|"); c.sameObject(kp, l) {
						delete(c.prev[i], k)
					}
				}
			}
		}
	}
}

// move carries what the comparer knows about from, and every path below it,
// to to, after a rename: the objects are the same, so a later look at them
// under their new names compares against what was seen under the old ones —
// a time a rename must not move shows as unchanged. What was known under the
// case aliases of from, and under to and its aliases, is forgotten.
func (c *comparer) move(from, to string) {
	if from == to {
		return
	}
	var moved [2]map[string]uint64
	var prev [2]map[string]int64
	for i := range c.ino {
		moved[i], prev[i] = map[string]uint64{}, map[string]int64{}
		for k, v := range c.ino[i] {
			if np, ok := under(k, from, to); ok {
				delete(c.ino[i], k)
				moved[i][np] = v
			}
		}
		for k, v := range c.prev[i] {
			kp, field, _ := strings.Cut(k, "|")
			if np, ok := under(kp, from, to); ok {
				delete(c.prev[i], k)
				prev[i][np+"|"+field] = v
			}
		}
	}
	// Keep the write marks and link groups across forget: it drops the
	// source's case aliases (so a rename does not leave a stale inode
	// relation), but a write before the rename is still a write after it.
	dirty, written, links := maps.Clone(c.dirty), maps.Clone(c.written), cloneLinks(c.links)
	symlinks := maps.Clone(c.symlink)
	raws := maps.Clone(c.symlinkRaw)
	// Only the source's state survives. The replaced target's marks and
	// groups must not be carried onto the new name, and a case alias of the
	// source that is not the source itself is dropped like forget does.
	drop := func(p string) bool {
		if c.sameObject(p, to) {
			return true
		}
		if lf := strings.ToLower(from); c.fold && strings.EqualFold(p, from) && p != from &&
			p != lf && !strings.HasPrefix(p, lf+"/") {
			// A case alias of the source that is not a folded form of the
			// source's own subtree; the folded key itself is the source.
			return true
		}
		return false
	}
	for k := range dirty {
		if drop(k) {
			delete(dirty, k)
		}
	}
	for k := range written {
		if drop(k) {
			delete(written, k)
		}
	}
	for a, set := range links {
		if drop(a) {
			delete(links, a)
			continue
		}
		for b := range set {
			if drop(b) {
				delete(set, b)
			}
		}
	}
	c.forget(from, to)
	for i := range c.ino {
		for k, v := range moved[i] {
			c.ino[i][k] = v
		}
		for k, v := range prev[i] {
			c.prev[i][k] = v
		}
	}
	for slot, p := range c.slotPath {
		if np, ok := under(p, from, to); ok {
			c.slotPath[slot] = np
		}
	}
	fromE, toE := ExpandPath(from), ExpandPath(to)
	for _, acc := range c.dirs {
		if np, ok := under(acc.dir, fromE, toE); ok {
			acc.dir = np
		}
		nm := make(map[string]bool, len(acc.mutated))
		for p := range acc.mutated {
			if p == fromE {
				nm[p] = true // the source name itself went away
				continue
			}
			if np, ok := under(p, fromE, toE); ok {
				nm[np] = true
			} else {
				nm[p] = true
			}
		}
		acc.mutated = nm
	}
	nd, nw := map[string]bool{}, map[string]bool{}
	for p := range dirty {
		np := p
		if x, ok := under(p, from, to); ok {
			np = x
		}
		nd[np] = true
	}
	for p := range written {
		np := p
		if x, ok := under(p, from, to); ok {
			np = x
		}
		nw[np] = true
	}
	c.dirty, c.written = nd, nw
	nl := map[string]map[string]bool{}
	// Link keys are folded on SMB, so the rename's names fold too.
	lf, lt := from, to
	if c.fold {
		lf, lt = strings.ToLower(from), strings.ToLower(to)
	}
	for a, set := range links {
		na := a
		if np, ok := under(a, lf, lt); ok {
			na = np
		}
		for b := range set {
			nb := b
			if np, ok := under(b, lf, lt); ok {
				nb = np
			}
			if nl[na] == nil {
				nl[na] = map[string]bool{}
			}
			nl[na][nb] = true
		}
	}
	c.links = nl
	// A link names a path, not an object: renaming the target does not
	// re-point it. Only the link's own name moves, and a name the rename
	// replaced stops being a link.
	ns, nr := map[string]string{}, map[string]string{}
	for l, t := range symlinks {
		np, moved := under(l, from, to)
		if !moved {
			np = l
			if l != from && drop(l) {
				continue
			}
		}
		// A link names a relative path: moving the link or its directory
		// re-resolves it, moving only the target does not.
		if raw, ok := raws[l]; ok {
			t = joinRel(pathpkg.Dir(np), raw)
			nr[np] = raw
		}
		ns[np] = t
	}
	c.symlink, c.symlinkRaw = ns, nr
}

// cloneLinks copies a link-group map for a move to rebuild.
func cloneLinks(m map[string]map[string]bool) map[string]map[string]bool {
	out := make(map[string]map[string]bool, len(m))
	for k, set := range m {
		s := make(map[string]bool, len(set))
		for q := range set {
			s[q] = true
		}
		out[k] = s
	}
	return out
}

// seed records a time the plan set, on both sides: the next look compares
// against it, so a server that ignored or altered the set diverges from one
// that kept it.
func (c *comparer) seed(path, field string, v int64) {
	c.prev[0][path+"|"+field], c.prev[1][path+"|"+field] = v, v
}

func (c *comparer) markMutated(p string) {
	if p == "" || p == "." {
		return
	}
	exp := ExpandPath(p)
	for _, acc := range c.dirs {
		if acc.dir == "." {
			acc.mutated[exp] = true
		} else if strings.HasPrefix(exp, acc.dir+"/") {
			acc.mutated[exp] = true
		}
	}
}

func (c *comparer) compare(s Step, ref, dut Reply) (*Divergence, []string) {
	if n := seekDataNote(s, ref, dut); n != "" {
		return nil, []string{n}
	}
	// Mark before the errno check: a write that succeeded on only one side,
	// or failed after transferring bytes, still changed something, and the
	// caching rule must not excuse its mtime on a later look. A write that
	// both sides refused is strict only, not a data write.
	c.markWrites(s, ref.Errno == 0 || dut.Errno == 0)
	// A crashed worker is always a finding, on one side or both (DESIGN.md
	// §9.5): an application must not crash whatever the server answers. A
	// timeout on both sides is agreement, like any equal errno, and falls
	// through to it below.
	if ref.Errno != dut.Errno || ref.Errno == errCrashed {
		d := div(s, "errno", errName(ref.Errno), errName(dut.Errno))
		d.Sig = fmt.Sprintf("%s:errno:%s/%s", s.Op, d.Ref, d.Dut)
		// A hang on one side is signed by the side alone (DESIGN.md §9.5):
		// what the other side answered does not make it another hang, and a
		// minimiser that kept the other side's errno in the signature would
		// reject a shrink that changed only that.
		switch errTimeout {
		case ref.Errno:
			d.Sig = s.Op + ":timeout:" + SideRef
		case dut.Errno:
			d.Sig = s.Op + ":timeout:" + SideDut
		}
		switch {
		case c.allocateUnsupported(s, ref, dut):
			d.Sig = s.Op + ":errno:allocate"
		case c.cloneUnsupported(s, ref, dut):
			d.Sig = s.Op + ":errno:noreflink"
		case c.setxattrTooBig(s, ref, dut):
			d.Sig = s.Op + ":errno:enospc"
		}
		return d, nil
	}
	if ref.Errno != 0 {
		// An ACE edit that read the descriptor and failed to write it still
		// compares what it read.
		if isACEEdit(s.Op) && ref.Out != nil && dut.Out != nil {
			return c.compareSD(s, ref.Out.Bytes, dut.Out.Bytes), nil
		}
		return nil, nil
	}
	path := c.pathOf(s)
	switch s.Op {
	case "open":
		c.slotPath[s.Out] = s.Args["path"]
		delete(c.dirs, s.Out)
	case "close":
		delete(c.dirs, s.Args["slot"])
	case "opendir":
		c.slotPath[s.Out] = s.Args["path"]
		c.dirs[s.Out] = &dirAccum{
			dir:     ExpandPath(s.Args["path"]),
			count:   [2]map[string]int{{}, {}},
			types:   [2]map[string]string{{}, {}},
			mutated: map[string]bool{},
		}
	case "lseek":
		delete(c.dirs, s.Args["slot"])
	case "unlink", "rmdir":
		c.forget(path)
	case "link":
		c.addLink(s.Args["path"], s.Args["path2"])
	case "symlink":
		c.symlink[s.Args["path"]] = joinRel(pathpkg.Dir(s.Args["path"]), s.Args["target"])
		c.symlinkRaw[s.Args["path"]] = s.Args["target"]
	case "rename":
		c.move(path, s.Args["path2"])
	case "utimensat":
		if t, err := parseTime(s.Args["mtime"]); err == nil && !t.Omit && !t.Now {
			c.seed(path, "mtime", (t.Sec*1e9+t.Nsec)/100)
		}
	case "setbtime":
		if t, err := parseTime(s.Args["t"]); err == nil {
			c.seed(path, "btime", (t.Sec*1e9+t.Nsec)/100)
			c.seed(path, "ftbtime", int64(fileTime(t)))
		}
	}
	ro, do := ref.Out, dut.Out
	if ro == nil {
		ro = &Output{}
	}
	if do == nil {
		do = &Output{}
	}
	var notes []string
	switch s.Op {
	case "pread":
		if ro.N != do.N {
			return div(s, "count", fmt.Sprint(ro.N), fmt.Sprint(do.N)), nil
		}
		if ro.Hash != do.Hash {
			at := "?"
			for i := range ro.Blocks {
				if i >= len(do.Blocks) || ro.Blocks[i] != do.Blocks[i] {
					at = fmt.Sprintf("block of 64KiB #%d (offset %d)", i, int64(i)*hashBlock)
					break
				}
			}
			return div(s, "data", "sha "+ro.Hash, "sha "+do.Hash+", first difference in "+at), nil
		}
	case "pwrite", "write", "copy_file_range":
		if ro.N != do.N {
			return div(s, "count", fmt.Sprint(ro.N), fmt.Sprint(do.N)), nil
		}
	case "lseek":
		if ro.N != do.N {
			if w := s.Args["whence"]; w == "SEEK_DATA" || w == "SEEK_HOLE" {
				// ponytail: an allocation-dependent answer that differs is
				// recorded as a note without the admissibility check of
				// DESIGN.md §9.4 (a reported hole must read as zeros). Add it
				// when notes start hiding real differences.
				notes = append(notes, fmt.Sprintf("%s: ref %d, dut %d (allocation-dependent)", w, ro.N, do.N))
			} else {
				return div(s, "offset", fmt.Sprint(ro.N), fmt.Sprint(do.N)), nil
			}
		}
	case "readdir":
		if rd, dd := sillyNames(ro.Dir), sillyNames(do.Dir); !equalDirEnts(rd, dd) {
			return div(s, "listing", fmtDir(rd), fmtDir(dd)), nil
		}
	case "readdirplus":
		if d, n := c.compareReaddirplus(s, path, ro, do); d != nil {
			return d, nil
		} else {
			notes = append(notes, n...)
		}
	case "getdents":
		if d, n := c.compareGetdents(s, ro, do); d != nil {
			return d, nil
		} else {
			notes = append(notes, n...)
		}
	case "pathconf":
		if ro.Namelen != do.Namelen {
			return div(s, "namelen", fmt.Sprint(ro.Namelen), fmt.Sprint(do.Namelen)), nil
		}
	case "readlink":
		if !slices.Equal(ro.Bytes, do.Bytes) {
			return div(s, "target", fmt.Sprintf("%q", ro.Bytes), fmt.Sprintf("%q", do.Bytes)), nil
		}
	case "stat", "lstat", "fstat":
		if ro.Stat == nil || do.Stat == nil {
			return div(s, "stat", fmt.Sprint(ro.Stat), fmt.Sprint(do.Stat)), nil
		}
		if d, n := c.compareStat(s, path, ro.Stat, do.Stat); d != nil {
			return d, nil
		} else {
			notes = append(notes, n...)
		}
	case "getdosattr":
		ra, da := le32(ro.Bytes), le32(do.Bytes)
		if ra != da {
			return classed(s, "attrs", formatFlags(uint64(ra^da), dosAttrNames),
				formatFlags(uint64(ra), dosAttrNames), formatFlags(uint64(da), dosAttrNames)), nil
		}
	case "getbtime":
		rv, dv := le64(ro.Bytes), le64(do.Bytes)
		// MS-DTYP 2.3.3: a FILETIME is an unsigned count of 100 ns ticks;
		// MS-FSCC 2.4.7 admits only non-negative times. A value with the top
		// bit set is therefore not a valid time, so it is compared as a raw
		// value instead of being read as a negative int64 that the first-look
		// slack would accept as close to zero.
		rinvalid, dinvalid := rv > math.MaxInt64, dv > math.MaxInt64
		if rinvalid || dinvalid {
			if rv != dv {
				side := "both"
				switch {
				case rinvalid && !dinvalid:
					side = "ref"
				case dinvalid && !rinvalid:
					side = "dut"
				}
				return classed(s, "ftbtime", "invalid:"+side, fmt.Sprintf("%#x", rv), fmt.Sprintf("%#x", dv)), nil
			}
			break
		}
		if d := c.compareTime(s, path, "ftbtime", int64(rv), int64(dv), 1); d != nil {
			return d, nil
		}
	case "aceadd", "acedel", "aceedit":
		if d := c.compareSD(s, ro.Bytes, do.Bytes); d != nil {
			return d, nil
		}
	case "getxattr", "getacl":
		if s.Op == "getacl" {
			if d := c.compareSD(s, ro.Bytes, do.Bytes); d != nil {
				return d, nil
			}
		} else if !slices.Equal(ro.Bytes, do.Bytes) {
			return div(s, "value", short(ro.Bytes), short(do.Bytes)), nil
		}
	case "listxattr":
		if !slices.Equal(ro.Names, do.Names) {
			return div(s, "names", strings.Join(ro.Names, ","), strings.Join(do.Names, ",")), nil
		}
	case "testlock":
		if fmt.Sprint(ro.Lock) != fmt.Sprint(do.Lock) {
			return div(s, "lock", fmt.Sprint(ro.Lock), fmt.Sprint(do.Lock)), nil
		}
	}
	return nil, notes
}

// allocateUnsupported reports a v4.2 ALLOCATE answered EOPNOTSUPP by DittoFS
// while the reference succeeded: RFC 21 §9.3 has DittoFS answer ALLOCATE with
// NFS4ERR_NOTSUPP. ZERO_RANGE is included because the client sends it as a
// DEALLOCATE followed by ALLOCATE; DEALLOCATE itself is exercised by
// PUNCH_HOLE, which stays unclassed.
func (c *comparer) allocateUnsupported(s Step, ref, dut Reply) bool {
	if c.proto != "nfs" || c.vers != "4.2" || s.Op != "fallocate" {
		return false
	}
	switch s.Args["mode"] {
	case "0", "ZERO_RANGE":
	default:
		return false
	}
	return ref.Errno == 0 && dut.Errno == int(unix.EOPNOTSUPP)
}

// cloneUnsupported reports a v4.2 CLONE the reference refused while DittoFS
// served it: a reference export on a filesystem without reflink (ext4, for
// example) answers EOPNOTSUPP, and the client's alignment check returns
// EINVAL when DittoFS accepts a clone ext4 refuses as unaligned.
func (c *comparer) cloneUnsupported(s Step, ref, dut Reply) bool {
	if c.proto != "nfs" || c.vers != "4.2" || s.Op != "ficlone_range" {
		return false
	}
	if ref.Errno == int(unix.EOPNOTSUPP) && (dut.Errno == 0 || dut.Errno == int(unix.EINVAL)) {
		return true
	}
	return ref.Errno == int(unix.EINVAL) && dut.Errno == 0 && c.cloneUnaligned(s)
}

// ext4Block is the alignment ext4's reflink range requires; a clone whose
// offset, destination or length is not a multiple is refused by knfsd.
const ext4Block = 4096

func (c *comparer) cloneUnaligned(s Step) bool {
	for _, k := range []string{"off", "off2", "len"} {
		n, err := EvalSize(s.Args[k])
		if err != nil {
			return false
		}
		if n%ext4Block != 0 {
			return true
		}
	}
	return false
}

// setxattrTooBig reports a v4.2 SETXATTR of a 4096- or 65000-byte value that
// the ext4 reference refused with ENOSPC while DittoFS stored it.
func (c *comparer) setxattrTooBig(s Step, ref, dut Reply) bool {
	if c.proto != "nfs" || c.vers != "4.2" || s.Op != "setxattr" {
		return false
	}
	if ref.Errno != int(unix.ENOSPC) || dut.Errno != 0 {
		return false
	}
	v := s.Args["value"]
	i := strings.LastIndexByte(v, ':')
	if i < 0 {
		return false
	}
	n, err := strconv.Atoi(v[i+1:])
	return err == nil && n >= 4096
}

// seekDataNote returns the note for a SEEK_DATA answered ENXIO on one side
// and with an offset on the other, the same allocation difference as two
// different offsets (DESIGN.md §9.4): each server reports its own allocation,
// where written zeros can be data on one side and a hole on the other, and
// the client turns an empty allocated range into ENXIO. SEEK_HOLE is not
// excused: its ENXIO means an offset at or past the size, which both sides
// agree on.
func seekDataNote(s Step, ref, dut Reply) string {
	if s.Op != "lseek" || s.Args["whence"] != "SEEK_DATA" {
		return ""
	}
	enxio := int(unix.ENXIO)
	if (ref.Errno != enxio || dut.Errno != 0) && (ref.Errno != 0 || dut.Errno != enxio) {
		return ""
	}
	answer := func(r Reply) string {
		if r.Errno == enxio {
			return "ENXIO"
		}
		if r.Out == nil {
			return "0"
		}
		return fmt.Sprint(r.Out.N)
	}
	return fmt.Sprintf("SEEK_DATA: ref %s, dut %s (allocation-dependent)", answer(ref), answer(dut))
}

func (c *comparer) compareStat(s Step, path string, r, d *StatOut) (*Divergence, []string) {
	var notes []string
	if r.Type != d.Type {
		return div(s, "type", r.Type, d.Type), nil
	}
	// The object's type narrows a field's signature: a directory's size
	// and a file's are different situations.
	if r.Size != d.Size {
		// decision: on NFS a directory's size is the server's allocation (ext4 via
		// knfsd reports its directory block, DittoFS 0) and POSIX leaves it
		// unspecified, so a difference is a note and the remaining attributes are
		// still compared. A known entry would skip nlink, perm, owner and times on
		// every directory look, and the sweep always looks at one. SMB stays exact;
		// the knfsd reference control is relaxed too: it compares two ext4
		// exports, where a directory size difference would show a fixture problem
		// and stays visible as a note in the report. Overturn if a client or
		// DittoFS behaviour shows a directory's size carries meaning that must be
		// compared.
		if c.nfs && r.Type == "dir" {
			notes = append(notes, fmt.Sprintf("size: ref %d, dut %d (directory, allocation-dependent)", r.Size, d.Size))
		} else {
			return classed(s, "size", r.Type, fmt.Sprint(r.Size), fmt.Sprint(d.Size)), nil
		}
	}
	if r.Nlink != d.Nlink {
		return classed(s, "nlink", r.Type, fmt.Sprint(r.Nlink), fmt.Sprint(d.Nlink)), nil
	}
	if c.ownerBits {
		if r.Perm != d.Perm {
			return classed(s, "perm", r.Type, fmt.Sprintf("%04o", r.Perm), fmt.Sprintf("%04o", d.Perm)), nil
		}
		if r.UID != d.UID || r.GID != d.GID {
			return classed(s, "owner", r.Type, fmt.Sprintf("%d:%d", r.UID, r.GID), fmt.Sprintf("%d:%d", d.UID, d.GID)), nil
		}
	}
	dirty, written := false, false
	if isAttributeLook(s.Op) && path != "" {
		dirty = c.takeDirty(path)
		written = c.wasWritten(path)
	}
	// A stat follows a link and an lstat does not, so the two are different
	// objects and cannot share a remembered time. readdirplus reports lstat
	// attributes too.
	noFollowLook := s.Op == "lstat" || s.Op == "readdirplus"
	timePath := path
	if _, ok := c.linkTarget(path); ok && noFollowLook {
		timePath += "|lstat"
	}
	if dv := c.compareTime(s, timePath, "mtime", r.Mtime, d.Mtime, 100); dv != nil {
		if note, ok := c.cachingNote(s, dv, dirty, written); ok {
			notes = append(notes, note)
		} else {
			return dv, nil
		}
	}
	// decision: ctime is not compared. Samba reports a file's ChangeTime as
	// its modification time, while DittoFS reports when the file last
	// changed, metadata included, as Windows does; every ACL, attribute or
	// rename step and every first look at a tree object would diverge on a
	// difference of semantics, not a bug. Compare it again against a reference
	// whose ChangeTime moves on metadata changes (a Windows server).
	if r.HasBtime != d.HasBtime {
		return div(s, "btime", fmt.Sprint(r.HasBtime), fmt.Sprint(d.HasBtime)), nil
	}
	if r.HasBtime {
		if dv := c.compareTime(s, timePath, "btime", r.Btime, d.Btime, 100); dv != nil {
			return dv, nil
		}
	}
	// Inodes compare as a relation: paths sharing an inode on one side must
	// share it on the other. A path's own earlier number, carried by a
	// rename, is one of them: it is related before the look overwrites it,
	// so a rename that changed the object's id on one side diverges.
	if pr, ok := c.ino[0][path]; ok {
		if pd, ok := c.ino[1][path]; ok && (pr == r.Ino) != (pd == d.Ino) {
			return div(s, "inode", fmt.Sprintf("same as before: %v", pr == r.Ino),
				fmt.Sprintf("same as before: %v", pd == d.Ino)), nil
		}
	}
	c.ino[0][path], c.ino[1][path] = r.Ino, d.Ino
	for other, ri := range c.ino[0] {
		if other == path {
			continue
		}
		di, ok := c.ino[1][other]
		if !ok {
			continue
		}
		if (ri == r.Ino) != (di == d.Ino) {
			return div(s, "inode", fmt.Sprintf("same as %s: %v", other, ri == r.Ino),
				fmt.Sprintf("same as %s: %v", other, di == d.Ino)), nil
		}
	}
	// A stat follows a symlink, so the link and its target name one inode.
	// A stat or fstat follows a symlink, so the link and its target name one
	// inode. An lstat does not: it reports the link's own.
	if t, ok := c.linkTarget(path); ok && !noFollowLook && !c.noFollow {
		c.ino[0][t], c.ino[1][t] = r.Ino, d.Ino
	}
	if (r.Blocks == 0) != (d.Blocks == 0) || r.Blocks != d.Blocks {
		notes = append(notes, fmt.Sprintf("blocks: ref %d, dut %d (allocation-dependent)", r.Blocks, d.Blocks))
	}
	return nil, notes
}

// timeSlack is how far apart two first looks at a time may be, in 100 ns
// units. Each step runs on the reference and then on DittoFS, so an object
// the plan creates gets its times on the two sides a fraction of a second
// apart; one second covers that without hiding a time that is wrong.
const timeSlack = 10_000_000

// compareTime compares a timestamp (DESIGN.md §9.4). A first look at it
// compares the two values within timeSlack; every later look compares how it
// moved since the previous one on its own side — unchanged, advanced or went
// back — because the two servers stamp the same event at slightly different
// instants. A time the plan set (utimensat, setbtime, the tree's setup) is
// recorded as the previous value on both sides, so "unchanged" after it means
// both kept exactly what was set. unit converts the value to 100 ns units.
func (c *comparer) compareTime(s Step, path, field string, r, d int64, unit int64) *Divergence {
	key := path + "|" + field
	r, d = r/unit, d/unit
	pr, okr := c.prev[0][key]
	pd, okd := c.prev[1][key]
	c.prev[0][key], c.prev[1][key] = r, d
	if !okr || !okd {
		if diff := r - d; diff > timeSlack || diff < -timeSlack {
			dv := div(s, field, fmt.Sprint(r), fmt.Sprint(d))
			dv.Sig = fmt.Sprintf("%s:%s:apart", s.Op, field)
			return dv
		}
		return nil
	}
	rel := func(p, v int64) string {
		switch {
		case p == v:
			return "unchanged"
		case v > p:
			return "advanced"
		}
		return "went-back"
	}
	rr, dr := rel(pr, r), rel(pd, d)
	if rr != dr {
		dv := div(s, field, rr, dr)
		dv.Sig = fmt.Sprintf("%s:%s:%s/%s", s.Op, field, rr, dr)
		return dv
	}
	return nil
}

// compareSD compares a descriptor part by part, so a signature names the
// part that differs: owner, group, dacl, sacl or control.
func (c *comparer) compareSD(s Step, rb, db []byte) *Divergence {
	rd, rerr := sd.Unmarshal(rb)
	dd, derr := sd.Unmarshal(db)
	if rerr != nil || derr != nil {
		if !slices.Equal(rb, db) {
			return div(s, "sd-unparseable", c.formatSD(rb), c.formatSD(db))
		}
		return nil
	}
	name := func(x *sd.SID) string {
		if x == nil {
			return "-"
		}
		return c.res.Name(*x)
	}
	// An owner or group difference is signed by the two trustees, which are
	// normalised names (§9.3), and an ACL difference by the part of the
	// first entry that differs.
	if a, b := name(rd.Owner), name(dd.Owner); a != b {
		return classed(s, "owner", a+"/"+b, a, b)
	}
	if a, b := name(rd.Group), name(dd.Group); a != b {
		return classed(s, "group", a+"/"+b, a, b)
	}
	acl := func(d *sd.SD, dacl bool) string {
		x := &sd.SD{Control: d.Control}
		if dacl {
			x.DACL = d.DACL
			x.Control &^= sd.SACLPresent | sd.SACLProtected | sd.SACLAutoInherited | sd.SACLAutoInheritReq
		} else {
			x.SACL = d.SACL
			x.Control &^= sd.DACLPresent | sd.DACLProtected | sd.DACLAutoInherited | sd.DACLAutoInheritReq
		}
		return c.res.Format(x)
	}
	if a, b := acl(rd, true), acl(dd, true); a != b {
		return classed(s, "dacl", c.aclDiff(rd.DACL, dd.DACL), a, b)
	}
	if a, b := acl(rd, false), acl(dd, false); a != b {
		return classed(s, "sacl", c.aclDiff(rd.SACL, dd.SACL), a, b)
	}
	return nil
}

// aclDiff names what differs between two ACLs whose formatted forms differ:
// one is null, the first entry that differs (its type, flags, mask or
// trustee), the number of entries, or else the control flags.
func (c *comparer) aclDiff(r, d *sd.ACL) string {
	if (r == nil) != (d == nil) {
		return "null"
	}
	if r == nil {
		return "control"
	}
	for i := range min(len(r.ACEs), len(d.ACEs)) {
		a, b := r.ACEs[i], d.ACEs[i]
		switch {
		case a.Type != b.Type:
			return "type"
		case a.Flags != b.Flags:
			return "flags"
		case a.Mask != b.Mask:
			return "mask"
		case c.res.Name(a.SID) != c.res.Name(b.SID):
			return "trustee"
		case !slices.Equal(a.Raw, b.Raw):
			return "body"
		}
	}
	if len(r.ACEs) != len(d.ACEs) {
		return "count"
	}
	return "control"
}

func (c *comparer) formatSD(b []byte) string {
	d, err := sd.Unmarshal(b)
	if err != nil {
		return "unparseable:" + hex.EncodeToString(b)
	}
	return c.res.Format(d)
}

// isSillyName reports a name a client gave a file it unlinked while open.
func isSillyName(name string) bool {
	return strings.HasPrefix(name, ".__smb") || strings.HasPrefix(name, ".nfs")
}

// sillyNames replaces the counter in the name a client gives a file
// unlinked while open (".__smb005B"): the counter is the client's, not the
// server's, and differs between the two mounts.
func sillyNames(es []DirEnt) []DirEnt {
	out := make([]DirEnt, len(es))
	for i, e := range es {
		name := entName(e)
		switch {
		case strings.HasPrefix(name, ".__smb"):
			name = ".__smb*" // the cifs client
		case strings.HasPrefix(name, ".nfs"):
			name = ".nfs*" // the Linux NFS client's silly rename
		}
		e.Name, e.Raw = name, nil
		out[i] = e
	}
	slices.SortStableFunc(out, func(a, b DirEnt) int { return strings.Compare(a.Name, b.Name) })
	return out
}

func equalDirEnts(a, b []DirEnt) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Name != b[i].Name || a[i].Type != b[i].Type {
			return false
		}
	}
	return true
}

func fmtDir(es []DirEnt) string {
	var parts []string
	for _, e := range es {
		parts = append(parts, displayName(entName(e))+"("+e.Type+")")
	}
	return "[" + strings.Join(parts, " ") + "]"
}

func displayName(s string) string {
	if utf8.ValidString(s) {
		return s
	}
	return strconv.Quote(s)
}

func (c *comparer) compareReaddirplus(s Step, path string, ro, do *Output) (*Divergence, []string) {
	rnorm := sillyNames(ro.Dir)
	dnorm := sillyNames(do.Dir)
	if !equalDirEnts(rnorm, dnorm) {
		return div(s, "listing", fmtDir(rnorm), fmtDir(dnorm)), nil
	}
	var notes []string
	for i := range rnorm {
		re, de := rnorm[i], dnorm[i]
		// Fillers' times are never compared (DESIGN §9.1), and silly names
		// are client bookkeeping skipped by the sweep too.
		if IsFiller(re.Name) || isSillyName(re.Name) {
			continue
		}
		if re.Stat == nil && de.Stat == nil {
			continue
		}
		if re.Stat == nil || de.Stat == nil {
			return div(s, "stat", fmt.Sprint(re.Stat), fmt.Sprint(de.Stat)), nil
		}
		p := joinRel(path, CollapseName(re.Name))
		d, n := c.compareStat(s, p, re.Stat, de.Stat)
		if d != nil {
			return d, nil
		}
		notes = append(notes, n...)
	}
	return nil, notes
}

// compareGetdents accumulates a directory handle slot across getdents batches
// and compares only at EOF: server ordering and batch boundaries are not part
// of the contract. Duplicate stable names diverge; names present on one side
// only are notes when a namespace step changed them while the slot was open.
// decision: the getdents handle op is used instead of a compound list-mutate
// step so ordinary namespace steps by any user can interleave with the read.
// Overturn if plan shape makes multi-batch listings too rare to test.
func (c *comparer) compareGetdents(s Step, ro, do *Output) (*Divergence, []string) {
	slot := s.Args["slot"]
	acc := c.dirs[slot]
	if acc == nil {
		// decision: a slot opened with plain open (not opendir) or reopened
		// has no listing history to compare, so its getdents output is not
		// checked. Overturn if plans commonly open directories with open.
		return nil, nil
	}
	if acc.done {
		return nil, nil
	}
	for side, o := range []*Output{ro, do} {
		for _, e := range o.Dir {
			name := entName(e)
			if name == "." || name == ".." || isSillyName(name) {
				continue
			}
			acc.count[side][name]++
			acc.types[side][name] = e.Type
		}
		acc.eof[side] = acc.eof[side] || o.Eof
	}
	if !acc.eof[0] || !acc.eof[1] {
		return nil, nil
	}
	acc.done = true
	var notes []string
	isMutated := func(name string) bool {
		return acc.mutated[joinRel(acc.dir, name)]
	}
	// Duplicates: a stable name returned twice is a server bug; a name that
	// changed while listing may legitimately appear twice.
	allNames := map[string]bool{}
	for _, m := range acc.count {
		for n := range m {
			allNames[n] = true
		}
	}
	for _, name := range slices.Sorted(maps.Keys(allNames)) {
		if acc.count[0][name] <= 1 && acc.count[1][name] <= 1 {
			continue
		}
		if isMutated(name) {
			notes = append(notes, fmt.Sprintf("getdents: %s changed while listing (ref x%d, dut x%d)",
				displayName(name), acc.count[0][name], acc.count[1][name]))
			continue
		}
		return div(s, "duplicate",
			fmt.Sprintf("ref %s x%d", displayName(name), acc.count[0][name]),
			fmt.Sprintf("dut %s x%d", displayName(name), acc.count[1][name])), nil
	}
	var missingRef, missingDut []string
	seen := map[string]bool{}
	for _, name := range slices.Sorted(maps.Keys(acc.types[0])) {
		seen[name] = true
		typ := acc.types[0][name]
		dt, ok := acc.types[1][name]
		if !ok {
			if isMutated(name) {
				notes = append(notes, fmt.Sprintf("getdents: %s only on ref while changing", displayName(name)))
			} else {
				missingRef = append(missingRef, displayName(name))
			}
			continue
		}
		if dt != typ && typ != "unknown" && dt != "unknown" {
			if isMutated(name) {
				notes = append(notes, fmt.Sprintf("getdents: %s changed type while listing (ref %s, dut %s)",
					displayName(name), typ, dt))
			} else {
				return div(s, "type", fmt.Sprintf("%s %s", displayName(name), typ), fmt.Sprintf("%s %s", displayName(name), dt)), nil
			}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(acc.types[1])) {
		if seen[name] {
			continue
		}
		if isMutated(name) {
			notes = append(notes, fmt.Sprintf("getdents: %s only on dut while changing", displayName(name)))
		} else {
			missingDut = append(missingDut, displayName(name))
		}
	}
	if len(missingRef) > 0 || len(missingDut) > 0 {
		return div(s, "listing", "only on ref: "+strings.Join(missingRef, ","), "only on dut: "+strings.Join(missingDut, ",")), nil
	}
	return nil, notes
}

func short(b []byte) string {
	if len(b) > 32 {
		return fmt.Sprintf("%d bytes %x…", len(b), b[:32])
	}
	return fmt.Sprintf("%d bytes %x", len(b), b)
}

func le32(b []byte) uint32 {
	if len(b) < 4 {
		return 0
	}
	return binary.LittleEndian.Uint32(b)
}

func le64(b []byte) uint64 {
	if len(b) < 8 {
		return 0
	}
	return binary.LittleEndian.Uint64(b)
}

func isACEEdit(op string) bool { return op == "aceadd" || op == "acedel" || op == "aceedit" }

// IsSDWrite reports whether op writes a security descriptor: the runner reads
// the result back after each one (DESIGN.md §9.1).
func IsSDWrite(op string) bool {
	return op == "setacl" || op == "setowner" || isACEEdit(op)
}
