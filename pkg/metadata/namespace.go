package metadata

import (
	"bytes"
	"context"
	"slices"
	"sync"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	merrs "github.com/cubbit/dittofs/pkg/metadata/errors"
	"github.com/cubbit/dittofs/pkg/metadata/kv"
	"github.com/cubbit/dittofs/pkg/metadata/kv/keys"
)

// Namespace is the filesystem service's view of names: lookup, listings,
// and the operations that add and remove entries.
//
// ponytail: its transactions do not read the files' existence fences, which
// order them against a commit by another primary of the file's shard. On
// one node there is no other primary; read the fence once a shard can change
// hands.
type Namespace struct {
	s              *Store
	hideUnreadable bool // listings leave out the entries listedTo refuses the caller
}

func (s *Store) Namespace() Namespace { return Namespace{s: s} }

// HidingUnreadable is n whose Entries, EntriesPlus and LookupEntry leave out
// each entry of a file that does not grant the caller all of read data, read
// attributes, read extended attributes and read the ACL, as if dir did not
// hold it. Each entry is decided in the transaction that lists it, and a
// cookie resumes as in n, one of an entry left out included. Its other calls
// are n's.
func (n Namespace) HidingUnreadable() Namespace {
	n.hideUnreadable = true
	return n
}

// hides reports whether n's listings leave entries out for id: a privileged
// caller can read every file.
func (n Namespace) hides(id entity.Identity) bool { return n.hideUnreadable && !id.Privileged }

// maxNameBytes is the longest name any share accepts.
const maxNameBytes = 255

// bound is what a share fixes at create for the names in it. None of it ever
// changes, so it is cached once read.
type bound struct {
	fold   entity.FoldRule
	names  entity.NameRule
	digest *entity.Digester
}

type boundCache struct {
	mu     sync.Mutex
	shares map[entity.ShareID]bound
}

func (s *Store) bound(r kv.Reader, share entity.ShareID) (bound, error) {
	s.bounds.mu.Lock()
	b, ok := s.bounds.shares[share]
	s.bounds.mu.Unlock()
	if ok {
		return b, nil
	}
	v, found, err := get(r, shareKey(share, keys.SInfo))
	if err != nil {
		return b, err
	}
	if !found {
		return b, entity.ErrStale
	}
	info, err := decodeShareInfo(share, v)
	if err != nil {
		return b, err
	}
	b = bound{fold: info.Fold, names: info.Names, digest: entity.NewDigester(info.DigestKey)}
	s.bounds.mu.Lock()
	if s.bounds.shares == nil {
		s.bounds.shares = map[entity.ShareID]bound{}
	}
	s.bounds.shares[share] = b
	s.bounds.mu.Unlock()
	return b, nil
}

// entryKeyFor validates name under the share's name rule and fold and
// returns its entry key in dir.
func (b bound) entryKeyFor(share entity.ShareID, dir entity.FileID, name []byte) ([]byte, error) {
	if err := entity.ValidateName(name, b.names, b.fold, maxNameBytes); err != nil {
		return nil, err
	}
	folded := b.fold.Fold(name)
	return entryKey(share, dir, b.digest.Digest(folded), folded), nil
}

// entryIn is the entry name names in dir and its file, one read each, and
// false where it names nothing.
func (b bound) entryIn(r kv.Reader, share entity.ShareID, dir entity.FileID, name []byte) (e entity.Entry, f entity.File, found bool, err error) {
	key, err := b.entryKeyFor(share, dir, name)
	if err != nil {
		return e, f, false, err
	}
	v, ok, err := get(r, key)
	if err != nil || !ok {
		return e, f, false, err
	}
	if e, err = decodeEntry(dir, v); err != nil {
		return e, f, false, err
	}
	f, err = fileIn(r, share, e.Child)
	return e, f, err == nil, err
}

