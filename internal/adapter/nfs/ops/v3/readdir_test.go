package v3

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest/memory"
)

// listed is one entry of a READDIR or READDIRPLUS reply as a client reads
// it, with the bytes entry3's own fields took.
type listed struct {
	fileid uint64
	name   string
	cookie uint64
	attrs  bool
	fattr  []byte // the entry's fattr3, when attrs
	handle []byte
	size   int // the entry's link, fileid, name and cookie
}

// reply is a READDIR or READDIRPLUS reply as a client reads it.
type reply struct {
	status  uint32
	dirAttr bool
	verf    uint64
	entries []listed
	eof     bool
}

// readReply reads a READDIR reply, or a READDIRPLUS one when plus, by hand
// from RFC 1813 sections 3.3.16 and 3.3.17, not through the codec under test.
func readReply(t *testing.T, b []byte, plus bool) reply {
	t.Helper()
	word := func() uint32 {
		if len(b) < 4 {
			t.Fatalf("the reply ends early")
		}
		w := binary.BigEndian.Uint32(b)
		b = b[4:]
		return w
	}
	hyper := func() uint64 { return uint64(word())<<32 | uint64(word()) }
	skip := func(n int) {
		if len(b) < n {
			t.Fatalf("the reply ends early")
		}
		b = b[n:]
	}
	var r reply
	r.status = word()
	if r.dirAttr = word() == 1; r.dirAttr {
		skip(84)
	}
	if r.status != 0 {
		if len(b) != 0 {
			t.Fatalf("a failure carries %d bytes past its attributes", len(b))
		}
		return r
	}
	r.verf = hyper()
	for word() == 1 {
		e := listed{fileid: hyper()}
		n := int(word())
		e.name = string(b[:n])
		skip((n + 3) &^ 3)
		e.cookie = hyper()
		e.size = 24 + (n+3)&^3
		if plus {
			if e.attrs = word() == 1; e.attrs {
				if len(b) >= 84 {
					e.fattr = bytes.Clone(b[:84])
				}
				skip(84)
			}
			if word() == 1 {
				n := int(word())
				e.handle = bytes.Clone(b[:n])
				skip((n + 3) &^ 3)
			}
		}
		r.entries = append(r.entries, e)
	}
	r.eof = word() == 1
	if len(b) != 0 {
		t.Fatalf("%d bytes past eof", len(b))
	}
	return r
}

// readdir is a READDIR of dir by c, as the client reads its reply.
func (g *rig) readdir(t *testing.T, c vfs.Call, a readdir3Args) reply {
	t.Helper()
	return readReply(t, g.callAs(t, c, procReaddir, &a, adaptertest.Expect{}), false)
}

// readdirplus is a READDIRPLUS of dir by c, as the client reads its reply.
func (g *rig) readdirplus(t *testing.T, c vfs.Call, a readdirplus3Args) reply {
	t.Helper()
	return readReply(t, g.callAs(t, c, procReaddirplus, &a, adaptertest.Expect{}), true)
}

// numbered makes n files in dir and answers each name's Number. It folds
// the directory's time deltas every 256 creates, as the directory's primary
// does, so a create does not read every delta the ones before it left.
func (g *rig) numbered(t *testing.T, dir vfs.Handle, n int) map[string]uint64 {
	t.Helper()
	nums := map[string]uint64{}
	id := g.file(t, dir).ID
	for i := range n {
		for more := i%256 == 255; more; {
			var err error
			if more, _, err = g.rn.Mem.Store.Store.Namespace().FoldDirectory(t.Context(), g.rn.Mem.Store.Share.ID, id); err != nil {
				t.Fatalf("fold: %v", err)
			}
		}
		name := fmt.Sprintf("f%05d", i)
		r, err := g.rn.Mem.Create(t.Context(), g.admin, dir, []byte(name), vfs.CreateArgs{Kind: vfs.CreateRegular})
		if err != nil {
			t.Fatalf("create %s: %v", name, err)
		}
		nums[name] = r.File.Number
	}
	return nums
}

