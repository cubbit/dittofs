package nfswire

import (
	"context"
	"fmt"
)

// The NFSv3 procedures the scripts send (RFC 1813 section 3), and MOUNT's
// version 3, through which a script reaches the export's root handle.
const (
	nfsV3   = 3
	mountV3 = 3

	proc3GetAttr     = 1
	proc3SetAttr     = 2
	proc3Lookup      = 3
	proc3Access      = 4
	proc3ReadLink    = 5
	proc3Read        = 6
	proc3Write       = 7
	proc3Create      = 8
	proc3Mkdir       = 9
	proc3Symlink     = 10
	proc3Remove      = 12
	proc3Rmdir       = 13
	proc3Rename      = 14
	proc3Link        = 15
	proc3ReadDir     = 16
	proc3ReadDirPlus = 17
	proc3FSStat      = 18
	proc3FSInfo      = 19
	proc3PathConf    = 20
	proc3Commit      = 21
)

// NFS3_OK and MNT3_OK, the one status a script reads before it chases a
// value out of a reply (RFC 1813 sections 2.6 and 5.1.5); every other status
// is the diff's to compare.
const (
	nfs3OK = 0
	mnt3OK = 0
)

// createhow3's modes (RFC 1813 section 3.3.8), stable_how's levels (section
// 3.3.7) and time_how's DONT_CHANGE (section 2.6).
const (
	createUnchecked = 0
	createGuarded   = 1
	createExclusive = 2

	stableUnstable = 0
	stableDataSync = 1
	stableFileSync = 2

	timeDontChange = 0
)

// The modes the scripts give what they create: fixed, so both servers'
// attributes start alike, and the owner's rights cover every later call.
const (
	modeDir  = 0o755
	modeFile = 0o644
)

// fattr3's layout (RFC 1813 section 2.6): type, mode, nlink, uid and gid,
// size and used, rdev's two words, fsid and fileid, then atime, mtime and
// ctime, each an nfstime3 of seconds and nanoseconds. fattr3Ctime is where
// ctime starts, for a guarded SETATTR.
const (
	nfstime3Len = 2 * lenWord
	fattr3Ctime = 5*lenWord + 2*xdrHyper + 2*lenWord + 2*xdrHyper + 2*nfstime3Len
	fattr3Len   = fattr3Ctime + nfstime3Len
)

// The verifiers the scripts send: cookieverf3, createverf3 and writeverf3
// are each eight opaque bytes (RFC 1813 section 2.5).
const verfLen = 8

// access3's bits (RFC 1813 section 3.3.4), every one of them asked:
// READ, LOOKUP, MODIFY, EXTEND, DELETE and EXECUTE.
const accessAll = 0x3f

// mountRoot is MNT of the export, answering the root handle of the share
// every NFSv3 script runs in (RFC 1813 section 5.2.1: mountres3's status,
// then the fhandle3).
func mountRoot(ctx context.Context, s *session) ([]byte, error) {
	var w Writer
	w.String(exportPath)
	body, err := s.call(ctx, "mount-mnt", progMount, mountV3, procMnt, w.Bytes())
	if err != nil {
		return nil, err
	}
	r := NewReader(body)
	if err := okStatus(r, "mount-mnt", mnt3OK); err != nil {
		return nil, err
	}

	return readOpaque(r, "mount-mnt")
}

// v3 sends one NFSv3 call and answers its status and a reader past it.
func v3(ctx context.Context, s *session, name string, proc uint32, args []byte) (*Reader, uint32, error) {
	body, err := s.call(ctx, name, progNFS, nfsV3, proc, args)
	if err != nil {
		return nil, 0, err
	}
	r := NewReader(body)
	status, err := r.Uint32()
	if err != nil {
		return nil, 0, fmt.Errorf("nfswire: %s: the status: %w", name, err)
	}

	return r, status, nil
}