// dirIn resolves a handle that must name a directory.
func dirIn(r kv.Reader, h entity.Handle) (entity.ShareID, entity.File, error) {
	share, _, err := h.Parse()
	if err != nil {
		return share, entity.File{}, err
	}
	_, dir, err := resolveIn(r, share, h)
	if err != nil {
		return share, dir, err
	}
	if !dir.IsDir() {
		return share, dir, merrs.NewNotDirectoryError(dir.ID.String())
	}
	// A removed directory keeps its record until its release: no name may
	// be added to it, and it resolves as gone.
	if dir.Nlink == 0 && !dir.IsRoot() {
		return share, dir, entity.ErrStale
	}
	return share, dir, nil
}

// Lookup resolves one name in a directory: one entry read and one file read,
// as Get reads it, after the caller's traverse right on the directory is
// checked.
func (n Namespace) Lookup(ctx context.Context, id entity.Identity, dir entity.Handle, name []byte) (_ entity.Handle, _ entity.File, err error) {
	defer opError(&err, "lookup", dir, name)
	var child entity.File
	m := n.s.dirStates.mark()
	err = n.s.kv.View(ctx, func(r kv.Reader) error {
		share, d, err := dirIn(r, dir)
		if err != nil {
			return err
		}
		if err := authorize(r, id, d, entity.Execute); err != nil {
			return err
		}
		b, err := n.s.bound(r, share)
		if err != nil {
			return err
		}
		var ok bool
		if _, child, ok, err = b.entryIn(r, share, d.ID, name); err != nil {
			return err
		}
		if !ok {
			return merrs.NewNotFoundError(string(name), "entry")
		}
		child, err = n.s.current(r, m, child)
		return err
	})
	if err != nil {
		return nil, entity.File{}, err
	}
	return entity.NewHandle(child.Share, child.ID), child, nil
}

// Named is the entry name names in dir, under its stored spelling, and its
// file, read as Lookup reads it, and false where it names nothing: one entry
// read and one file read, with no access decided and dir's own record not read.
//
// decision: Named decides no access, so a caller that already looked the
// name up through Lookup, holding the locks that keep the name, can confirm
// what it names without deciding traverse on dir again. A caller holding no
// such earlier answer looks up through Lookup. An open's recorded name is such
// an answer, whatever rights its caller has left on dir. Overturned if a
// caller ever reaches it with a name no Lookup answered.
func (n Namespace) Named(ctx context.Context, dir entity.Handle, name []byte) (e entity.Entry, _ entity.File, found bool, err error) {
	defer opError(&err, "named", dir, name)
	share, dirID, err := dir.Parse()
	if err != nil {
		return entity.Entry{}, entity.File{}, false, err
	}
	var child entity.File
	m := n.s.dirStates.mark()
	err = n.s.kv.View(ctx, func(r kv.Reader) error {
		found = false
		b, err := n.s.bound(r, share)
		if err != nil {
			return err
		}
		if e, child, found, err = b.entryIn(r, share, dirID, name); err != nil || !found {
			return err
		}
		child, err = n.s.current(r, m, child)
		return err
	})
	return e, child, found, err
}