// A directory of 10^4 entries, 10^3 under the race detector, listed page by page, each page resuming from
// the last cookie and verifier the one before answered, lists "." and ".."
// first, then each entry once, every cookie's top bit clear and above the
// reserved 0 to 2, each fileid its file's Number, the same verifier, the
// share's ID folded, on every page, and eof on the last page alone; a resume
// with a zero verifier answers the same as one with the share's.
func TestReaddirListsEveryEntryOnce(t *testing.T) {
	g := newRig(t)
	root := g.rn.Mem.Store.Root
	d := g.create(t, root, "d", vfs.CreateArgs{Kind: vfs.CreateDir})
	n := 10_000
	if prof.RaceEnabled {
		// The detector slows each create tenfold, past the package's time
		// limit; a race run checks the listing's concurrency, not its scale.
		n = 1_000
	}
	nums := g.numbered(t, d, n)
	dir := g.file(t, d)
	verf := binary.BigEndian.Uint64(dir.Share[:8]) ^ binary.BigEndian.Uint64(dir.Share[8:])

	seen := map[string]bool{}
	a := readdir3Args{Dir: nfsFH3{Data: d}, Count: 4096}
	pages := 0
	for {
		r := g.readdir(t, g.admin, a)
		pages++
		if r.status != 0 || !r.dirAttr || r.verf != verf {
			t.Fatalf("page %d: status %d, directory attributes %v, verifier %x; want 0, true, %x", pages, r.status, r.dirAttr, r.verf, verf)
		}
		for i, e := range r.entries {
			switch {
			case pages == 1 && i == 0:
				if e.name != "." || e.cookie != 1 || e.fileid != dir.Number {
					t.Errorf("the first entry is %+v, want . at cookie 1 numbered %d", e, dir.Number)
				}
				continue
			case pages == 1 && i == 1:
				if e.name != ".." || e.cookie != 2 || e.fileid != g.file(t, root).Number {
					t.Errorf("the second entry is %+v, want .. at cookie 2 numbered the root's", e)
				}
				continue
			}
			if seen[e.name] {
				t.Errorf("page %d lists %s again", pages, e.name)
			}
			seen[e.name] = true
			if want, ok := nums[e.name]; !ok || e.fileid != want {
				t.Errorf("%s: fileid %d, want its Number %d", e.name, e.fileid, want)
			}
			if e.cookie <= 2 || e.cookie>>63 != 0 {
				t.Errorf("%s: cookie %#x, want above 2 with its top bit clear", e.name, e.cookie)
			}
		}
		if r.eof {
			break
		}
		if len(r.entries) == 0 {
			t.Fatalf("page %d lists nothing and is not the end", pages)
		}
		a.Cookie, a.Cookieverf = r.entries[len(r.entries)-1].cookie, r.verf
		if pages%2 == 0 {
			a.Cookieverf = 0
		}
	}
	if len(seen) != len(nums) || pages < 2 {
		t.Errorf("%d pages listed %d entries, want every one of %d over many pages", pages, len(seen), len(nums))
	}
}