// v3OK is v3 for a step the script goes on from: any status but NFS3_OK
// stops the run, naming the step.
func v3OK(ctx context.Context, s *session, name string, proc uint32, args []byte) (*Reader, error) {
	r, status, err := v3(ctx, s, name, proc, args)
	if err != nil {
		return nil, err
	}
	if status != nfs3OK {
		return nil, fmt.Errorf("nfswire: %s answered status %d, want NFS3_OK", name, status)
	}

	return r, nil
}

// okStatus reads a status and refuses any but ok, naming the step.
func okStatus(r *Reader, name string, ok uint32) error {
	status, err := r.Uint32()
	if err != nil {
		return fmt.Errorf("nfswire: %s: the status: %w", name, err)
	}
	if status != ok {
		return fmt.Errorf("nfswire: %s answered status %d, want %d", name, status, ok)
	}

	return nil
}

// readOpaque reads a variable-length opaque, naming the step on a short one.
func readOpaque(r *Reader, name string) ([]byte, error) {
	b, err := r.Opaque()
	if err != nil {
		return nil, fmt.Errorf("nfswire: %s: %w", name, err)
	}

	return b, nil
}

// postOpFH reads a post_op_fh3 (RFC 1813 section 2.6) that must hold a
// handle, as a successful CREATE, MKDIR or SYMLINK's does on both servers.
func postOpFH(r *Reader, name string) ([]byte, error) {
	follows, err := r.Uint32()
	if err != nil {
		return nil, fmt.Errorf("nfswire: %s: the handle's flag: %w", name, err)
	}
	if follows == 0 {
		return nil, fmt.Errorf("nfswire: %s answered no handle", name)
	}

	return readOpaque(r, name)
}

// skipPostOpAttr reads past a post_op_attr (RFC 1813 section 2.6).
func skipPostOpAttr(r *Reader, name string) error {
	follows, err := r.Uint32()
	if err != nil {
		return fmt.Errorf("nfswire: %s: the attributes' flag: %w", name, err)
	}
	if follows == 0 {
		return nil
	}
	if _, err := r.Fixed(fattr3Len); err != nil {
		return fmt.Errorf("nfswire: %s: the attributes: %w", name, err)
	}

	return nil
}

// diropargs writes diropargs3 (RFC 1813 section 2.6): a directory and a name.
func diropargs(w *Writer, dir []byte, name string) {
	w.Opaque(dir)
	w.String(name)
}

// sattrMode writes a sattr3 that sets mode alone (RFC 1813 section 2.6).
func sattrMode(w *Writer, mode uint32) {
	w.Uint32(1)
	w.Uint32(mode)
	sattrRest(w)
}

// sattrRest writes a sattr3's fields after the mode, none of them set: uid,
// gid and size unset, both times DONT_CHANGE.
func sattrRest(w *Writer) {
	for range 3 {
		w.Uint32(0)
	}
	w.Uint32(timeDontChange)
	w.Uint32(timeDontChange)
}

// mkdir3 sends MKDIR of name in dir and answers the new directory's handle.
func mkdir3(ctx context.Context, s *session, step string, dir []byte, name string) ([]byte, error) {
	var w Writer
	diropargs(&w, dir, name)
	sattrMode(&w, modeDir)
	r, err := v3OK(ctx, s, step, proc3Mkdir, w.Bytes())
	if err != nil {
		return nil, err
	}

	return postOpFH(r, step)
}

// create3 sends an UNCHECKED CREATE of name in dir, mode modeFile, and
// answers the file's handle.
func create3(ctx context.Context, s *session, step string, dir []byte, name string) ([]byte, error) {
	r, err := v3OK(ctx, s, step, proc3Create, createArgs(dir, name, createUnchecked))
	if err != nil {
		return nil, err
	}

	return postOpFH(r, step)
}

// createArgs is CREATE3args (RFC 1813 section 3.3.8) of name in dir under
// how: UNCHECKED and GUARDED carry a sattr3, EXCLUSIVE a createverf3.
func createArgs(dir []byte, name string, how uint32) []byte {
	var w Writer
	diropargs(&w, dir, name)
	w.Uint32(how)
	if how == createExclusive {
		w.Fixed([]byte("nfswire!")[:verfLen])
	} else {
		sattrMode(&w, modeFile)
	}

	return w.Bytes()
}