// NewFile is what a create makes: the type and its type-specific fields,
// the requested mode, and optionally an owner, a group and times the request
// names. Verifier makes the create exclusive.
type NewFile struct {
	// ID is the new file's ID, drawn by a caller that locks the file before
	// it exists; zero, the store draws one. A create naming an ID already in
	// use fails as existing.
	ID   entity.FileID
	Type entity.FileType
	Mode uint32
	// Umask is the client's umask where the protocol carries it apart from
	// the mode, as NFSv4.2's mode_umask does: applied to Mode when the new
	// file inherits no effective access entry, and ignored when it inherits
	// one, so an inherited grant is not cut by a umask meant for a parent
	// without one (RFC 19 §4.4). An access list ACL names gives the
	// permission bits in its place, umask or not.
	Umask uint32
	// ACL, when set, is the new file's ACL set, applied in the create's
	// transaction. An access list it names takes the inherited one's place,
	// and the file's permission bits are then that list's, only setuid,
	// setgid and sticky coming from Mode. The audit list stays the
	// inherited one unless the set names it, which asks the system-security
	// right. A set naming the fold is folded against the new file's owner and
	// group (entity.ACLSet.Folded).
	ACL *entity.ACLSet
	// Xattrs are the new file's xattrs, applied in order in the create's
	// transaction as ChangeXattrs applies a list, with no right asked on the
	// new file. A list it refuses makes no file.
	Xattrs   []entity.Xattr
	Target   []byte
	Device   entity.DeviceID
	Attrs    entity.Attrs // owner, group, birth, access, modify and the markers, when the request names them
	Verifier []byte
}

// Regular, Dir, Symlink and Device are the NewFile of each kind, for the
// common case of a create that names nothing else.
func Regular(mode uint32) NewFile { return NewFile{Type: entity.Regular, Mode: mode} }
func Dir(mode uint32) NewFile     { return NewFile{Type: entity.Directory, Mode: mode} }
func Symlink(target string) NewFile {
	return NewFile{Type: entity.Symlink, Mode: 0o777, Target: []byte(target)}
}
func Device(t entity.FileType, mode uint32, dev entity.DeviceID) NewFile {
	return NewFile{Type: t, Mode: mode, Device: dev}
}