// A non-zero cookie with another share's verifier is NFS3ERR_BAD_COOKIE,
// the directory's attributes beside it; a count whose reply cannot hold the
// first entry is NFS3ERR_TOOSMALL.
func TestReaddirRefusesABadVerifierAndATooSmallCount(t *testing.T) {
	g := newRig(t)
	root := g.rn.Mem.Store.Root
	g.numbered(t, root, 3)
	first := g.readdir(t, g.admin, readdir3Args{Dir: nfsFH3{Data: root}, Count: 4096})
	last := first.entries[len(first.entries)-1].cookie
	other := first.verf ^ 1
	if r := g.readdir(t, g.admin, readdir3Args{Dir: nfsFH3{Data: root}, Cookie: last, Cookieverf: other, Count: 4096}); r.status != wire.NFS3ErrBadCookie || !r.dirAttr {
		t.Errorf("another share's verifier answered status %d, attributes %v; want NFS3ERR_BAD_COOKIE with the directory's", r.status, r.dirAttr)
	}
	if r := g.readdir(t, g.admin, readdir3Args{Dir: nfsFH3{Data: root}, Count: readdirFixed + entry3Min - 1}); r.status != wire.NFS3ErrTooSmall {
		t.Errorf("a count one byte short of the first entry answered %d, want NFS3ERR_TOOSMALL", r.status)
	}
	if r := g.readdir(t, g.admin, readdir3Args{Dir: nfsFH3{Data: root}, Count: readdirFixed + entry3Min + 4}); r.status != 0 || len(r.entries) != 1 || r.eof {
		t.Errorf("a count holding one entry answered %d with %d entries, eof %v; want ., not the end", r.status, len(r.entries), r.eof)
	}
}

// READDIR's and READDIRPLUS's Bound clamp a count past the record to rtmax
// and to room, a multiple of four, and a count of 2^32 - 1 is answered, not
// refused, its reply within the bound.
func TestReaddirCountIsClamped(t *testing.T) {
	r := &core.Request{Version: wire.VersNFS3}
	for _, c := range []struct {
		count, want uint32
		room        int
	}{
		{math.MaxUint32, rtmax, 1 << 30},
		{math.MaxUint32, 5000, 5003},
		{4096, 4096, 1 << 30},
		{10, 10, 1 << 30},
	} {
		a := readdir3Args{Count: c.count}
		n, ok := readdirBound(r, &a, c.room)
		if !ok || a.Count != c.want || n != max(int(c.want), readdirFixed) || n > c.room {
			t.Errorf("count %d in room %d: clamped to %d, bound %d, %v; want %d within the room", c.count, c.room, a.Count, n, ok, c.want)
		}
		p := readdirplus3Args{Maxcount: c.count}
		if _, ok := readdirplusBound(r, &p, c.room); !ok || p.Maxcount != c.want {
			t.Errorf("maxcount %d in room %d: clamped to %d, %v; want %d", c.count, c.room, p.Maxcount, ok, c.want)
		}
	}
	g := newRig(t)
	g.numbered(t, g.rn.Mem.Store.Root, 3)
	if r := g.readdir(t, g.admin, readdir3Args{Dir: nfsFH3{Data: g.rn.Mem.Store.Root}, Count: math.MaxUint32}); r.status != 0 || len(r.entries) != 5 || !r.eof {
		t.Errorf("a count of 2^32 - 1 answered %d with %d entries, eof %v; want all 5 and the end", r.status, len(r.entries), r.eof)
	}
}

// A READDIRPLUS with a small dircount and a large maxcount answers no more
// names, cookies and file ids than dircount holds, each with its attributes
// and handle, and not the end; maxcount alone would hold every entry.
func TestReaddirplusKeepsWithinDircount(t *testing.T) {
	g := newRig(t)
	root := g.rn.Mem.Store.Root
	nums := g.numbered(t, root, 50)
	const dircount = 256
	r := g.readdirplus(t, g.admin, readdirplus3Args{Dir: nfsFH3{Data: root}, Dircount: dircount, Maxcount: 1 << 20})
	if r.status != 0 || r.eof || len(r.entries) == 0 {
		t.Fatalf("READDIRPLUS answered %d with %d entries, eof %v; want some entries, not the end", r.status, len(r.entries), r.eof)
	}
	used := 0
	for _, e := range r.entries {
		used += e.size
		if want, ok := nums[e.name]; ok && e.fileid != want || !e.attrs || len(e.handle) == 0 {
			t.Errorf("%s: fileid %d, attributes %v, handle %x; want its Number, attributes and handle", e.name, e.fileid, e.attrs, e.handle)
		}
	}
	if used > dircount {
		t.Errorf("the entries' names, cookies and file ids take %d bytes, past dircount's %d", used, dircount)
	}
}