// fhArgs is the arguments of a call that takes one handle alone: GETATTR,
// READLINK, FSSTAT, FSINFO and PATHCONF.
func fhArgs(fh []byte) []byte {
	var w Writer
	w.Opaque(fh)

	return w.Bytes()
}

// v3Names is the names area: LOOKUP, CREATE in each mode, MKDIR, SYMLINK,
// READLINK, LINK, REMOVE, RMDIR and RENAME, with the statuses the area
// answers: NOENT, EXIST, NOTDIR and NOTEMPTY (RFC 1813 sections 3.3.3 to
// 3.3.15). It works in a directory of its own under the export.
var v3Names = script{
	name:  "v3-names",
	areas: []string{"names", "errors"},
	labels: []string{
		"MNT (1)", "MKDIR (9)", "LOOKUP (3)", "CREATE (8)", "SYMLINK (10)", "READLINK (5)",
		"LINK (15)", "RENAME (14)", "REMOVE (12)", "RMDIR (13)", "OK (0)",
	},
	run: runV3Names,
}

var _ = register(v3Names)

// runV3Names sends the v3-names script over s.
func runV3Names(ctx context.Context, s *session) error {
	root, err := mountRoot(ctx, s)
	if err != nil {
		return err
	}
	d, err := mkdir3(ctx, s, "mkdir", root, "v3-names")
	if err != nil {
		return err
	}

	// A status the area answers, NOENT, before anything exists.
	var w Writer
	diropargs(&w, d, "absent")
	if _, _, err := v3(ctx, s, "lookup-noent", proc3Lookup, w.Bytes()); err != nil {
		return err
	}

	// CREATE in each mode, then GUARDED over the name it made: EXIST.
	u, err := create3(ctx, s, "create-unchecked", d, "u")
	if err != nil {
		return err
	}
	for _, c := range []struct {
		step, name string
		how        uint32
	}{
		{"create-guarded", "g", createGuarded},
		{"create-exclusive", "x", createExclusive},
		{"create-guarded-exist", "g", createGuarded},
	} {
		if _, _, err := v3(ctx, s, c.step, proc3Create, createArgs(d, c.name, c.how)); err != nil {
			return err
		}
	}

	w = Writer{}
	diropargs(&w, d, "u")
	if _, err := v3OK(ctx, s, "lookup", proc3Lookup, w.Bytes()); err != nil {
		return err
	}

	// A name looked up in a file: NOTDIR.
	w = Writer{}
	diropargs(&w, u, "y")
	if _, _, err := v3(ctx, s, "lookup-notdir", proc3Lookup, w.Bytes()); err != nil {
		return err
	}

	// SYMLINK (RFC 1813 section 3.3.10: diropargs3, then symlinkdata3's
	// sattr3 and path) and READLINK of it.
	w = Writer{}
	diropargs(&w, d, "l")
	sattrMode(&w, modeFile)
	w.String("u")
	r, err := v3OK(ctx, s, "symlink", proc3Symlink, w.Bytes())
	if err != nil {
		return err
	}
	l, err := postOpFH(r, "symlink")
	if err != nil {
		return err
	}
	if _, err := v3OK(ctx, s, "readlink", proc3ReadLink, fhArgs(l)); err != nil {
		return err
	}

	// LINK (section 3.3.15: the file, then the new name's diropargs3).
	w = Writer{}
	w.Opaque(u)
	diropargs(&w, d, "h")
	if _, err := v3OK(ctx, s, "link", proc3Link, w.Bytes()); err != nil {
		return err
	}

	// A directory with a file in it: RMDIR answers NOTEMPTY.
	sub, err := mkdir3(ctx, s, "mkdir-sub", d, "sub")
	if err != nil {
		return err
	}
	if _, err := create3(ctx, s, "create-in-sub", sub, "f"); err != nil {
		return err
	}
	w = Writer{}
	diropargs(&w, d, "sub")
	if _, _, err := v3(ctx, s, "rmdir-notempty", proc3Rmdir, w.Bytes()); err != nil {
		return err
	}

	// RENAME (section 3.3.14: from's diropargs3, then to's).
	w = Writer{}
	diropargs(&w, d, "h")
	diropargs(&w, d, "r")
	if _, err := v3OK(ctx, s, "rename", proc3Rename, w.Bytes()); err != nil {
		return err
	}

	for _, rm := range []struct {
		step string
		dir  []byte
		name string
		proc uint32
	}{
		{"remove", d, "r", proc3Remove},
		{"remove-in-sub", sub, "f", proc3Remove},
		{"rmdir", d, "sub", proc3Rmdir},
	} {
		w = Writer{}
		diropargs(&w, rm.dir, rm.name)
		if _, err := v3OK(ctx, s, rm.step, rm.proc, w.Bytes()); err != nil {
			return err
		}
	}

	return nil
}