// Create adds a name in dir for a new file and returns it.
//
// The create reads the directory's record, which conflicts with a write of
// it and with nothing else: two creates in one directory both commit, while
// a removal of the directory, which writes the record, aborts a create that
// read it first. The directory's times move by a delta record of the create's
// own, so the record itself is never rewritten here.
//
// An exclusive create that finds the name taken returns the file there when
// its verifier is the request's, the retry of a create whose reply was lost,
// and fails as existing otherwise.
func (n Namespace) Create(ctx context.Context, id entity.Identity, dir entity.Handle, name []byte, nf NewFile) (_ entity.Handle, _ entity.File, err error) {
	defer opError(&err, "create", dir, name)
	if nf.Type == entity.Stream || nf.Type.String() == "" {
		return nil, entity.File{}, merrs.NewInvalidArgumentError("cannot create a " + nf.Type.String())
	}
	if nf.ACL != nil {
		if err := invalidACL(nf.ACL.Check()); err != nil {
			return nil, entity.File{}, err
		}
	}
	if err := checkXattrs(nf.Xattrs); err != nil {
		return nil, entity.File{}, err
	}
	share, _, err := dir.Parse()
	if err != nil {
		return nil, entity.File{}, err
	}
	number, err := n.s.nextNumber(ctx, share)
	if err != nil {
		return nil, entity.File{}, err
	}
	fileID := nf.ID
	if fileID.IsZero() {
		fileID = entity.NewFileID()
	}
	var made entity.File
	n.s.beginDirWrite(dir)
	err = n.s.kv.Update(ctx, func(tx kv.Txn) error {
		share, d, err := dirIn(tx, dir)
		if err != nil {
			return err
		}
		want := entity.AddFile
		if nf.Type == entity.Directory {
			want = entity.AddSubdirectory
		}
		if err := authorize(tx, id, d, want|entity.Execute); err != nil {
			return err
		}
		b, err := n.s.bound(tx, share)
		if err != nil {
			return err
		}
		key, err := b.entryKeyFor(share, d.ID, name)
		if err != nil {
			return err
		}
		if v, ok, err := get(tx, key); err != nil {
			return err
		} else if ok {
			return existing(tx, share, d.ID, v, name, nf.Verifier, &made)
		}
		if !nf.ID.IsZero() {
			if _, ok, err := get(tx, fileKey(share, fileID)); err != nil {
				return err
			} else if ok {
				return merrs.NewAlreadyExistsError(fileID.String())
			}
		}
		f, own, err := newFile(tx, id, d, fileID, number, nf)
		if err != nil {
			return err
		}
		acl, inherited, err := inheritedACL(tx, d, f)
		if err != nil {
			return err
		}
		// The umask applies where the mode decides the access, so where no
		// effective access entry is inherited (RFC 19 §4.4); an access list
		// sent gives the permission bits below in place of the mode's,
		// umasked or not.
		//
		// decision: a new file inheriting only audit entries, or a new
		// directory only inherit-only ones, takes its umask, where RFC 8275
		// §5 says a server SHOULD ignore it for a file inheriting any entry:
		// neither grants anything on the new file, which would else take
		// the mode uncut. Overturned if a client is found to rely on the
		// umask being ignored there.
		governs := !slices.ContainsFunc(acl.Entries, entity.ACE.Effective)
		if governs {
			f.Mode &^= nf.Umask & entity.ModeRWX
		}
		if inherited || nf.ACL != nil {
			// A list holding no effective access entry gets the ones the
			// mode implies, beside the inherit-only entries it keeps for its
			// children, so the new file takes that mode and not one
			// granting nothing (RFC 19 §4.4); an access list sent replaces
			// it. One holding nothing else is the list RFC 19 §4.1 gives a
			// file with no stored ACL, defaulted, unless the set names the
			// access list, which makes it the client's.
			//
			// decision: a create naming the audit list alone, with nothing
			// inherited, is given that access list too, the umask applied,
			// as RFC 19 §4.4 gives an inherited list holding no effective
			// access entry. Overturned if RFC 19 gives such a file another
			// one.
			//
			// decision: the mode's entries beside inherited inherit-only
			// ones are not defaulted: the list holds entries inheritance
			// computed, not a default (RFC 19 §2.6), and RFC 8881 §6.4.3.2
			// has a client replace a defaulted list whole, which would drop
			// them. Overturned if RFC 19 §4.1 gives such a list the flag.
			if governs {
				if len(acl.Entries) == 0 && (nf.ACL == nil || nf.ACL.Parts&entity.ACLAccess == 0) {
					acl.Flags |= entity.ACLDefaulted
				}
				acl.Entries = append(entity.ACLFromMode(f.Mode&entity.ModeRWX, f.IsDir()).Entries, acl.Entries...)
			}
			if nf.ACL != nil {
				if nf.ACL.Parts&entity.ACLAudit != 0 && !id.Admin {
					return &merrs.StoreError{Code: merrs.ErrAccessDenied, Message: "the create names the audit list", Cause: entity.ErrSystemSecurity}
				}
				set, err := folded(tx, *nf.ACL, f)
				if err != nil {
					return err
				}
				// A list sent takes the inherited one's place whole, so what
				// the parent's flags said of that one goes with it.
				if set.Parts&entity.ACLAccess != 0 {
					acl.Flags = 0
				}
				if set.Parts&entity.ACLAudit != 0 {
					acl.AuditFlags = 0
				}
				acl = set.Over(acl)
			}
			// The list built is within RFC 19 §2.8's limit or the create
			// fails, never storing it truncated (§4.4).
			if !acl.Fits() {
				return &merrs.StoreError{Code: merrs.ErrNoSpace, Message: "the new file's ACL passes the entry limit"}
			}
			f.Mode = f.Mode&^entity.ModeRWX | acl.Mode(f.Owner)
			f.Mode &^= setIDRefused(id, own, f, false)
			if err := tx.Set(aclKey(share, f.ID), encodeACL(acl)); err != nil {
				return err
			}
		}
		if err := putFile(tx, entity.JournalVersion{}, f); err != nil {
			return err
		}
		if len(nf.Xattrs) > 0 { // a create carrying none scans nothing
			if err := applyXattrs(tx, f, nf.Xattrs); err != nil {
				return err
			}
		}
		if err := chargeFile(tx, share, nil, &f); err != nil {
			return err
		}
		if err := tx.Set(key, encodeEntry(entity.Entry{Parent: d.ID, Name: name, Child: f.ID, Type: f.Type, Number: f.Number})); err != nil {
			return err
		}
		made = f
		return touchDir(tx, share, d, dirCount(f))
	})
	n.s.endDirWrite(dir)
	if err != nil {
		return nil, entity.File{}, err
	}
	return entity.NewHandle(share, made.ID), made, nil
}

