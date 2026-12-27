package openstate

import (
	"errors"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
)

// checkIO asks CheckIO for I/O, where only its refusal matters.
func (f *fixture) checkIO(who Caller, file FileKey, o OpenRef, r ByteRange, want entity.AccessMask) error {
	_, err := f.Checks().CheckIO(ctx, who, file, o, r, want)
	return err
}

// A reconnect that matches its open but for the name is ErrInvalid under a
// lease alone, for an open that is not delete on close; one by another
// principal is ErrAccess where nothing else refuses it; and any other mismatch
// is ErrNoReclaim, whoever asks and whatever name is given. Each refusal leaves
// the open to the right reconnect. Catches the name or the principal judged
// first, a name compared byte for byte or always folded, an empty name taken
// for none, and an oplock's or a delete on close open's name compared.
func TestAReconnectIsRefusedForWhatDiffers(t *testing.T) {
	leased := OpenRequest{Access: rd, Lease: LeaseKey{1}, Want: rh}
	deleted := OpenRequest{Access: rd | entity.Delete, Lease: LeaseKey{1}, Want: rh, DeleteOnClose: true}
	oplocked := OpenRequest{Access: rd, Want: rwh}
	for what, c := range map[string]struct {
		open     OpenRequest
		name     []byte
		fold     entity.FoldRule
		stranger bool
		create   byte
		want     error
	}{
		"no name":                          {open: leased},
		"the file's name":                  {open: leased, name: []byte("Résumé.txt")},
		"its name in another case, folded": {open: leased, name: []byte("RÉSUMÉ.TXT"), fold: entity.FoldUpcase},
		"its name in another case":         {open: leased, name: []byte("RÉSUMÉ.TXT"), fold: entity.FoldIdentity, want: ErrInvalid},
		"another name":                     {open: leased, name: []byte("other"), fold: entity.FoldUpcase, want: ErrInvalid},
		"an empty name":                    {open: leased, name: []byte{}, want: ErrInvalid},
		"another name for an oplock's":     {open: oplocked, name: []byte("other")},
		"another name, delete on close":    {open: deleted, name: []byte("other")},

		"another principal":                                  {open: leased, name: []byte("Résumé.txt"), stranger: true, want: ErrAccess},
		"another principal, of an oplock's":                  {open: oplocked, stranger: true, want: ErrAccess},
		"another principal and name":                         {open: leased, name: []byte("other"), stranger: true, want: ErrInvalid},
		"another principal and create ID":                    {open: leased, name: []byte("Résumé.txt"), stranger: true, create: 2, want: ErrNoReclaim},
		"another name and create ID":                         {open: leased, name: []byte("other"), create: 2, want: ErrNoReclaim},
		"another principal, name and create ID":              {open: leased, name: []byte("other"), stranger: true, create: 2, want: ErrNoReclaim},
		"another principal and create ID, delete on close":   {open: deleted, stranger: true, create: 2, want: ErrNoReclaim},
		"another principal and another name, not on a lease": {open: oplocked, name: []byte("other"), stranger: true, want: ErrAccess},
	} {
		t.Run(what, func(t *testing.T) {
			f := newFixture(t)
			a := f.caller(t, smb("pc-a"))
			file, r := f.fileIn(t, "Résumé.txt")
			c.open.Via, c.open.Name = r.Via, r.Name
			o, g := f.grantOpen(t, a, file, keep(c.open, entity.DurabilityDurable, s1, time.Minute, 1))
			if g == nil {
				t.Fatal("no grant offered with the open")
			}
			f.disconnect(t, a, s1)
			who, m := a, ReconnectMatch{Share: file.Share, Create: [16]byte{1}, Lease: c.open.Lease, Name: c.name, Fold: c.fold}
			if c.stranger {
				who.Principal = entity.NewUser()
			}
			if c.create != 0 {
				m.Create = [16]byte{c.create}
			}
			switch _, err := f.reconnect(who, o, m, s2); {
			case !errors.Is(err, c.want):
				t.Errorf("the reconnect: %v, want %v", err, c.want)
			case err == nil:
				return
			}
			right := ReconnectMatch{Share: file.Share, Create: [16]byte{1}, Lease: c.open.Lease, Name: r.Name}
			if back, err := f.reconnect(a, o, right, s3); err != nil || back.Open.ID != o.ID || back.Open.Session != s3 {
				t.Errorf("the right reconnect after it: %+v, %v; want the open on its session", back.Open, err)
			}
		})
	}
}

