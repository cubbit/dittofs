package ops

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest/memory"
)

// The statuses a path is refused with, written from MS-ERREF 2.3, not from
// wire.
const (
	statusObjectNameInvalid   core.Status = 0xC0000033
	statusObjectNameNotFound  core.Status = 0xC0000034
	statusObjectPathNotFound  core.Status = 0xC000003A
	statusObjectPathSyntaxBad core.Status = 0xC000003B
	statusStoppedOnSymlink    core.Status = 0x8000002D
)

// maxName is the bound the tests judge a name by, as a share reports it.
const maxName = 255

// commandCreate is CREATE's code, written from MS-SMB2 2.2.1.2, not from wire.
const commandCreate = 0x0005

// statusOf is the status the error table answers a CREATE's err with, 0 for
// none.
func statusOf(err error) core.Status {
	if err == nil {
		return 0
	}
	s, _, _, _ := errorTable().Map(err, &core.Op{Code: commandCreate}, 0)
	return s
}

// spell is p's parts joined by |, a stream after its file's name and a colon.
func spell(p smbPath) string {
	s := string(bytes.Join(append(p.dirs[:len(p.dirs):len(p.dirs)], p.name), []byte("|")))
	if len(p.stream) != 0 {
		s += ":" + string(p.stream)
	}
	return s
}