// v3Attrs is the attribute and information area: GETATTR, SETATTR with and
// without a guard, ACCESS, FSSTAT, FSINFO and PATHCONF (RFC 1813 sections
// 3.3.1, 3.3.2, 3.3.4 and 3.3.18 to 3.3.20). The guard is sent twice: with
// the ctime GETATTR answered, which matches, and with a ctime of zero, which
// no file has: NFS3ERR_NOT_SYNC.
var v3Attrs = script{
	name:  "v3-attrs",
	areas: []string{"attributes", "information"},
	labels: []string{
		"MNT (1)", "MKDIR (9)", "CREATE (8)", "GETATTR (1)", "SETATTR (2)", "ACCESS (4)",
		"FSSTAT (18)", "FSINFO (19)", "PATHCONF (20)", "OK (0)",
	},
	run: runV3Attrs,
}

var _ = register(v3Attrs)

// runV3Attrs sends the v3-attrs script over s.
func runV3Attrs(ctx context.Context, s *session) error {
	root, err := mountRoot(ctx, s)
	if err != nil {
		return err
	}
	d, err := mkdir3(ctx, s, "mkdir", root, "v3-attrs")
	if err != nil {
		return err
	}
	f, err := create3(ctx, s, "create", d, "f")
	if err != nil {
		return err
	}

	// SETATTR3args (section 3.3.2): the object, a sattr3, then sattrguard3,
	// whose check flag is followed by a ctime when set.
	setattr := func(step string, mode uint32, guard []byte) error {
		var w Writer
		w.Opaque(f)
		sattrMode(&w, mode)
		if guard == nil {
			w.Uint32(0)
		} else {
			w.Uint32(1)
			w.Fixed(guard)
		}
		_, _, err := v3(ctx, s, step, proc3SetAttr, w.Bytes())

		return err
	}
	if err := setattr("setattr", 0o600, nil); err != nil {
		return err
	}
	r, err := v3OK(ctx, s, "getattr", proc3GetAttr, fhArgs(f))
	if err != nil {
		return err
	}
	attrs, err := r.Fixed(fattr3Len)
	if err != nil {
		return fmt.Errorf("nfswire: getattr: the attributes: %w", err)
	}
	ctime := append([]byte(nil), attrs[fattr3Ctime:fattr3Len]...)
	if err := setattr("setattr-guard", 0o640, ctime); err != nil {
		return err
	}
	if err := setattr("setattr-guard-stale", modeFile, make([]byte, nfstime3Len)); err != nil {
		return err
	}

	var w Writer
	w.Opaque(f)
	w.Uint32(accessAll)
	if _, err := v3OK(ctx, s, "access", proc3Access, w.Bytes()); err != nil {
		return err
	}
	for _, info := range []struct {
		step string
		proc uint32
	}{
		{"fsstat", proc3FSStat},
		{"fsinfo", proc3FSInfo},
		{"pathconf", proc3PathConf},
	} {
		if _, err := v3OK(ctx, s, info.step, info.proc, fhArgs(root)); err != nil {
			return err
		}
	}

	return nil
}