// A persistent open's reconnect names the file as a rename left it, and any
// name at all once its entry was removed, before a restart and after one.
// Catches a rightful client refused on every retry, and a name kept that the
// file no longer has.
func TestAReconnectNamesTheFileAsItIsNow(t *testing.T) {
	for _, removed := range []bool{false, true} {
		t.Run(map[bool]string{false: "renamed", true: "removed"}[removed], func(t *testing.T) {
			f := newFixture(t)
			a := f.caller(t, smbMachine("pc-a"))
			file, r := f.fileIn(t, "doc")
			r.Access, r.Lease, r.Want = rd, LeaseKey{1}, rh
			o := f.mustOpen(t, a, file, keep(r, entity.DurabilityPersistent, s1, time.Hour, 1))
			if removed {
				f.unlink(t, file, "doc")
				if err := f.Opens().Renamed(ctx, file, r.Via, r.Name, entity.FileID{}, nil, f.fs.Share.Fold, nil); err != nil {
					t.Fatal(err)
				}
			} else if err := (&storeRename{f: f, file: file, from: "doc", to: "moved"}).run(ctx); err != nil {
				t.Fatal(err)
			}
			f.disconnect(t, a, s1)
			back := func(f *fixture, when string, s entity.SessionRef) {
				t.Helper()
				m := ReconnectMatch{Share: file.Share, Create: [16]byte{1}, Lease: LeaseKey{1}, Name: []byte("doc")}
				if !removed {
					if _, err := f.reconnect(a, o, m, s); !errors.Is(err, ErrInvalid) {
						t.Errorf("%s, naming the file's old name: %v, want ErrInvalid", when, err)
					}
					m.Name = []byte("moved")
				}
				if _, err := f.reconnect(a, o, m, s); err != nil {
					t.Errorf("%s, naming %s: %v, want the open", when, m.Name, err)
				}
			}
			back(f, "a reconnect", s2)
			f.disconnect(t, a, s2)
			back(f.restart(t), "a reconnect after a restart", s3)
		})
	}
}

// I/O is answered write-through as its open is when the I/O is admitted: as its
// create asked, then as the last update set it, through a lock state of the
// open too, and never through no open. An update that names nothing keeps the
// mark. Catches the create's value kept past an update, and a lock state's
// writes left unstable.
func TestIOIsAnsweredWriteThroughAsItsOpenIs(t *testing.T) {
	f := newFixture(t)
	a, file := f.caller(t, smb("pc")), anyFile()
	through := func(what string, ref OpenRef, want bool) {
		t.Helper()
		if got, err := f.Checks().CheckIO(ctx, a, file, ref, br(0, 1), wr); err != nil || got != want {
			t.Errorf("%s: write-through %v, %v; want %v", what, got, err, want)
		}
	}
	anonymous := OpenRef{Kind: RefAnonymous, Handle: handle(file.ID)}
	for _, made := range []bool{false, true} {
		o := f.mustOpen(t, a, file, OpenRequest{Access: rd | wr, WriteThrough: made})
		ls := f.mustLock(t, a, file, LockReq{Owner: smbOwner(a, o), Open: refOf(o), Ranges: []LockRange{x(100, 10)}})
		locked := OpenRef{Kind: RefLocked, State: ls.Ref, Handle: handle(file.ID)}
		if o.WriteThrough != made {
			t.Errorf("an open asking %v: answered %v", made, o.WriteThrough)
		}
		through("the open as made", refOf(o), made)
		through("its lock state", locked, made)
		through("no open", anonymous, false)
		for _, set := range []*bool{ptr(!made), nil, ptr(made)} {
			if err := f.Opens().Update(ctx, a, o.ID, OpenUpdate{WriteThrough: set}); err != nil {
				t.Fatal(err)
			}
			want := !made
			if set != nil {
				want = *set
			}
			through("the open once updated", refOf(o), want)
			through("its lock state once updated", locked, want)
		}
		f.close(t, a, o)
	}
}