// An entry renamed and one hard-linked are listed with their file's number,
// by READDIR and READDIRPLUS alike.
func TestAMovedOrLinkedEntryKeepsItsNumber(t *testing.T) {
	g := newRig(t)
	root := g.rn.Mem.Store.Root
	a, err := g.rn.Mem.Create(t.Context(), g.admin, root, []byte("a"), vfs.CreateArgs{Kind: vfs.CreateRegular})
	if err != nil {
		t.Fatal(err)
	}
	b, err := g.rn.Mem.Create(t.Context(), g.admin, root, []byte("b"), vfs.CreateArgs{Kind: vfs.CreateRegular})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := g.rn.Mem.Rename(t.Context(), g.admin, vfs.Target{H: root}, []byte("a"), root, []byte("moved"), false); err != nil {
		t.Fatal(err)
	}
	if _, err := g.rn.Mem.Link(t.Context(), g.admin, root, []byte("linked"), b.Handle); err != nil {
		t.Fatal(err)
	}
	want := map[string]uint64{"moved": a.File.Number, "linked": b.File.Number, "b": b.File.Number}
	for name, r := range map[string]reply{
		"READDIR":     g.readdir(t, g.admin, readdir3Args{Dir: nfsFH3{Data: root}, Count: 4096}),
		"READDIRPLUS": g.readdirplus(t, g.admin, readdirplus3Args{Dir: nfsFH3{Data: root}, Dircount: 4096, Maxcount: 1 << 16}),
	} {
		got := map[string]uint64{}
		for _, e := range r.entries {
			got[e.name] = e.fileid
		}
		for n, w := range want {
			if got[n] != w {
				t.Errorf("%s numbered %s %d, want its file's %d", name, n, got[n], w)
			}
		}
	}
}

// A caller who may list a directory but not traverse it gets each entry's
// fileid, its file's Number, by READDIR and READDIRPLUS, the latter with no
// attributes or handle, and no "..", whose number is the parent's.
func TestReaddirWithoutTraverseNumbersEachEntry(t *testing.T) {
	g := newRig(t)
	root := g.rn.Mem.Store.Root
	d := g.create(t, root, "d", vfs.CreateArgs{Kind: vfs.CreateDir, Attrs: vfs.Attrs{}.WithMode(0o744)})
	nums := g.numbered(t, d, 3)
	other := readWriter(t, g)
	for name, r := range map[string]reply{
		"READDIR":     g.readdir(t, other, readdir3Args{Dir: nfsFH3{Data: d}, Count: 4096}),
		"READDIRPLUS": g.readdirplus(t, other, readdirplus3Args{Dir: nfsFH3{Data: d}, Dircount: 4096, Maxcount: 1 << 16}),
	} {
		if r.status != 0 || len(r.entries) != 4 {
			t.Fatalf("%s answered %d with %+v, want . and the three files", name, r.status, r.entries)
		}
		for _, e := range r.entries[1:] {
			if e.fileid != nums[e.name] || e.attrs || e.handle != nil {
				t.Errorf("%s: %s numbered %d with attributes %v and handle %x; want its Number %d alone", name, e.name, e.fileid, e.attrs, e.handle, nums[e.name])
			}
		}
	}
}

