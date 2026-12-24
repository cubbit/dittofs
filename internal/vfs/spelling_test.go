package vfs

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// dirs makes a new directory in the share's root each time it is called.
func (n *names) dirs(t *testing.T) func() vfs.Handle {
	made := 0
	return func() vfs.Handle {
		t.Helper()
		made++
		return n.create(t, n.admin, n.fs.Root, fmt.Sprintf("dir%d", made), vfs.CreateDir).Handle
	}
}

// On a windows-rule share each reserved character, and each space and dot at
// the end, of a name an NFS client gives is stored and listed as its
// private-use code point (RFC 22 Appendix B). Both spellings find the one
// entry, and neither is created beside the other.
func TestAnNFSNameIsStoredInItsPrivateUseSpelling(t *testing.T) {
	n := newFoldNames(t)
	ctx := t.Context()
	nfs, smb, dir := n.admin, n.smbClient(t, "pc", n.fs.Admin.Principal), n.dirs(t)
	stored := map[string]string{
		`a"b`: "a\uf020b", "a*b": "a\uf021b", "a:b": "a\uf022b", "a<b": "a\uf023b",
		"a>b": "a\uf024b", "a?b": "a\uf025b", `a\b`: "a\uf026b", "a|b": "a\uf027b",
		"a ": "a\uf028", "a.": "a\uf029", "a..": "a\uf029\uf029", "a. .": "a\uf029\uf028\uf029",
		"...": "\uf029\uf029\uf029", "Q3: é?.": "Q3\uf022 é\uf025\uf029",
		" .a b.c": " .a b.c", "Straße.docx": "Straße.docx",
	}
	for c := rune(0x01); c <= 0x1F; c++ {
		stored["a"+string(c)] = "a" + string(0xF000+c)
	}
	for name, want := range stored {
		d := dir()
		made := n.create(t, nfs, d, name, vfs.CreateRegular)
		if got := n.list(t, nfs, d, 0, 0); !slices.Equal(got, []string{want}) {
			t.Errorf("a create of %q lists %q, want %q", name, got, want)
		}
		for _, given := range []string{name, want} {
			if h, _, err := n.Lookup(ctx, nfs, d, []byte(given)); err != nil || !bytes.Equal(h, made.Handle) {
				t.Errorf("a lookup of %q after a create of %q: %v, want the file created", given, name, err)
			}
			if _, err := n.Create(ctx, nfs, d, []byte(given), vfs.CreateArgs{Kind: vfs.CreateRegular}); !errors.Is(err, vfs.ErrExist) {
				t.Errorf("a create of %q beside %q: %v, want ErrExist", given, name, err)
			}
		}
		if _, err := n.Open(ctx, smb, byName(d, want, vfs.CreateNew, entity.ReadData)); !errors.Is(err, vfs.ErrExist) {
			t.Errorf("an SMB create of %q beside %q: %v, want ErrExist", want, name, err)
		}
	}
}

// What a windows-rule share refuses a name from an NFS and an SMB client: a
// device's from both, before any spelling; "." and "..", never spelled; one
// not UTF-8; a reserved character from SMB alone; and one longer as stored
// than the share allows. A private-use character given is stored as itself.
func TestTheNamesAWindowsShareRefuses(t *testing.T) {
	n := newFoldNames(t)
	ctx := t.Context()
	nfs, smb, dir := n.admin, n.smbClient(t, "pc", n.fs.Admin.Principal), n.dirs(t)
	invalid := vfs.ErrInvalid
	for _, c := range []struct {
		name     string
		nfs, smb error
	}{
		{"CON", invalid, invalid}, {"CON.", invalid, invalid}, {"con. .", invalid, invalid}, {"CON .txt", invalid, invalid},
		{"CONIN$", invalid, invalid}, {"LPT¹", invalid, invalid}, {"conın$", nil, nil},
		{".", invalid, invalid}, {"..", invalid, invalid}, {"\xff", invalid, invalid}, {"\xc3:", invalid, invalid},
		{"a:b", nil, invalid}, {"a\x01", nil, invalid}, {"a ", nil, invalid}, {"a..", nil, invalid},
		{"\uf001", nil, nil}, {"\uf022", nil, nil}, {"\uf07f", nil, nil},
		{strings.Repeat("x", 252) + ":", nil, invalid}, {strings.Repeat("x", 254) + ":", vfs.ErrNameTooLong, invalid},
	} {
		d := dir()
		_, err := n.Create(ctx, nfs, d, []byte(c.name), vfs.CreateArgs{Kind: vfs.CreateRegular})
		if !errors.Is(err, c.nfs) {
			t.Errorf("an NFS create of %q: %v, want %v", c.name, err, c.nfs)
		}
		if got := len(n.list(t, nfs, d, 0, 0)); (got == 1) != (c.nfs == nil) {
			t.Errorf("an NFS create of %q left %d entries", c.name, got)
		}
		d = dir()
		if _, err := n.Open(ctx, smb, byName(d, c.name, vfs.CreateNew, entity.ReadData)); !errors.Is(err, c.smb) {
			t.Errorf("an SMB create of %q: %v, want %v", c.name, err, c.smb)
		}
		if c.smb == nil {
			if got := n.list(t, nfs, d, 0, 0); !slices.Equal(got, []string{c.name}) {
				t.Errorf("an SMB create of %q lists %q", c.name, got)
			}
		}
	}

	d := dir()
	f := n.create(t, nfs, d, "f", vfs.CreateRegular)
	if h, _, err := n.Lookup(ctx, nfs, d, []byte("..")); err != nil || !bytes.Equal(h, n.fs.Root) {
		t.Errorf(`an NFS lookup of "..": %v, want the parent`, err)
	}
	for _, name := range []string{".", "..", "CON."} {
		if _, err := n.Link(ctx, nfs, d, []byte(name), f.Handle); !errors.Is(err, invalid) {
			t.Errorf("an NFS link named %q: %v, want ErrInvalid", name, err)
		}
		if _, err := n.Rename(ctx, nfs, vfs.Target{H: d}, []byte("f"), d, []byte(name), false); !errors.Is(err, invalid) {
			t.Errorf("an NFS rename to %q: %v, want ErrInvalid", name, err)
		}
	}
	if got := n.list(t, nfs, d, 0, 0); !slices.Equal(got, []string{"f"}) {
		t.Errorf("after the refused names: %q, want f alone", got)
	}
}