// A reconnect and a replayed create keep and answer the open's write-through as
// it is, whatever the replay asks. Catches the replay's flag applied, and the
// create's value restored.
func TestAReconnectAndAReplayKeepWriteThrough(t *testing.T) {
	for what, c := range map[string]struct {
		made bool
		set  *bool
		want bool
	}{
		"set by the create":         {made: true, want: true},
		"set by an update":          {set: ptr(true), want: true},
		"cleared by an update":      {made: true, set: ptr(false)},
		"asked by the replay alone": {},
	} {
		t.Run(what, func(t *testing.T) {
			f := newFixture(t)
			a, file := f.caller(t, smb("pc")), anyFile()
			r := keep(OpenRequest{Access: rd | wr, Lease: LeaseKey{1}, Want: rh, WriteThrough: c.made}, entity.DurabilityDurable, s1, time.Minute, 1)
			o := f.mustOpen(t, a, file, r)
			if err := f.Opens().Update(ctx, a, o.ID, OpenUpdate{WriteThrough: c.set}); err != nil {
				t.Fatal(err)
			}
			r.Replay, r.WriteThrough = true, !c.want
			if res, err := f.Opens().Replay(ctx, a, file.Share, r); err != nil || res.Open.WriteThrough != c.want {
				t.Errorf("the replay: write-through %v, %v; want %v", res.Open.WriteThrough, err, c.want)
			}
			f.disconnect(t, a, s1)
			res, err := f.reconnect(a, o, ReconnectMatch{Create: [16]byte{1}, Lease: LeaseKey{1}}, s2)
			if err != nil || res.Open.WriteThrough != c.want {
				t.Errorf("the reconnect: write-through %v, %v; want %v", res.Open.WriteThrough, err, c.want)
			}
			if got, err := f.Checks().CheckIO(ctx, a, file, refOf(o), br(0, 1), wr); err != nil || got != c.want {
				t.Errorf("a write after both: write-through %v, %v; want %v", got, err, c.want)
			}
		})
	}
}

// A persistent open is write-through whatever its create asked or an update
// set, and once a restart installed it from its record. Catches a write through
// one answered before it is stable.
func TestAPersistentOpenIsAlwaysWriteThrough(t *testing.T) {
	f := newFixture(t)
	a := f.caller(t, smbMachine("pc-a"))
	file, r := f.fileIn(t, "doc")
	r.Access = rd | wr
	o := f.mustOpen(t, a, file, keep(r, entity.DurabilityPersistent, s1, time.Hour, 1))
	if err := f.Opens().Update(ctx, a, o.ID, OpenUpdate{WriteThrough: ptr(false)}); err != nil {
		t.Fatal(err)
	}
	stable := func(f *fixture, what string, o Open) {
		t.Helper()
		if got, err := f.Checks().CheckIO(ctx, a, file, byID(o), br(0, 1), wr); err != nil || !got || !o.WriteThrough {
			t.Errorf("%s: answered %v, its write %v, %v; want both write-through", what, o.WriteThrough, got, err)
		}
	}
	stable(f, "the open once an update cleared it", o)
	g := f.restart(t)
	res, err := g.reconnect(a, o, ReconnectMatch{Share: file.Share, Create: [16]byte{1}}, s2)
	if err != nil {
		t.Fatal(err)
	}
	stable(g, "its reconnect after a restart", res.Open)
}