// RFC 21 section 13's "section 7.2 cookies" row: on a share whose digest key
// makes CollideA and CollideB collide, a READDIR whose count ends a page
// between the two ends before the pair, not the end, and the next page,
// from the last cookie sent, holds both under one cookie.
func TestReaddirNeverEndsInsideACollisionChain(t *testing.T) {
	g := newRigOver(t, memory.Colliding)
	root := g.rn.Mem.Store.Root
	for _, name := range []string{memory.CollideA, "x", memory.CollideB, "y", "z"} {
		g.create(t, root, name, vfs.CreateArgs{Kind: vfs.CreateRegular})
	}
	all := g.readdir(t, g.admin, readdir3Args{Dir: nfsFH3{Data: root}, Count: 4096})
	pair := -1
	for i := 1; i < len(all.entries); i++ {
		if all.entries[i].cookie == all.entries[i-1].cookie {
			pair = i - 1
		}
	}
	if pair < 0 || len(all.entries) != 7 {
		t.Fatalf("the listing is %+v, want 7 entries with the colliding pair under one cookie", all.entries)
	}
	count := readdirFixed
	for _, e := range all.entries[:pair+1] {
		count += e.size
	}
	r := g.readdir(t, g.admin, readdir3Args{Dir: nfsFH3{Data: root}, Count: uint32(count)})
	if r.status != 0 || r.eof || len(r.entries) != pair {
		t.Fatalf("a count ending between the pair answered %d with %d entries, eof %v; want the %d before the pair", r.status, len(r.entries), r.eof, pair)
	}
	next := g.readdir(t, g.admin, readdir3Args{Dir: nfsFH3{Data: root}, Cookie: r.entries[len(r.entries)-1].cookie, Cookieverf: r.verf, Count: 4096})
	if len(next.entries) < 2 || next.entries[0].cookie != next.entries[1].cookie ||
		next.entries[0].name+next.entries[1].name != memory.CollideA+memory.CollideB &&
			next.entries[0].name+next.entries[1].name != memory.CollideB+memory.CollideA {
		t.Errorf("the next page is %+v, want the colliding pair first, under one cookie", next.entries)
	}
}

// A READDIRPLUS after an UNSTABLE WRITE answers the file's size with the
// staged bytes, as GETATTR does, not the size last committed.
func TestReaddirplusAnswersStagedWrites(t *testing.T) {
	g := newRig(t)
	root := g.rn.Mem.Store.Root
	h := g.create(t, root, "f", vfs.CreateArgs{Kind: vfs.CreateRegular})
	data := bytes.Repeat([]byte("x"), 5000)
	g.call(t, procWrite, &write3Args{File: nfsFH3{Data: h}, Count: uint32(len(data)), Stable: stableHow{How: unstable}, Data: data}, writeCall)
	if got := g.file(t, h).Size; got != int64(len(data)) {
		t.Fatalf("GETATTR's size after the write is %d, want %d", got, len(data))
	}
	r := g.readdirplus(t, g.admin, readdirplus3Args{Dir: nfsFH3{Data: root}, Dircount: 4096, Maxcount: 1 << 16})
	for _, e := range r.entries {
		if e.name != "f" {
			continue
		}
		if !e.attrs {
			t.Fatalf("f is listed without attributes")
		}
		// size is fattr3's sixth field, after five words.
		if got := binary.BigEndian.Uint64(e.fattr[20:]); got != uint64(len(data)) {
			t.Errorf("READDIRPLUS answered f's size %d, want the staged %d", got, len(data))
		}
		return
	}
	t.Fatalf("READDIRPLUS answered %d with %+v, want f listed", r.status, r.entries)
}

// A READDIRPLUS whose maxcount holds a few of many long-named entries
// answers a resok within maxcount, and not the end; dircount alone would
// hold every entry.
func TestReaddirplusKeepsWithinMaxcount(t *testing.T) {
	g := newRig(t)
	root := g.rn.Mem.Store.Root
	for i := range 60 {
		g.create(t, root, fmt.Sprintf("%0200d", i), vfs.CreateArgs{Kind: vfs.CreateRegular})
	}
	const maxcount = 4096
	b := g.callAs(t, g.admin, procReaddirplus, &readdirplus3Args{Dir: nfsFH3{Data: root}, Dircount: 1 << 16, Maxcount: maxcount}, adaptertest.Expect{})
	r := readReply(t, b, true)
	if r.status != 0 || r.eof || len(r.entries) < 3 || len(b)-4 > maxcount {
		t.Errorf("maxcount %d answered %d with %d entries in %d bytes past the status, eof %v; want some files within maxcount, not the end", maxcount, r.status, len(r.entries), len(b)-4, r.eof)
	}
}

