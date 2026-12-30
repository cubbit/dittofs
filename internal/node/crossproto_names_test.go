package node_test

import (
	"bytes"
	"encoding/binary"
	"slices"
	"strconv"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfsclient"
	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfswire"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/openstate"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// The rows of RFC 22 section 18 on one file seen over SMB and over NFS: its changes, its names
// and its attributes, made over one protocol and read over the other.

// What these rows send and read beyond the other rows' numbers.
const (
	nfs3Lookup  = 3 // RFC 1813 section 3.3
	nfs3Create  = 8
	nfs3Mkdir   = 9
	nfs3Symlink = 10
	nfs3Remove  = 12
	nfs3Rmdir   = 13
	nfs3Rename  = 14

	nfs3Guarded  = 1 // a CREATE's mode (3.3.8)
	nfs3ErrNoEnt = 2
	nfs3ErrInval = 22

	fattr3UsedAt  = fattr3SizeAt + xdrHyperW
	fattr3CtimeAt = fattr3MtimeAt + nfstime3W

	smbQueryDirectory = 0x000E
	smbChangeNotify   = 0x000F

	smbNoMoreFiles      = 0x80000006
	smbStoppedOnSymlink = 0x8000002D
	smbDeletePending    = 0xC0000056

	smbExisting    = 1 // a CREATE's CreateDisposition (MS-SMB2 2.2.13)
	smbNew         = 2
	smbDirectory   = 0x1 // and its CreateOptions
	smbNoDirectory = 0x40
	smbLinkItself  = 0x00200000
	smbHidden      = 0x2 // and its FileAttributes (MS-FSCC 2.6)

	smbStandardInfo   = 5 // information classes (MS-FSCC 2.4)
	smbInternalInfo   = 6
	smbRenameInfo     = 10
	smbNamesInfo      = 12
	smbAllocationInfo = 19
	smbIDInfo         = 59

	smbReparsePoint = 0x000900A8 // FSCTL_GET_REPARSE_POINT (MS-FSCC 2.3)
	smbObjectID     = 0x0009009C
)

// entry3 is the diropargs3 of name in dir (RFC 1813 section 2.6).
func entry3(dir vfs.Handle, name string) []byte {
	return append(xdrOpaque(dir), xdrOpaque([]byte(name))...)
}

// set3 is what a call sets of a file's attributes, each that is not 0.
type set3 struct{ mode, uid, gid, mtime uint32 }

// sattr3 is a as a sattr3 (RFC 1813 section 2.6).
func (a set3) sattr3() []byte {
	const clientTime = 2 // SET_TO_CLIENT_TIME
	var w nfswire.Writer
	for _, v := range []uint32{a.mode, a.uid, a.gid} {
		if v == 0 {
			w.Uint32(0)
			continue
		}
		w.Uint32(1)
		w.Uint32(v)
	}
	w.Uint32(0) // size
	w.Uint32(0) // atime
	if a.mtime == 0 {
		w.Uint32(0)
		return w.Bytes()
	}
	w.Uint32(clientTime)
	w.Uint32(a.mtime)
	w.Uint32(0)
	return w.Bytes()
}

// gets is the status of a call of proc, whose arguments are args one after the other.
func (v *v3Client) gets(t *testing.T, proc uint32, args ...[]byte) uint32 {
	t.Helper()
	st, _, err := v.call(durWithin(t), proc, slices.Concat(args...))
	if err != nil {
		t.Fatalf("NFSv3 procedure %d: %v", proc, err)
	}
	return st
}

// makes makes name in dir by proc, a MKDIR or a CREATE that finds none, and returns its handle.
func (v *v3Client) makes(t *testing.T, proc uint32, dir vfs.Handle, name string, a set3) vfs.Handle {
	t.Helper()
	args := entry3(dir, name)
	if proc == nfs3Create {
		args = append(args, xdrWords(nfs3Guarded)...)
	}
	st, r, err := v.call(durWithin(t), proc, append(args, a.sattr3()...))
	if err != nil || st != nfsOK || u32(t, r, "whether a handle follows") != 1 {
		t.Fatalf("NFSv3 procedure %d of %q: status %d, %v; want NFS3_OK and a handle", proc, name, st, err)
	}
	h, err := r.Opaque()
	if err != nil {
		t.Fatalf("the handle of %q: %v", name, err)
	}
	return h
}

// attrs is the fattr3 of fh.
func (v *v3Client) attrs(t *testing.T, fh vfs.Handle) []byte {
	t.Helper()
	st, r, err := v.call(durWithin(t), procGetattr, xdrOpaque(fh))
	if err != nil || st != nfsOK {
		t.Fatalf("GETATTR: status %d, %v; want NFS3_OK", st, err)
	}
	b, err := r.Fixed(fattr3W)
	if err != nil {
		t.Fatalf("GETATTR's attributes: %v", err)
	}
	return b
}

// opensNamed4 opens name in dir over NFSv4.1 to read and write it, cut to size if one is given,
// and returns the open's stateid.
func (n *crossNode) opensNamed4(t *testing.T, dir vfs.Handle, name string, size ...uint64) []byte {
	t.Helper()
	const accessAt = 8 // openCreate4's, which states no wish about a delegation
	op := openCreate4(n.nfs4.clientID, "cross", name, size...)
	binary.BigEndian.PutUint32(op[accessAt:], openShareBoth|openWantNone)
	st, r := n.nfs4.do(t, "OPEN", putFH(dir), op)
	if st != nfsOK {
		t.Fatalf("an NFSv4 OPEN of %q: status %d, want NFS4_OK", name, st)
	}
	open, _, _ := openResult(t, r, "OPEN")
	return open
}

// writes4 is the status of an NFSv4 WRITE of p at the start of fh through open.
func (n *crossNode) writes4(t *testing.T, fh vfs.Handle, open, p []byte) uint32 {
	t.Helper()
	var w nfswire.Writer
	w.Uint32(op4Write)
	w.Fixed(open)
	w.Uint64(0)
	w.Uint32(uint32(fileSync))
	w.Opaque(p)
	st, _ := n.nfs4.do(t, "WRITE", putFH(fh), w.Bytes())
	return st
}

// answers is the final reply to a request of cmd on o's tree, whatever its status.
func (o *smbOpen) answers(t *testing.T, cmd uint16, body []byte) smbFinal {
	t.Helper()
	return o.sends(t, cmd, 1, body).answered(t)
}

// gets is the body of the reply to a request of cmd on o's tree, which must succeed.
func (o *smbOpen) gets(t *testing.T, cmd uint16, body []byte) []byte {
	t.Helper()
	f := o.answers(t, cmd, body)
	if f.err != nil || f.status != smbOK {
		t.Fatalf("%s was answered %v, want STATUS_SUCCESS", smbCommand(cmd), f)
	}
	return f.body
}

// smbCreateBody is an smbOpenBody of path for access, by disposition and with options alone.
func smbCreateBody(path string, access, disposition, options uint32) []byte {
	le := binary.LittleEndian
	b := smbOpenBody(path)
	le.PutUint32(b[24:], access)
	le.PutUint32(b[36:], disposition)
	le.PutUint32(b[40:], options)
	return b
}

// opens is the open that o's session makes by body, a CREATE's.
func (o *smbOpen) opens(t *testing.T, body []byte) *smbOpen {
	t.Helper()
	return o.named(o.gets(t, smbCreate, body))
}

// ends closes o (MS-SMB2 2.2.15), which closes does before the first of sends alone.
func (o *smbOpen) ends(t *testing.T) {
	t.Helper()
	const size = 24
	o.gets(t, smbClose, append([]byte{size, 0, 0, 0, 0, 0, 0, 0}, o.id...))
}

// tells is the information class of o's file, of size bytes at most, by a QUERY_INFO (MS-SMB2
// 2.2.37).
func (o *smbOpen) tells(t *testing.T, class, size byte) []byte {
	t.Helper()
	const fixed, ofFile, infoAt = 40, 1, 8
	b := append([]byte{fixed + 1, 0, ofFile, class, size, 0, 0, 0}, make([]byte, 16)...)
	return o.gets(t, smbQueryInfo, append(append(b, o.id...), 0))[infoAt:]
}

// lists is the names of the directory at path in a listing by o's session (MS-SMB2 2.2.33), in
// order.
func (o *smbOpen) lists(t *testing.T, path string) []string {
	t.Helper()
	const fixed, room = 32, 4096
	le := binary.LittleEndian
	d := o.opens(t, smbCreateBody(path, smbReadOnly, smbExisting, smbDirectory))
	every := smbName("*")
	b := append([]byte{fixed + 1, 0, smbNamesInfo, 0, 0, 0, 0, 0}, d.id...)
	b = le.AppendUint16(le.AppendUint16(b, 64+fixed), uint16(len(every)))
	b = append(le.AppendUint32(b, room), every...)
	var names []string
	for {
		f := d.answers(t, smbQueryDirectory, b)
		if f.status == smbNoMoreFiles {
			break
		}
		if f.err != nil || f.status != smbOK {
			t.Fatalf("a listing of %s was answered %v, want STATUS_SUCCESS", path, f)
		}
		for _, e := range smbEntries(f.body) {
			if name := smbText(e[8:]); name != "." && name != ".." {
				names = append(names, name)
			}
		}
	}
	d.ends(t)
	slices.Sort(names)
	return names
}

// smbEntries is the entries of a reply's output, each naming where the next begins: a
// QUERY_DIRECTORY's or a CHANGE_NOTIFY's body (MS-SMB2 2.2.34, 2.2.36).
func smbEntries(body []byte) [][]byte {
	le := binary.LittleEndian
	b := body[le.Uint16(body[2:])-64:][:le.Uint32(body[4:])]
	entries := [][]byte{b}
	for next := le.Uint32(b); next != 0; next = le.Uint32(b) {
		b = b[next:]
		entries = append(entries, b)
	}
	return entries
}

// smbText is the text at the start of b, whose length comes before it.
func smbText(b []byte) string {
	le := binary.LittleEndian
	units := make([]uint16, le.Uint32(b)/2)
	for i := range units {
		units[i] = le.Uint16(b[4+2*i:])
	}
	return string(utf16.Decode(units))
}

// smbChange is what an SMB client is told of one change: its action (MS-FSCC 2.7.1) and its name.
type smbChange struct {
	action uint32
	name   string
}

// The actions of an smbChange.
const (
	smbAdded = iota + 1
	smbRemoved
	smbModified
	smbOldName
	smbNewName
)

// watches asks for the changes of o's directory, of any kind (MS-SMB2 2.2.35), and returns once
// the request waits for one.
func (o *smbOpen) watches(t *testing.T) *smbSent {
	t.Helper()
	const fixed, room, every = 32, 4096, 0xFFF
	le := binary.LittleEndian
	b := le.AppendUint32([]byte{fixed, 0, 0, 0}, room)
	b = le.AppendUint32(append(b, o.id...), every)
	s := o.sends(t, smbChangeNotify, 1, le.AppendUint32(b, 0))
	s.waits(t, "a directory with no change to tell of")
	return s
}

// swept is the final reply to s, a watch, with one sweep of open state after another until it
// comes: one that told of a change a moment ago keeps the next for the sweep.
func (n *crossNode) swept(t *testing.T, s *smbSent) smbFinal {
	t.Helper()
	for end := time.Now().Add(durBackstop); time.Now().Before(end); n.h.Clock().Advance(openstate.SweepEvery) {
		select {
		case f := <-s.final:
			return f
		case <-time.After(10 * time.Millisecond):
		}
	}
	t.Fatalf("a %s got no final reply in %v", s.name, durBackstop)
	return smbFinal{}
}

// "§8 notify", its steps over NFS: a watch over SMB is told of what NFS makes, renames and
// removes in the directory, by the names SMB lists them under, and of a file's data written
// through an open made by name; not of a name no listing shows, nor of a file changed by its
// handle alone (RFC 17 section 3.5). Once NFS removes the directory, or renames another over
// it, the request ends STATUS_DELETE_PENDING. Catches a change that reaches the watches of its
// own protocol alone, and a watch left on a directory that is gone.
func TestAnNFSChangeReachesAnSMBWatch(t *testing.T) {
	n := newCrossNode(t)
	v := n.nfs3
	dir := v.makes(t, nfs3Mkdir, n.root, "watched", set3{mode: 0o777})
	w := n.connect(t, 16).signedIn(t).on(t, n.sh).also(t, smbCreateBody("watched", smbReadOnly, smbExisting, smbDirectory))
	var file, sub vfs.Handle
	ok := func(st uint32) {
		t.Helper()
		if st != nfsOK {
			t.Fatalf("a step over NFS: status %d, want OK", st)
		}
	}
	for _, c := range []struct {
		what string
		does func()
		told []smbChange
	}{
		{"a CREATE", func() { file = v.makes(t, nfs3Create, dir, "a:b", set3{mode: 0o666}) },
			[]smbChange{{smbAdded, "a\uf022b"}}},
		{"a CREATE of a name SMB hides, and a MKDIR", func() {
			v.makes(t, nfs3Create, dir, "\xff", set3{mode: 0o666})
			sub = v.makes(t, nfs3Mkdir, dir, "sub", set3{mode: 0o777})
		}, []smbChange{{smbAdded, "sub"}}},
		{"a SETATTR and a WRITE of the file by its handle, and a SETATTR of the directory", func() {
			ok(v.gets(t, procSetattr, xdrOpaque(file), set3{mode: 0o664}.sattr3(), xdrWords(0)))
			ok(n.writes3(t, file, 0, []byte("by handle")))
			ok(v.gets(t, procSetattr, xdrOpaque(sub), set3{mode: 0o775}.sattr3(), xdrWords(0)))
		}, []smbChange{{smbModified, "sub"}}},
		{"a RENAME", func() { ok(v.gets(t, nfs3Rename, entry3(dir, "a:b"), entry3(dir, "c"))) },
			[]smbChange{{smbOldName, "a\uf022b"}, {smbNewName, "c"}}},
		{"a WRITE through an open made by name", func() {
			n.nfs4 = newPeer(t, nfsAt(t, n.h), "cross-late", false) // the sweeps ended the first one's lease
			open := n.opensNamed4(t, dir, "c")
			ok(n.writes4(t, file, open, []byte("by name")))
			n.closes4(t, file, open)
		}, []smbChange{{smbModified, "c"}}},
		{"a REMOVE", func() { ok(v.gets(t, nfs3Remove, entry3(dir, "c"))) }, []smbChange{{smbRemoved, "c"}}},
		{"an RMDIR", func() { ok(v.gets(t, nfs3Rmdir, entry3(dir, "sub"))) }, []smbChange{{smbRemoved, "sub"}}},
	} {
		s := w.watches(t)
		c.does()
		f := n.swept(t, s)
		if f.err != nil || f.status != smbOK {
			t.Fatalf("after %s the watch was answered %v, want STATUS_SUCCESS", c.what, f)
		}
		var told []smbChange
		for _, e := range smbEntries(f.body) {
			told = append(told, smbChange{binary.LittleEndian.Uint32(e[4:]), smbText(e[8:])})
		}
		if !slices.Equal(told, c.told) {
			t.Errorf("after %s the watch told of %+v, want %+v", c.what, told, c.told)
		}
	}

	v.makes(t, nfs3Mkdir, n.root, "other", set3{mode: 0o777})
	for name, gone := range map[string]func() uint32{
		"removed":  func() uint32 { return v.gets(t, nfs3Rmdir, entry3(n.root, "removed")) },
		"replaced": func() uint32 { return v.gets(t, nfs3Rename, entry3(n.root, "other"), entry3(n.root, "replaced")) },
	} {
		v.makes(t, nfs3Mkdir, n.root, name, set3{mode: 0o777})
		s := w.opens(t, smbCreateBody(name, smbReadOnly, smbExisting, smbDirectory)).watches(t)
		ok(gone())
		if f := n.swept(t, s); f.err != nil || f.status != smbDeletePending {
			t.Errorf("the watch of a directory %s over NFS was answered %v, want STATUS_DELETE_PENDING", name, f)
		}
	}
}

// "§12.3 names", its steps over NFS, on a share of each rule: a name NFS makes with a character
// SMB reserves is listed and opened in its private-use spelling, one SMB cannot spell is not
// listed, and one SMB makes with that spelling is, over NFS, the character itself on a posix
// share and the spelling on a windows one. Catches a name mapped by one adapter alone, or twice.
func TestANameIsReadAsEachProtocolSpellsIt(t *testing.T) {
	n := newCrossNode(t)
	windows := opened(t, n.h, putShares(t, n.h, storeA, []entity.Share{{Name: "windows", Names: entity.NamesWindows}})[0])
	caughtUp(t, n.h)
	for _, c := range []struct {
		share  entity.Share
		made   []string // over NFS
		listed []string // over SMB, in order
		notUTF uint32   // what a CREATE over NFS of a name that is not UTF-8 is answered
		over   string   // the name over NFS of the file SMB makes as "x" and U+F025
	}{
		{n.sh, []string{"a:b", "CON"}, []string{"CON", "a\uf022b"}, nfsOK, "x?"},
		{windows, []string{"a:b"}, []string{"a\uf022b"}, nfs3ErrInval, "x\uf025"},
	} {
		t.Run(c.share.Name, func(t *testing.T) {
			dir := n.nfs3.makes(t, nfs3Mkdir, entity.NewHandle(c.share.ID, c.share.Root), "names", set3{mode: 0o777})
			for _, name := range c.made {
				n.nfs3.makes(t, nfs3Create, dir, name, set3{mode: 0o666})
			}
			if st := n.nfs3.gets(t, nfs3Create, entry3(dir, "\xff"), xdrWords(nfs3Guarded), set3{mode: 0o666}.sattr3()); st != c.notUTF {
				t.Errorf("a CREATE over NFS of a name that is not UTF-8: status %d, want %d", st, c.notUTF)
			}
			o := n.connect(t, 16).signedIn(t).on(t, c.share)
			if got := o.lists(t, "names"); !slices.Equal(got, c.listed) {
				t.Errorf("SMB lists %+q, want %+q", got, c.listed)
			}
			for _, name := range c.listed {
				if f := o.answers(t, smbCreate, smbOpenBody(`names\`+name)); f.err != nil || f.status != smbOK {
					t.Errorf("an open of %+q as SMB lists it was answered %v, want STATUS_SUCCESS", name, f)
				}
			}
			o.opens(t, smbCreateBody("names\\x\uf025", smbReadAndWrite, smbNew, smbNoDirectory))
			if st := n.nfs3.gets(t, nfs3Lookup, entry3(dir, c.over)); st != nfsOK {
				t.Errorf("a LOOKUP of %+q, which SMB made: status %d, want NFS3_OK", c.over, st)
			}
		})
	}
}

// "§12.4 symlink targets", its links made over NFS: SMB reads a relative one relative, and an
// absolute one not, both by '\', and is stopped at either by a CREATE below it. Catches a
// target shown as NFS stores it, and every one marked the same.
func TestALinkMadeOverNFSIsReadOverSMB(t *testing.T) {
	n := newCrossNode(t)
	o := n.connect(t, 16).signedIn(t).on(t, n.sh)
	for _, c := range []struct {
		name, target, shown string
		relative            uint32 // SYMLINK_FLAG_RELATIVE
	}{
		{"near", "../a/b", `..\a\b`, 1},
		{"far", "/srv/x", `\srv\x`, 0},
	} {
		if st := n.nfs3.gets(t, nfs3Symlink, entry3(n.root, c.name), set3{mode: 0o777}.sattr3(), xdrOpaque([]byte(c.target))); st != nfsOK {
			t.Fatalf("a SYMLINK to %s: status %d, want NFS3_OK", c.target, st)
		}
		link := o.opens(t, smbCreateBody(c.name, smbReadOnly, smbExisting, smbLinkItself))
		b := smbOutput(link.gets(t, smbIoctl, smbControlBody(link.id, smbReparsePoint, nil)))
		le := binary.LittleEndian // MS-FSCC 2.1.2.4: the substitute name's place and the flags, past the head
		at, size, flags := int(le.Uint16(b[8:])), int(le.Uint16(b[10:])), le.Uint32(b[16:])
		shown := smbText(append(le.AppendUint32(nil, uint32(size)), b[20+at:][:size]...))
		if shown != c.shown || flags != c.relative {
			t.Errorf("a link to %s reads %s with the flags %#x over SMB, want %s and %#x", c.target, shown, flags, c.shown, c.relative)
		}
		if f := o.answers(t, smbCreate, smbOpenBody(c.name+`\below`)); f.err != nil || f.status != smbStoppedOnSymlink {
			t.Errorf("an open below a link to %s was answered %v, want STATUS_STOPPED_ON_SYMLINK", c.target, f)
		}
	}
}

// "§13 rename", its open over NFS: a directory whose file NFSv4 opened by its name keeps its own
// over SMB until that open ends; an open made by the file's handle, which has no directory, does
// not hold it (RFC 14 section 9.5), and goes on once it is renamed. Catches opens counted for
// SMB's own alone, and an open lost with the directory's name.
func TestAnOpenOverNFSKeepsItsDirectorysNameOverSMB(t *testing.T) {
	n := newCrossNode(t)
	top := n.nfs3.makes(t, nfs3Mkdir, n.root, "top", set3{mode: 0o777})
	dir := n.nfs3.makes(t, nfs3Mkdir, top, "from", set3{mode: 0o777})
	file := n.nfs3.makes(t, nfs3Create, dir, "file", set3{mode: 0o666})
	d := n.connect(t, 16).signedIn(t).on(t, n.sh).also(t, smbCreateBody(`top\from`, smbReadAndDelete, smbExisting, smbDirectory))
	has := func(from, to uint32) {
		t.Helper()
		for name, want := range map[string]uint32{"from": from, "to": to} {
			if st := n.nfs3.gets(t, nfs3Lookup, entry3(top, name)); st != want {
				t.Errorf("a LOOKUP of %s: status %d, want %d", name, st, want)
			}
		}
	}

	named := n.opensNamed4(t, dir, "file")
	if f := d.renames(t, `top\to`); f.err != nil || f.status != smbAccessDenied {
		t.Fatalf("a rename of a directory whose file NFS has open was answered %v, want STATUS_ACCESS_DENIED", f)
	}
	has(nfsOK, nfs3ErrNoEnt)
	n.closes4(t, file, named)

	st, open := n.opens4(t, file, openShareWrite, 0)
	if st != nfsOK {
		t.Fatalf("an NFSv4 OPEN by handle: status %d, want NFS4_OK", st)
	}
	if f := d.renames(t, `top\to`); f.err != nil || f.status != smbOK {
		t.Fatalf("a rename of the directory once that open ended was answered %v, want STATUS_SUCCESS", f)
	}
	has(nfs3ErrNoEnt, nfsOK)
	if st := n.writes4(t, file, open, []byte("still open")); st != nfsOK {
		t.Errorf("a WRITE through the open once its directory was renamed: status %d, want NFS4_OK", st)
	}
}

// renames asks that o's file take the path to in its share, which must be free (MS-FSCC
// 2.4.42.2).
func (o *smbOpen) renames(t *testing.T, to string) smbFinal {
	t.Helper()
	name := smbName(to)
	info := binary.LittleEndian.AppendUint32(make([]byte, 16), uint32(len(name)))
	return o.answers(t, smbSetInfo, smbSetInfoBody(o.id, smbRenameInfo, append(info, name...)))
}

// Section 18's rows on one file's attributes, each its steps over both protocols.
func TestAnAttributeIsTheSameFileOverBoth(t *testing.T) {
	n := newCrossNode(t)
	le, be := binary.LittleEndian, binary.BigEndian
	dir := n.nfs3.makes(t, nfs3Mkdir, n.root, "d", set3{mode: 0o777})
	s := n.connect(t, 16).signedIn(t).on(t, n.sh)

	// "§9.3 timestamps": an open that set its four times to -1 leaves the file's modification time
	// as it writes, but not the time NFS tells changes by, and another open moves both. Catches a
	// suspension that hides a write from NFS, and one kept for the file.
	t.Run("times", func(t *testing.T) {
		f := n.nfs3.makes(t, nfs3Create, dir, "times", set3{mode: 0o666})
		o, other := s.opens(t, smbOpenBody(`d\times`)), s.opens(t, smbOpenBody(`d\times`))
		o.gets(t, smbSetInfo, smbSetInfoBody(o.id, smbBasicInfo, append(bytes.Repeat([]byte{0xFF}, 32), make([]byte, 8)...)))
		for _, c := range []struct {
			what  string
			by    *smbOpen
			moves bool // the modification time
		}{{"the open that set them to -1", o, false}, {"another open", other, true}} {
			before := n.nfs3.attrs(t, f)
			n.h.Clock().Advance(time.Second)
			if r := c.by.writes(t, 0, []byte("x"), true).answered(t); r.err != nil || r.status != smbOK {
				t.Fatalf("a WRITE through %s was answered %v, want STATUS_SUCCESS", c.what, r)
			}
			after := n.nfs3.attrs(t, f)
			moved := func(at int) bool { return be.Uint64(after[at:]) > be.Uint64(before[at:]) }
			if m, ch := moved(fattr3MtimeAt), moved(fattr3CtimeAt); m != c.moves || !ch {
				t.Errorf("a WRITE through %s moved mtime %v and ctime %v over NFS, want %v and true", c.what, m, ch, c.moves)
			}
		}
	})

	// "§9.3 allocation": an allocation set far past the end of a file adds nothing to its size, or
	// to the space NFS says it uses. Catches a reservation told that nothing keeps.
	t.Run("allocation", func(t *testing.T) {
		f := n.nfs3.makes(t, nfs3Create, dir, "allocated", set3{mode: 0o666})
		if st := n.writes3(t, f, 0, make([]byte, 10_000)); st != nfsOK {
			t.Fatalf("a WRITE over NFS: status %d, want NFS3_OK", st)
		}
		before := n.nfs3.attrs(t, f)
		o := s.opens(t, smbOpenBody(`d\allocated`))
		o.gets(t, smbSetInfo, smbSetInfoBody(o.id, smbAllocationInfo, le.AppendUint64(nil, 1<<30)))
		after := n.nfs3.attrs(t, f)
		for what, at := range map[string]int{"size": fattr3SizeAt, "used": fattr3UsedAt} {
			if was, is := be.Uint64(before[at:]), be.Uint64(after[at:]); was == 0 || is != was {
				t.Errorf("%s over NFS is %d bytes after an allocation of 1 GiB over SMB, want %d as before", what, is, was)
			}
		}
	})

	// "§9.1 file ids": none of the forms SMB tells a file's id in holds 8 bytes of the FileID in
	// its NFSv3 handle. Catches the store's own id on the wire.
	t.Run("ids", func(t *testing.T) {
		f := n.nfs3.makes(t, nfs3Create, dir, "ids", set3{mode: 0o666})
		_, id, err := f.Parse()
		if err != nil {
			t.Fatalf("the handle: %v", err)
		}
		created := s.gets(t, smbCreate, smbAsking(smbOpenBody(`d\ids`), 0, smbContext{name: "QFid"}))
		o := s.named(created)
		for form, b := range map[string][]byte{
			"QFid":                    smbAnswered(created, "QFid"),
			"FileInternalInformation": o.tells(t, smbInternalInfo, 8),
			"FileIdInformation":       o.tells(t, smbIDInfo, 24),
			"FSCTL_GET_OBJECT_ID":     smbOutput(o.gets(t, smbIoctl, smbControlBody(o.id, smbObjectID, nil))),
		} {
			if bytes.Count(b, []byte{0}) == len(b) {
				t.Errorf("%s tells no id: %x", form, b)
			}
			for i := range len(id) - 7 {
				if bytes.Contains(b, id[i:i+8]) {
					t.Errorf("%s holds bytes %d to %d of the FileID %x: %x", form, i, i+7, id, b)
				}
			}
		}
	})

	// "§16.3 attributes at a create": a hidden file that an NFSv4 OPEN cuts to nothing stays
	// hidden. Catches an attribute lost to a client that does not know of it.
	t.Run("hidden", func(t *testing.T) {
		body := smbCreateBody(`d\hidden`, smbReadAndWrite, smbNew, smbNoDirectory)
		le.PutUint32(body[28:], smbHidden)
		o := s.opens(t, body)
		if r := o.writes(t, 0, []byte("hidden"), true).answered(t); r.err != nil || r.status != smbOK {
			t.Fatalf("a WRITE was answered %v, want STATUS_SUCCESS", r)
		}
		n.opensNamed4(t, dir, "hidden", 0)
		if size := le.Uint64(o.tells(t, smbStandardInfo, 24)[8:]); size != 0 {
			t.Errorf("the file has %d bytes after an NFSv4 OPEN of size 0, want none", size)
		}
		if a := le.Uint32(o.tells(t, smbBasicInfo, 40)[32:]); a&smbHidden == 0 {
			t.Errorf("the file's attributes are %#x after an NFSv4 OPEN of size 0, want it hidden", a)
		}
	})
}

// "§6.1 times through an open" and "§6.1 delete through the parent", over both protocols: a
// member of a directory's group, not the owner of its files, sets a file's times through an SMB
// open, and not over NFS, whose owner alone may; and renames and removes them where the
// directory lets the group write, over each, and where it does not over neither. Catches NFS's
// rule on times relaxed with SMB's, and a DELETE judged on the file alone.
func TestAMemberActsOnAnothersFile(t *testing.T) {
	const memberUID, ownerUID, gid, past = 60010, 60011, 60020, 1_600_000_000 // smbUser's uid first
	n := newCrossNode(t)
	st := n.h.Store()
	uid := func(v int) entity.ProtocolID {
		return entity.ProtocolID{Scheme: entity.SchemeUID, Value: strconv.Itoa(v)}
	}
	alice := entity.User{Principal: entity.NewUser(), Name: "alice", IDs: entity.ProtocolIDs{uid(ownerUID)}}
	staff := entity.Group{Principal: entity.NewGroup(), Name: "staff", IDs: entity.ProtocolIDs{{Scheme: entity.SchemeGID, Value: strconv.Itoa(gid)}}}
	bob, err := st.Principals().ByProtocolID(t.Context(), uid(memberUID))
	if err != nil {
		t.Fatalf("find %s: %v", smbUser, err)
	}
	if _, err := st.ControlPlane().PutUser(t.Context(), alice, 0, entity.Alloc{RID: true}); err != nil {
		t.Fatalf("write alice: %v", err)
	}
	if _, err := st.ControlPlane().PutGroup(t.Context(), staff, 0, entity.Alloc{RID: true}); err != nil {
		t.Fatalf("write the group: %v", err)
	}
	for _, m := range []entity.Principal{alice.Principal, bob} {
		if err := st.ControlPlane().AddMember(t.Context(), entity.Membership{Group: staff.Principal, Member: m}); err != nil {
			t.Fatalf("add %v to the group: %v", m, err)
		}
	}
	owner, member := n.v3(t), n.v3(t)
	owner.cred, member.cred = nfsclient.AuthSys(ownerUID, gid), nfsclient.AuthSys(memberUID, gid)
	s := n.connect(t, 16).signedIn(t).on(t, n.sh)

	t.Run("times", func(t *testing.T) {
		dir := n.nfs3.makes(t, nfs3Mkdir, n.root, "reports", set3{mode: 0o2775, uid: ownerUID, gid: gid})
		f := owner.makes(t, nfs3Create, dir, "report", set3{mode: 0o664})
		const second, epoch = 10_000_000, 11_644_473_600 // a FILETIME's, from 1601
		info := make([]byte, 40)
		binary.LittleEndian.PutUint64(info[16:], (past+epoch)*second) // LastWriteTime
		o := s.opens(t, smbOpenBody(`reports\report`))
		o.gets(t, smbSetInfo, smbSetInfoBody(o.id, smbBasicInfo, info))
		if got := binary.BigEndian.Uint32(n.nfs3.attrs(t, f)[fattr3MtimeAt:]); got != past {
			t.Errorf("mtime over NFS is %d, want %d as a member set it over SMB", got, past)
		}
		for _, c := range []struct {
			who  string
			by   *v3Client
			want uint32
		}{{"a member", member, nfs3ErrPerm}, {"the owner", owner, nfsOK}} {
			if st := c.by.gets(t, procSetattr, xdrOpaque(f), set3{mtime: past - 1}.sattr3(), xdrWords(0)); st != c.want {
				t.Errorf("a SETATTR over NFS of the time by %s: status %d, want %d", c.who, st, c.want)
			}
		}
	})

	for _, c := range []struct {
		dir  string
		mode uint32
		smb  uint32 // what a member's rename or removal is answered over SMB
		nfs  uint32 // and over NFS
		left []string
	}{
		{"writable", 0o775, smbOK, nfsOK, []string{"nfs-new", "smb-new"}},
		{"readable", 0o755, smbAccessDenied, nfs3ErrAcces, []string{"nfs", "nfs-old", "smb", "smb-old"}},
	} {
		t.Run(c.dir, func(t *testing.T) {
			dir := n.nfs3.makes(t, nfs3Mkdir, n.root, c.dir, set3{mode: c.mode, uid: ownerUID, gid: gid})
			for _, name := range []string{"nfs", "nfs-old", "smb", "smb-old"} {
				owner.makes(t, nfs3Create, dir, name, set3{mode: 0o644})
			}
			for name, options := range map[string]uint32{"smb": smbDeleteOnClose, "smb-old": 0} {
				f := s.answers(t, smbCreate, smbCreateBody(c.dir+`\`+name, smbReadAndDelete, smbExisting, smbNoDirectory|options))
				if f.err != nil || f.status != c.smb {
					t.Fatalf("a member's open of %s for DELETE was answered %v, want %s", name, f, smbStatus(c.smb))
				}
				if f.status != smbOK {
					continue
				}
				o := s.named(f.body)
				if options == 0 {
					if r := o.renames(t, c.dir+`\smb-new`); r.err != nil || r.status != smbOK {
						t.Errorf("a member's rename over SMB was answered %v, want STATUS_SUCCESS", r)
					}
				}
				o.ends(t)
			}
			if st := member.gets(t, nfs3Rename, entry3(dir, "nfs-old"), entry3(dir, "nfs-new")); st != c.nfs {
				t.Errorf("a member's RENAME over NFS: status %d, want %d", st, c.nfs)
			}
			if st := member.gets(t, nfs3Remove, entry3(dir, "nfs")); st != c.nfs {
				t.Errorf("a member's REMOVE over NFS: status %d, want %d", st, c.nfs)
			}
			if got := s.lists(t, c.dir); !slices.Equal(got, c.left) {
				t.Errorf("the directory holds %q, want %q", got, c.left)
			}
		})
	}
}