// existing answers a create whose name is taken.
func existing(r kv.Reader, share entity.ShareID, dir entity.FileID, v, name, verifier []byte, out *entity.File) error {
	if verifier == nil {
		return merrs.NewAlreadyExistsError(string(name))
	}
	e, err := decodeEntry(dir, v)
	if err != nil {
		return err
	}
	f, err := fileIn(r, share, e.Child)
	if err != nil {
		return err
	}
	if !bytes.Equal(f.CreateVerifier, verifier) {
		return merrs.NewAlreadyExistsError(string(name))
	}
	*out = f
	return nil
}

// newFile is the File a create makes in d. Its owner is the caller. Its
// group is d's when d has setgid; otherwise the credential's group, the
// owner's primary group when the credential names none, and the owner's
// OwnGroup when it has neither. A setgid bit the caller could not have set on
// a file of that group is cleared; a directory under a setgid directory is
// setgid itself. own is that file before the owner and the group the request
// names.
func newFile(tx kv.Txn, id entity.Identity, d entity.File, fileID entity.FileID, number uint64, nf NewFile) (f, own entity.File, err error) {
	now := tx.Now()
	f = entity.File{
		ID: fileID, Share: d.Share, Type: nf.Type,
		Owner: id.Principal, Mode: nf.Mode & entity.ModePerm,
		Birth: now, Access: now, Modify: now, Change: now,
		Version: nextFileVersion(tx, entity.JournalVersion{}), Nlink: 1,
		Shard: d.Shard, Project: d.Project, Number: number,
		CreateVerifier: cloneOrNil(nf.Verifier), Target: cloneOrNil(nf.Target), Device: nf.Device,
		Size: int64(len(nf.Target)), // a symlink's, as decodeFile reads it; Validate refuses a target on any other type
	}
	if f.IsDir() {
		f.Parent = d.ID
	}
	if f.Group, err = createGroup(tx, id, d); err != nil {
		return f, own, err
	}
	if d.Mode&entity.ModeSetgid != 0 && f.IsDir() {
		f.Mode |= entity.ModeSetgid
	}
	if !f.IsDir() && f.Mode&entity.ModeSetgid != 0 && !id.Privileged && !id.InGroup(f.Group) {
		f.Mode &^= entity.ModeSetgid
	}
	own = f
	if f, err = applyRequested(id, f, nf.Attrs); err != nil {
		return f, own, err
	}
	return f, own, f.Validate()
}

// inheritedACL is the ACL a new file f gets from its directory d's stored
// ACL, by RFC 7 §2.6's inheritance at create, with f's requested mode applied
// as an and; inherited is false when d holds no entry that applies, and f's
// mode then governs with no stored ACL.
func inheritedACL(r kv.Reader, d, f entity.File) (acl entity.ACL, inherited bool, err error) {
	b, ok, err := get(r, aclKey(d.Share, d.ID))
	if err != nil || !ok {
		return entity.ACL{}, false, err
	}
	parent, err := decodeACL(b)
	if err != nil {
		return entity.ACL{}, false, err
	}
	acl, inherited = parent.Inherit(f.IsDir(), f.Owner, f.Mode)
	return acl, inherited, nil
}