// A READDIR resuming from cookie 1, after ".", lists ".." and every entry,
// and one from cookie 2, after "..", every entry: each the listing from
// cookie 0 past the entries already sent.
func TestReaddirResumesAfterDotAndDotDot(t *testing.T) {
	g := newRig(t)
	d := g.create(t, g.rn.Mem.Store.Root, "d", vfs.CreateArgs{Kind: vfs.CreateDir})
	g.numbered(t, d, 3)
	all := g.readdir(t, g.admin, readdir3Args{Dir: nfsFH3{Data: d}, Count: 4096})
	if len(all.entries) != 5 || all.entries[1].name != ".." {
		t.Fatalf("the listing is %+v, want ., .. and three files", all.entries)
	}
	for cookie := uint64(1); cookie <= 2; cookie++ {
		r := g.readdir(t, g.admin, readdir3Args{Dir: nfsFH3{Data: d}, Cookie: cookie, Cookieverf: all.verf, Count: 4096})
		want := all.entries[cookie:]
		if r.status != 0 || !r.eof || len(r.entries) != len(want) {
			t.Errorf("from cookie %d: answered %d with %+v, eof %v; want %+v and the end", cookie, r.status, r.entries, r.eof, want)
			continue
		}
		for i, e := range r.entries {
			if e.name != want[i].name || e.cookie != want[i].cookie {
				t.Errorf("from cookie %d: entry %d is %s at cookie %d, want %s at %d", cookie, i, e.name, e.cookie, want[i].name, want[i].cookie)
			}
		}
	}
}

// A READDIR from cookie 0 with another share's verifier answers NFS3_OK
// with the listing, under this share's verifier.
func TestReaddirIgnoresAVerifierOnCookieZero(t *testing.T) {
	g := newRig(t)
	root := g.rn.Mem.Store.Root
	g.numbered(t, root, 3)
	other, _ := g.rn.Mem.AddShare(t, "other", "/other")
	verf := binary.BigEndian.Uint64(other[:8]) ^ binary.BigEndian.Uint64(other[8:])
	r := g.readdir(t, g.admin, readdir3Args{Dir: nfsFH3{Data: root}, Cookieverf: verf, Count: 4096})
	if r.status != 0 || len(r.entries) != 5 || r.verf == verf {
		t.Errorf("cookie 0 with another share's verifier answered %d with %d entries under verifier %x; want 0 with all 5 under this share's, not %x", r.status, len(r.entries), r.verf, verf)
	}
}

// A count, or a maxcount, below the resok's fixed bytes is NFS3ERR_TOOSMALL
// even on a page with no entries to send, past the directory's end.
func TestReaddirCountBelowItsFixedBytesIsTooSmall(t *testing.T) {
	g := newRig(t)
	root := g.rn.Mem.Store.Root
	g.numbered(t, root, 3)
	all := g.readdir(t, g.admin, readdir3Args{Dir: nfsFH3{Data: root}, Count: 4096})
	last := all.entries[len(all.entries)-1].cookie
	if r := g.readdir(t, g.admin, readdir3Args{Dir: nfsFH3{Data: root}, Cookie: last, Cookieverf: all.verf, Count: readdirFixed - 4}); r.status != wire.NFS3ErrTooSmall {
		t.Errorf("READDIR's count %d past the end answered %d, want NFS3ERR_TOOSMALL", readdirFixed-4, r.status)
	}
	if r := g.readdirplus(t, g.admin, readdirplus3Args{Dir: nfsFH3{Data: root}, Cookie: last, Cookieverf: all.verf, Dircount: 4096, Maxcount: readdirFixed - 4}); r.status != wire.NFS3ErrTooSmall {
		t.Errorf("READDIRPLUS's maxcount %d past the end answered %d, want NFS3ERR_TOOSMALL", readdirFixed-4, r.status)
	}
}
