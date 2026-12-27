package metadatatest

import (
	"testing"

	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv"
)

// FS is one share in a fresh store, with an administrator who may do
// anything and a handle on the share's root: a starting point for another
// package's tests.
type FS struct {
	Store  *metadata.Store
	Counts *kv.Counting // what each operation read and wrote; nil on a held store
	Share  entity.Share
	Admin  entity.Identity
	Root   entity.Handle
}

// NewFS makes an FS over a fresh store from open, with names compared as
// given.
func NewFS(t testing.TB, open Opener) *FS {
	return NewFoldFS(t, open, entity.FoldIdentity)
}

// NewKeyedFS is NewFS whose share is created with the digest key key rather
// than one drawn at random, so a test can list names it knows collide.
func NewKeyedFS(t testing.TB, open Opener, key [entity.DigestKeyLen]byte) *FS {
	s, c := newStore(t, open)
	sh := share("data", "/data")
	sh.DigestKey = key
	return setupShareFS(t, s, c, sh).export()
}

// NewFoldFS is NewFS with the share's names compared under fold.
func NewFoldFS(t testing.TB, open Opener, fold entity.FoldRule) *FS {
	return newFS(t, open, fold).export()
}

// Held holds a store's next Update between its snapshot and its commit,
// which makes a race between two operations deterministic.
type Held struct{ h *holding }

// NewHeldFS makes an FS over a held store from open.
func NewHeldFS(t *testing.T, open Opener) (*FS, Held) {
	f, h := newHeldFS(t, backend{name: "kv", open: open}, entity.FoldIdentity)
	return f.export(), Held{h}
}

// Race runs outer with inner run to completion inside outer's first attempt,
// after its reads and writes and before its commit, and returns both
// results: inner commits first, in the order where outer must conflict.
//
// The hold catches outer's first Update, whatever it is. A create first
// reserves a range of file numbers in an Update of its own, under a lock
// inner would then wait on, so make one create on the share before racing
// two.
func (h Held) Race(outer, inner func() error) (outerErr, innerErr error) {
	return race(h.h, outer, inner)
}

// Create makes name in dir as id, failing the test on an error.
func (f *FS) Create(t *testing.T, id entity.Identity, dir entity.Handle, name string, nf metadata.NewFile) (entity.Handle, entity.File) {
	t.Helper()
	h, file, err := f.Store.Namespace().Create(ctx, id, dir, []byte(name), nf)
	must(t, err)
	return h, file
}

// Unreadable turns on the share's access-based enumeration, adds a user to
// the share and fills its root with files, some of which that user cannot
// read. It answers the user, and the names a listing filtered for it
// shows and hides.
func (f *FS) Unreadable(t *testing.T) (user entity.Principal, shown, hidden []string) {
	t.Helper()
	cp := f.Store.ControlPlane()
	p, err := cp.ExportPolicy(ctx, f.Share.ID)
	must(t, err)
	expect := p.Version
	p.SMB |= entity.SMBAccessBasedEnumeration
	must(t, errOf(cp.PutExportPolicy(ctx, p, expect)))
	u := entity.User{Principal: entity.NewUser(), Name: "reader", IDs: entity.ProtocolIDs{{Scheme: entity.SchemeUID, Value: "7001"}, {Scheme: entity.SchemeSID, Value: "sid-7001"}}}
	must(t, errOf(cp.PutUser(ctx, u, 0, entity.Alloc{})))
	must(t, errOf(cp.SetGrant(ctx, entity.ShareGrant{Share: f.Share.ID, Principal: u.Principal, Access: entity.AccessReadWrite}, 0)))

	acl := func(aces ...entity.ACE) *entity.ACL { return &entity.ACL{Entries: aces} }
	allow := func(m entity.AccessMask) entity.ACE {
		return entity.ACE{Type: entity.ACEAllow, Mask: m, Who: u.Principal}
	}
	const reads = entity.ReadData | entity.ReadAttributes | entity.ReadNamedAttrs | entity.ReadACL
	for _, c := range []struct {
		name string
		file metadata.NewFile
		own  bool        // the user owns it
		acl  *entity.ACL // stored, nil for none
		show bool
	}{
		{"world-readable", metadata.Regular(0o644), false, nil, true},
		{"public-dir", metadata.Dir(0o755), false, nil, true},
		{"acl-reads", metadata.Regular(0o600), false, acl(allow(reads)), true},
		{"traverse-only", metadata.Dir(0o711), false, nil, false},
		{"own-000", metadata.Regular(0), true, nil, false},                                   // an owner's implicit rights lack the data
		{"own-no-acl", metadata.Regular(0), true, acl(allow(reads &^ entity.ReadACL)), true}, // and hold the ACL
		{"no-data", metadata.Regular(0o600), false, acl(allow(reads &^ entity.ReadData)), false},
		{"no-attributes", metadata.Regular(0o600), false, acl(allow(reads &^ entity.ReadAttributes)), false},
		{"no-xattrs", metadata.Regular(0o600), false, acl(allow(reads &^ entity.ReadNamedAttrs)), false},
		{"no-acl", metadata.Regular(0o600), false, acl(allow(reads &^ entity.ReadACL)), false},
		{"private", metadata.Regular(0o600), false, nil, false},
		{"private-dir", metadata.Dir(0o700), false, nil, false},
		{"acl-write", metadata.Regular(0o644), false, acl(allow(entity.WriteData | entity.Synchronize)), false},
		{"acl-denied", metadata.Regular(0o644), false, acl(
			entity.ACE{Type: entity.ACEDeny, Mask: reads, Who: u.Principal},
			entity.ACE{Type: entity.ACEAllow, Mask: reads, Who: entity.Everyone}), false},
	} {
		if c.own {
			c.file.Attrs = c.file.Attrs.WithOwner(u.Principal)
		}
		h, _ := f.Create(t, f.Admin, f.Root, c.name, c.file)
		if c.acl != nil {
			must(t, errOf(f.Store.Files().SetACL(ctx, f.Admin, h, *c.acl)))
		}
		if c.show {
			shown = append(shown, c.name)
		} else {
			hidden = append(hidden, c.name)
		}
	}
	return u.Principal, shown, hidden
}

func (f *fs) export() *FS {
	return &FS{Store: f.s, Counts: f.c, Share: f.share, Admin: f.admin, Root: f.root}
}