// createGroup is the group of a new file in d: d's when d has setgid, else the
// credential's, else the caller's primary group, else the caller's own.
func createGroup(r kv.Reader, id entity.Identity, d entity.File) (entity.Principal, error) {
	if d.Mode&entity.ModeSetgid != 0 && !d.Group.IsZero() {
		return d.Group, nil
	}
	if !id.Group.IsZero() {
		return id.Group, nil
	}
	if id.Principal.Kind == entity.PrincipalUser {
		u, ok, err := userIn(r, id.Principal)
		if err != nil {
			return entity.Principal{}, err
		}
		if ok {
			if primary, err := primaryIn(r, u); err != nil || !primary.IsZero() {
				return primary, err
			}
		}
	}
	return id.Principal.OwnGroup(), nil
}

// applyRequested applies the owner, group, times and markers a create request names,
// as a change of them on the new file would be: a different owner only by a
// privileged caller, a group only one the caller is in. A refused change
// fails the create whole. A time set to the server's is the create's own,
// which the new file already holds. A create names every marker, so a flag mask
// is ignored, and a flag that is no marker is invalid.
func applyRequested(id entity.Identity, f entity.File, a entity.Attrs) (entity.File, error) {
	for _, now := range []entity.AttrMask{entity.AttrAccess | entity.AttrAccessNow, entity.AttrModify | entity.AttrModifyNow} {
		if a.Changes(now) {
			a.Mask &^= now
		}
	}
	a.Mask &= entity.AttrOwner | entity.AttrGroup | entity.AttrBirth | entity.AttrAccess | entity.AttrModify | entity.AttrFlags
	a.FlagMask = nil
	if a.Changes(entity.AttrFlags) && a.Flags&^entity.Markers != 0 {
		return f, merrs.NewInvalidArgumentError("a create names a flag that is no marker")
	}
	if err := JudgeNamedOwner(id, f.Owner, f.Group, a); err != nil {
		return f, err
	}
	verifier := f.CreateVerifier
	f = f.Apply(a, f.Change)
	f.CreateVerifier = verifier // the create's own verifier is not a SetAttrs
	return f, nil
}

// JudgeNamedOwner refuses the owner and group a create request a names for
// a new file whose own would be owner and group: a different owner only by a
// privileged caller, a different group only by a privileged caller or one in
// it. It reads nothing, so a caller may judge a create before charging the
// owner and group it names.
func JudgeNamedOwner(id entity.Identity, owner, group entity.Principal, a entity.Attrs) error {
	if a.Changes(entity.AttrOwner) && a.Owner != owner && !id.Privileged {
		return merrs.NewPermissionDeniedError("owner of a new file")
	}
	if a.Changes(entity.AttrGroup) && a.Group != group && !id.Privileged && !id.InGroup(a.Group) {
		return merrs.NewPermissionDeniedError("group of a new file")
	}
	return nil
}

// dirCount is 1 for a directory, the change one entry naming f makes to its
// parent's Subdirs, and 0 for anything else.
func dirCount(f entity.File) int64 {
	if f.IsDir() {
		return 1
	}
	return 0
}

// touchDir records that d's entries changed: a delta under d with the new
// times, a version above d's and subdirs, the change in d's entries that name
// a directory, written without reading or rewriting d's record beyond the
// read the caller already made. The delta has its own version-index entry,
// which the fold that absorbs it will replace. The caller calls
// beginDirWrite on d before its transaction starts and endDirWrite once it
// returns, so no read trusts d clean meanwhile and the store's fold finds d.
func touchDir(tx kv.Txn, share entity.ShareID, d entity.File, subdirs int64) error {
	unique := nextUnique()
	now := tx.Now()
	v := nextFileVersion(tx, d.Version)
	if err := tx.Set(deltaFloorKey(share, d.ID, v, unique), encodeEmpty()); err != nil {
		return err
	}
	return tx.Set(deltaKey(share, d.ID, unique), encodeDelta(delta{Modify: now, Change: now, Version: v, Subdirs: subdirs}))
}