// A posix-rule share stores every name it accepts as given.
func TestAPosixShareSpellsNoName(t *testing.T) {
	n := newNames(t)
	var want []string
	for _, name := range []string{"a:b", "a..", "a ", "a\x01", "CON", "\xff"} {
		n.create(t, n.admin, n.fs.Root, name, vfs.CreateRegular)
		want = append(want, name)
	}
	if got := n.list(t, n.admin, n.fs.Root, 0, 0); !slices.Equal(slices.Sorted(slices.Values(got)), slices.Sorted(slices.Values(want))) {
		t.Errorf("listed %q, want %q", got, want)
	}
}

// Every operation an NFS client gives a reserved character to, its MNT's
// lookups included, reaches the entry stored in its spelling, and open state
// holds that spelling too: a delete on close asked before such a rename still
// removes the file.
func TestEveryOperationReachesASpelledName(t *testing.T) {
	n := newFoldNames(t)
	ctx := t.Context()
	nfs, dir := n.admin, n.dirs(t)
	d := dir()
	at := vfs.Target{H: d}
	listed := func(after string, want ...string) {
		t.Helper()
		if got := n.list(t, nfs, d, 0, 0); !slices.Equal(slices.Sorted(slices.Values(got)), want) {
			t.Fatalf("after %s: %q, want %q", after, got, want)
		}
	}
	n.user(t, "alice", "1000", n.share, entity.AccessAdmin)
	v4 := n.nfs41(t, "a-host", 1000, 1)
	req := byName(d, "a:", vfs.CreateNew, entity.ReadData)
	req.Owner = vfs.LockOwner{Client: v4.Client, Name: []byte("oo")}
	r, err := n.Open(ctx, v4, req)
	n.must(t, err)
	listed("an open creating a:", "a\uf022")
	req.Disposition = vfs.OpenExisting
	if again, err := n.Open(ctx, v4, req); err != nil || again.File.ID != r.File.ID {
		t.Errorf("an open of a: %v, want the file created", err)
	}
	_, err = n.Link(ctx, nfs, d, []byte("b?"), r.Ref.Handle)
	n.must(t, err)
	listed("a link b?", "a\uf022", "b\uf025")
	_, err = n.Rename(ctx, nfs, at, []byte("b?"), d, []byte("c."), false)
	n.must(t, err)
	listed("a rename of b? to c.", "a\uf022", "c\uf029")
	_, err = n.Unlink(ctx, nfs, at, []byte("c."))
	n.must(t, err)
	listed("an unlink of c.", "a\uf022")
	e := n.create(t, nfs, d, "e ", vfs.CreateDir)
	mnt := nfs
	mnt.Caps = vfs.MountCaps
	if h, _, err := n.Lookup(ctx, mnt, d, []byte("e ")); err != nil || !bytes.Equal(h, e.Handle) {
		t.Errorf("MNT's lookup of e and a space: %x, %v; want the directory created, %x", h, err, e.Handle)
	}
	_, err = n.Rmdir(ctx, nfs, at, []byte("e "))
	n.must(t, err)
	listed("an rmdir of e and a space", "a\uf022")

	d = dir()
	smb := n.smbClient(t, "pc", n.fs.Admin.Principal)
	doc := byName(d, "f", vfs.CreateNew, entity.ReadData|entity.Delete)
	doc.DeleteOnClose = true
	o, err := n.Open(ctx, smb, doc)
	n.must(t, err)
	_, err = n.Rename(ctx, nfs, vfs.Target{H: d}, []byte("f"), d, []byte("g:"), false)
	n.must(t, err)
	listed("an NFS rename of f to g:", "g\uf022")
	_, err = n.Close(ctx, smb, o.Ref, vfs.Seqs{})
	n.must(t, err)
	listed("the close that deletes it")
}

// A name with nothing to spell is judged and answered without a copy. It is
// longer than the 32 bytes the compiler converts on the stack, so a copy
// allocates.
func TestAllocsOfAnOrdinaryName(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector allocates on every call")
	}
	a := &admitted{share: entity.Share{Names: entity.NamesWindows, Fold: entity.FoldUpcase}}
	c := vfs.Call{Caps: vfs.NFSv3Caps}
	name := []byte("quarterly report, second draft, reviewed.docx")
	var err error
	if n := testing.AllocsPerRun(100, func() {
		err = entity.ValidateName(a.spelled(c, name), a.share.Names, a.share.Fold, 255)
	}); n != 0 || err != nil {
		t.Errorf("a name with nothing to spell: %v allocations, %v; want none", n, err)
	}
}