// ioChunk is the bytes each of v3-io's WRITEs carries; the three land side
// by side, so the READ after them reads all three.
const ioChunk = 8

// v3IO is the data area: WRITE at each stability, COMMIT of the whole file,
// and READ of what the writes left (RFC 1813 sections 3.3.6, 3.3.7 and
// 3.3.21).
var v3IO = script{
	name:  "v3-io",
	areas: []string{"io"},
	labels: []string{
		"MNT (1)", "MKDIR (9)", "CREATE (8)", "WRITE (7)", "COMMIT (21)", "READ (6)", "OK (0)",
	},
	run: runV3IO,
}

var _ = register(v3IO)

// runV3IO sends the v3-io script over s.
func runV3IO(ctx context.Context, s *session) error {
	root, err := mountRoot(ctx, s)
	if err != nil {
		return err
	}
	d, err := mkdir3(ctx, s, "mkdir", root, "v3-io")
	if err != nil {
		return err
	}
	f, err := create3(ctx, s, "create", d, "f")
	if err != nil {
		return err
	}

	// WRITE3args (section 3.3.7): file, offset, count, stable, data.
	for i, wr := range []struct {
		step   string
		stable uint32
		data   string
	}{
		{"write-unstable", stableUnstable, "unstable"},
		{"write-data-sync", stableDataSync, "datasync"},
		{"write-file-sync", stableFileSync, "filesync"},
	} {
		var w Writer
		w.Opaque(f)
		w.Uint64(uint64(i * ioChunk))
		w.Uint32(ioChunk)
		w.Uint32(wr.stable)
		w.Opaque([]byte(wr.data)[:ioChunk])
		if _, err := v3OK(ctx, s, wr.step, proc3Write, w.Bytes()); err != nil {
			return err
		}
	}

	// COMMIT3args (section 3.3.21): file, offset, count; a count of 0
	// commits from offset to the end.
	var w Writer
	w.Opaque(f)
	w.Uint64(0)
	w.Uint32(0)
	if _, err := v3OK(ctx, s, "commit", proc3Commit, w.Bytes()); err != nil {
		return err
	}

	// READ3args (section 3.3.6): file, offset, count; the count asks past
	// the end, so the reply carries eof.
	w = Writer{}
	w.Opaque(f)
	w.Uint64(0)
	w.Uint32(4 * ioChunk)
	if _, err := v3OK(ctx, s, "read", proc3Read, w.Bytes()); err != nil {
		return err
	}

	return nil
}

// READDIR3resok's and READDIRPLUS3resok's bytes but their entries' (RFC 1813
// sections 3.3.16 and 3.3.17): the directory's post_op_attr, present, the
// cookie verifier, the list's closing value_follows and eof. Each entry adds
// entry3Fixed and its padded name; READDIRPLUS's entryplus3 also a
// post_op_attr, present, and a post_op_fh3 holding a handle.
const (
	readdir3Fixed   = lenWord + fattr3Len + verfLen + lenWord + lenWord
	entry3Fixed     = lenWord + xdrHyper + lenWord + xdrHyper // value_follows, fileid, name's length, cookie
	entryPlus3Fixed = entry3Fixed + lenWord + fattr3Len + lenWord + lenWord
	readdirAll      = 4 * 1024 // a count every listing here fits in
)

// v3ReadDir is the listing area at its buffer edges: READDIR and
// READDIRPLUS whole, at the count that fits the first entry, ".", one
// byte less, and from the first entry's cookie with a cookie verifier the
// server never gave (RFC 1813 sections 3.3.16 and 3.3.17). The entry is "."
// because both servers list it first, and its handle in READDIRPLUS is the
// directory's own, whose length the script holds.
var v3ReadDir = script{
	name:  "v3-readdir",
	areas: []string{"listing"},
	labels: []string{
		"MNT (1)", "MKDIR (9)", "CREATE (8)", "READDIR (16)", "READDIRPLUS (17)", "OK (0)",
	},
	run: runV3ReadDir,
}