// Each form of a path, as a CREATE's and as a rename's target, on a posix
// share, whose names are mapped: 0 is a path served, naming what want spells.
func TestPathForms(t *testing.T) {
	const (
		served  core.Status = 0
		invalid             = statusObjectNameInvalid
		param               = statusInvalidParameter
		syntax              = statusObjectPathSyntaxBad
		refused             = statusNotSupported
	)
	for _, c := range []struct {
		path           string
		create, rename core.Status
		want           string
	}{
		{"", served, param, ""},
		{"f", served, served, "f"},
		{`a\b\f`, served, served, "a|b|f"},
		{"b:s", served, refused, "b:s"},
		{`a\b:s`, served, refused, "a|b:s"},
		{"b:s:$DATA", served, refused, "b:s"},
		{"b:s:$dAtA", served, refused, "b:s"},
		{"b:CON", served, refused, "b:CON"},
		{"b::$DATA", served, served, "b"},
		{"b::$data", served, served, "b"},
		{`a\b::$DATA`, served, served, "a|b"},

		{`\`, param, param, ""},
		{`\dir`, param, param, ""},
		{`\..`, param, param, ""},
		{`\\a*`, param, param, ""},
		{":", invalid, refused, ""},
		{":s", invalid, refused, ""},
		{"::$DATA", invalid, refused, ""},
		{`:s\..`, invalid, refused, ""},
		{"b:s:$X", invalid, invalid, ""},
		{"b:s:$INDEX_ALLOCATION", invalid, invalid, ""},
		{"b::$X", invalid, invalid, ""},
		{"b:s:$DATA:", invalid, invalid, ""},
		{"b:s:$DATA:$DATA", invalid, invalid, ""},
		{"b:", invalid, invalid, ""},
		{"b::", invalid, invalid, ""},
		{"b:s:", invalid, invalid, ""},
		{`b:\f`, invalid, invalid, ""},
		{`b:s\f`, invalid, invalid, ""},
		{`b::$DATA\f`, invalid, invalid, ""},
		{`dir\`, invalid, invalid, ""},
		{`dir\\f`, invalid, invalid, ""},
		{`dir\:s`, invalid, invalid, ""},

		{"..", syntax, invalid, ""},
		{`..\..`, syntax, invalid, ""},
		{`..\f`, syntax, invalid, ""},
		{".", invalid, invalid, ""},
		{`.\f`, invalid, invalid, ""},
		{`a\.\f`, invalid, invalid, ""},
		{`a\..\f`, invalid, invalid, ""},
		{`a\.`, invalid, invalid, ""},
		{`a\..`, invalid, invalid, ""},
		{"..:s", invalid, invalid, ""},
		{"\uf029\uf029", invalid, invalid, ""}, // ".." once mapped back
		{"a\\\uf029\uf029\\f", invalid, invalid, ""},

		// The names SMB cannot carry, in a directory's, a file's and a
		// stream's place.
		{"\xed\xa0\x80", invalid, invalid, ""}, // an unpaired surrogate, as the codec writes it
		{"\xed\xa0\x80\\f", invalid, invalid, ""},
		{"b:\xed\xa0\x80", invalid, invalid, ""},
		{"a*b", invalid, invalid, ""},
		{`a*b\f`, invalid, invalid, ""},
		{"a:s*t", invalid, invalid, ""},
		{"a/b", invalid, invalid, ""},
		{strings.Repeat("n", maxName+1), invalid, invalid, ""},
		{"a:" + strings.Repeat("s", maxName+1), invalid, invalid, ""},
		{"CON", invalid, invalid, ""},
		{"CON:s", invalid, invalid, ""},
		{`CON\f`, served, served, "CON|f"}, // a directory NFS made is walked through
		{"a\uf021b", served, served, "a*b"},
		{"a\uf022s", served, served, "a:s"}, // a mapped colon starts no stream
		{"a\uf026b\\f", served, served, `a\b|f`},
	} {
		p, form := parsePath(c.path, vfs.NamesPOSIX, maxName, true)
		if got := statusOf(form.create()); got != c.create {
			t.Errorf("a CREATE of %q is answered %#x, want %#x", c.path, uint32(got), uint32(c.create))
		}
		if got := statusOf(form.rename()); got != c.rename {
			t.Errorf("a rename to %q is answered %#x, want %#x", c.path, uint32(got), uint32(c.rename))
		}
		if got := spell(p); got != c.want {
			t.Errorf("%q names %q, want %q", c.path, got, c.want)
		}
	}
}

// A request that makes no file may name one a device is named as, which NFS
// can have made; a file's own data is told from the name alone, which may be a
// directory's; a windows share's names are passed as sent.
func TestPathNamesByRequestAndShare(t *testing.T) {
	if p, form := parsePath("CON", vfs.NamesPOSIX, maxName, false); form != pathFile || spell(p) != "CON" {
		t.Errorf("an open of CON is form %d naming %q, want a file's, %d, naming CON", form, spell(p), pathFile)
	}
	if p, form := parsePath("b::$DATA", vfs.NamesPOSIX, maxName, false); form != pathData || spell(p) != "b" {
		t.Errorf("b::$DATA is form %d naming %q, want a file's own data, %d, naming b", form, spell(p), pathData)
	}
	const sent = "a\uf022b"
	if p, form := parsePath(sent, vfs.NamesWindows, maxName, true); form != pathFile || spell(p) != sent {
		t.Errorf("%q on a windows share is form %d naming %q, want a file's, %d, naming it as sent", sent, form, spell(p), pathFile)
	}
}

// smbCall is the administrator's call on a session of a client connected to
// s, with SMB's capabilities, so it may open files.
func smbCall(t *testing.T, s *memory.Service) vfs.Call {
	t.Helper()
	info := vfs.ClientInfo{Name: []byte("pc")}
	// The kinds are read by name, as an adapter's test names no store type.
	if err := errors.Join(info.Protocol.UnmarshalText([]byte("smb")), info.Recovery.UnmarshalText([]byte("reconnect"))); err != nil {
		t.Fatal(err)
	}
	c := s.Admin()
	c.Caps, c.Session = vfs.SMBCaps, vfs.SessionRef{ID: 1}
	id, _, err := s.Connect(t.Context(), c, info, &vfstest.Callbacks{})
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	c.Client = id
	return c
}

// A path is walked from the tree's root to the directory and the last name an
// open takes, so a missing directory and a missing file are told apart, and
// the empty path is the root by its handle. A file on the way is a directory
// not found, and so is a symlink for a rename, while a CREATE is told the
// target of the first one met.
func TestPathResolves(t *testing.T) {
	s := memory.New(t)
	maker, c := s.Admin(), smbCall(t, s) // an SMB call holds no privilege, which the root's mode asks of a create
	h := &Handlers{VFS: s}
	root := s.Store.Root
	mk := func(dir vfs.Handle, name string, args vfs.CreateArgs) vfs.Handle {
		t.Helper()
		r, err := s.Create(t.Context(), maker, dir, []byte(name), args)
		if err != nil {
			t.Fatal(err)
		}
		return r.Handle
	}
	mode := vfs.Attrs{}.WithMode(0o755)
	dir := vfs.CreateArgs{Kind: vfs.CreateDir, Attrs: mode}
	a := mk(root, "a", dir)
	b := mk(a, "b", dir)
	f := mk(b, "f*", vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: mode})
	mk(a, "up", vfs.CreateArgs{Kind: vfs.CreateSymlink, Target: []byte("../a/b")})
	mk(b, "abs", vfs.CreateArgs{Kind: vfs.CreateSymlink, Target: []byte("/srv/x")})

	open := func(path string) (vfs.OpenResult, error) {
		t.Helper()
		p, form := parsePath(path, vfs.NamesPOSIX, maxName, false)
		if err := form.create(); err != nil {
			t.Fatalf("a CREATE of %q is refused: %v", path, err)
		}
		at, err := h.resolve(t.Context(), c, root, p, true)
		if err != nil {
			return vfs.OpenResult{}, err
		}
		return s.Open(t.Context(), c, vfs.OpenRequest{Dir: at.dir, Name: at.name, H: at.h, Stream: at.stream, Disposition: vfs.OpenExisting, Access: vfs.ReadAttributes})
	}
	for path, want := range map[string]vfs.Handle{"": root, "a": a, `a\b`: b, "a\\b\\f\uf021": f} {
		if r, err := open(path); err != nil || !bytes.Equal(r.Ref.Handle, want) {
			t.Errorf("an open of %q: %v, handle %x; want %x", path, err, r.Ref.Handle, want)
		}
	}
	for _, path := range []string{`none\f`, `a\none\f`, `a\none\none\f`, "a\\b\\f\uf021\\x", "a\\b\\f\uf021\\x\\y"} {
		if _, err := open(path); statusOf(err) != statusObjectPathNotFound {
			t.Errorf("an open of %q, whose directory is missing or a file: %v, want STATUS_OBJECT_PATH_NOT_FOUND", path, err)
		}
	}
	for _, path := range []string{"none", `a\none`, `a\b\none`} {
		if _, err := open(path); statusOf(err) != statusObjectNameNotFound {
			t.Errorf("an open of %q, whose last name is missing: %v, answered %#x, want STATUS_OBJECT_NAME_NOT_FOUND", path, err, uint32(statusOf(err)))
		}
	}
	for path, target := range map[string]string{`a\up\f`: "../a/b", `a\up\b\f`: "../a/b", `a\b\abs\f`: "/srv/x"} {
		_, err := open(path)
		link, ok := errors.AsType[*symlinkError](err)
		if !ok || string(link.target) != target || statusOf(err) != statusStoppedOnSymlink {
			t.Errorf("an open of %q: %#v, answered %#x; want STATUS_STOPPED_ON_SYMLINK with the target %q", path, err, uint32(statusOf(err)), target)
		}
		p, _ := parsePath(path, vfs.NamesPOSIX, maxName, true)
		if _, err := h.resolve(t.Context(), c, root, p, false); statusOf(err) != statusObjectPathNotFound {
			t.Errorf("a rename to %q, through a symlink: %v, want STATUS_OBJECT_PATH_NOT_FOUND", path, err)
		}
	}
}

// The walk keeps the stream it was given and the error the service answered, and
// a directory removed after it was found is a missing one, unless its whole share
// was, which the root's staleness tells.
func TestPathWalkKeeps(t *testing.T) {
	s := memory.New(t)
	c := smbCall(t, s)
	r, err := s.Create(t.Context(), s.Admin(), s.Store.Root, []byte("a"), vfs.CreateArgs{Kind: vfs.CreateDir, Attrs: vfs.Attrs{}.WithMode(0o755)})
	if err != nil {
		t.Fatal(err)
	}
	f := vfstest.Faults(s)
	h := &Handlers{VFS: f}
	walk := func(path string) (pathTarget, error) {
		p, _ := parsePath(path, vfs.NamesPOSIX, maxName, true)
		return h.resolve(t.Context(), c, s.Store.Root, p, true)
	}
	if at, err := walk(`a\b:s`); err != nil || !bytes.Equal(at.dir, r.Handle) || string(at.name) != "b" || string(at.stream) != "s" {
		t.Errorf(`a\b:s is %q with the stream %q in %x, %v; want b with s in %x`, at.name, at.stream, at.dir, err, r.Handle)
	}
	f.Fail(vfs.OpLookup, vfs.ErrAccess)
	if _, err := walk(`a\b`); !errors.Is(err, vfs.ErrAccess) {
		t.Errorf("a walk refused access answers %v, want ErrAccess", err)
	}
	f.Fail(vfs.OpLookup, vfs.ErrStale)
	if _, err := walk(`a\b`); !errors.Is(err, vfs.ErrStale) {
		t.Errorf("a walk from a stale root answers %v, want ErrStale", err)
	}
	f.Hold(vfs.OpLookup).Release() // the first name's Lookup reaches the store
	f.Fail(vfs.OpLookup, vfs.ErrStale)
	if _, err := walk(`a\x\b`); statusOf(err) != statusObjectPathNotFound {
		t.Errorf("a walk whose directory is removed under it answers %v, want STATUS_OBJECT_PATH_NOT_FOUND", err)
	}
	f.Hold(vfs.OpLookup).Release()
	f.Fail(vfs.OpLookup, vfs.ErrStale)
	f.Fail(vfs.OpGetAttr, vfs.ErrStale)
	if _, err := walk(`a\x\b`); !errors.Is(err, vfs.ErrStale) {
		t.Errorf("a walk whose share is removed under it answers %v, want ErrStale", err)
	}
}

// Whatever a client sends, a path served has one component for each part
// between backslashes, and none that Lookup would resolve or no share
// stores. On a windows share, whose names are stored as sent, none holds a
// separator.
func FuzzPath(f *testing.F) {
	for _, seed := range []string{"", `a\b:s:$DATA`, "b::$data", `\a`, ":s", `..\a`, `a\..\b`, `a\.`, `a\\b`, `a\`, "a:s:$X", "a:", "\uf029\uf029", "a\uf022b\\c\uf026", "\xed\xa0\x80", "CON", "a/b"} {
		f.Add(seed, true)
		f.Add(seed, false)
	}
	f.Fuzz(func(t *testing.T, sent string, naming bool) {
		for _, rule := range []vfs.NameRule{vfs.NamesPOSIX, vfs.NamesWindows} {
			p, form := parsePath(sent, rule, maxName, naming)
			if form.create() != nil || form == pathRoot {
				if len(p.dirs) != 0 || p.name != nil || p.stream != nil {
					t.Errorf("%v: %q, of form %d, names %q, want nothing", rule, sent, form, spell(p))
				}
				if (sent == "") != (form == pathRoot) {
					t.Errorf("%v: %q is of form %d; the empty path alone is the root", rule, sent, form)
				}
				continue
			}
			if got, want := len(p.dirs), strings.Count(sent, `\`); got != want {
				t.Errorf("%v: %q has %d directories, want %d", rule, sent, got, want)
			}
			if (len(p.stream) != 0) != (form == pathStream) {
				t.Errorf("%v: %q is of form %d with the stream %q", rule, sent, form, p.stream)
			}
			names := append(p.dirs[:len(p.dirs):len(p.dirs)], p.name)
			if form == pathStream {
				names = append(names, p.stream)
			}
			for _, n := range names {
				if s := string(n); s == "" || s == "." || s == ".." || len(s) > maxName || strings.ContainsAny(s, "/\x00") {
					t.Errorf("%v: %q holds the component %q, which names no file", rule, sent, s)
				}
				if rule == vfs.NamesWindows && bytes.ContainsAny(n, `\:`) {
					t.Errorf("%v: %q holds the component %q, with a separator in it", rule, sent, n)
				}
			}
		}
	})
}