var _ = register(v3ReadDir)

// runV3ReadDir sends the v3-readdir script over s.
func runV3ReadDir(ctx context.Context, s *session) error {
	root, err := mountRoot(ctx, s)
	if err != nil {
		return err
	}
	d, err := mkdir3(ctx, s, "mkdir", root, "v3-readdir")
	if err != nil {
		return err
	}
	for _, name := range []string{"a", "b", "c"} {
		if _, err := create3(ctx, s, "create-"+name, d, name); err != nil {
			return err
		}
	}

	dot := padToUnit(len("."))
	one := readdir3Fixed + entry3Fixed + dot
	onePlus := readdir3Fixed + entryPlus3Fixed + dot + padToUnit(len(d))

	// READDIR3args (section 3.3.16): dir, cookie, cookieverf, count.
	readdir := func(step string, cookie uint64, verf []byte, count int) (*Reader, uint32, error) {
		var w Writer
		w.Opaque(d)
		w.Uint64(cookie)
		w.Fixed(verf)
		w.Uint32(uint32(count))

		return v3(ctx, s, step, proc3ReadDir, w.Bytes())
	}
	// READDIRPLUS3args (section 3.3.17): dir, cookie, cookieverf,
	// dircount, maxcount; dircount is maxcount, so maxcount is the bound.
	readdirplus := func(step string, cookie uint64, verf []byte, count int) (*Reader, uint32, error) {
		var w Writer
		w.Opaque(d)
		w.Uint64(cookie)
		w.Fixed(verf)
		w.Uint32(uint32(count))
		w.Uint32(uint32(count))

		return v3(ctx, s, step, proc3ReadDirPlus, w.Bytes())
	}

	for _, list := range []struct {
		name string
		send func(string, uint64, []byte, int) (*Reader, uint32, error)
		one  int
	}{
		{"readdir", readdir, one},
		{"readdirplus", readdirplus, onePlus},
	} {
		r, status, err := list.send(list.name, 0, make([]byte, verfLen), readdirAll)
		if err != nil {
			return err
		}
		if status != nfs3OK {
			return fmt.Errorf("nfswire: %s answered status %d, want NFS3_OK", list.name, status)
		}
		verf, cookie, err := firstEntry(r, list.name)
		if err != nil {
			return err
		}
		if _, _, err := list.send(list.name+"-one", 0, make([]byte, verfLen), list.one); err != nil {
			return err
		}
		if _, _, err := list.send(list.name+"-toosmall", 0, make([]byte, verfLen), list.one-1); err != nil {
			return err
		}
		for i := range verf {
			verf[i] = ^verf[i]
		}
		if _, _, err := list.send(list.name+"-bad-verf", cookie, verf, readdirAll); err != nil {
			return err
		}
	}

	return nil
}

// firstEntry reads a READDIR or READDIRPLUS success past its status as far
// as its first entry's cookie, answering a copy of the cookie verifier and
// that cookie: both entry shapes start fileid, name, cookie.
func firstEntry(r *Reader, name string) ([]byte, uint64, error) {
	if err := skipPostOpAttr(r, name); err != nil {
		return nil, 0, err
	}
	verf, err := r.Fixed(verfLen)
	if err != nil {
		return nil, 0, fmt.Errorf("nfswire: %s: the cookie verifier: %w", name, err)
	}
	follows, err := r.Uint32()
	if err != nil || follows == 0 {
		return nil, 0, fmt.Errorf("nfswire: %s listed no entry (%v)", name, err)
	}
	if _, err := r.Uint64(); err != nil {
		return nil, 0, fmt.Errorf("nfswire: %s: the fileid: %w", name, err)
	}
	if _, err := readOpaque(r, name); err != nil {
		return nil, 0, err
	}
	cookie, err := r.Uint64()
	if err != nil {
		return nil, 0, fmt.Errorf("nfswire: %s: the cookie: %w", name, err)
	}

	return append([]byte(nil), verf...), cookie, nil
}
