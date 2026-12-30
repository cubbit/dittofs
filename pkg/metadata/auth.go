package metadata

import (
	"context"
	"errors"
	"slices"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	merrs "github.com/cubbit/dittofs/pkg/metadata/errors"
	"github.com/cubbit/dittofs/pkg/metadata/kv"
)

// The rights a read-only share grant withholds.
const writeRights = entity.WriteData | entity.AppendData | entity.WriteNamedAttrs | entity.DeleteChild |
	entity.WriteAttributes | entity.Delete | entity.WriteACL | entity.WriteOwner

// A file with no stored ACL grants through its mode what its bits grant
// whoever they apply to (entity.ModeRights, RFC 19 §4.1), and the owner its
// implicit rights whatever its bits, as a stored ACL's walk does. A write bit
// grants write attributes to whoever it applies to, as the mapped
// GENERIC_WRITE set needs at open; what a non-owner may then set through it
// is mayChange's. No bit grants change the owner (RFC 7 §7.4), so the mode
// grants it to no one. allows grants read attributes to every caller ahead
// of the mode or a stored ACL.
const (
	// An owner keeps the right to read and change the ACL whatever its bits
	// or an ACL say, so neither locks its owner out of repairing it (RFC 19
	// §3.1, step 5).
	//
	// decision: the owner keeps write attributes under a stored ACL too,
	// though step 5 grants it only on a file with none: mayChange asks write
	// attributes of every owner change, a chmod or chgrp included, where §3.1
	// asks write the ACL, so withdrawing it would refuse the owner's chmod.
	// Withdraw it once mayChange asks each attribute's own right.
	ownerImplicit = entity.ReadACL | entity.WriteAttributes | entity.WriteACL
)

// Authorize answers whether the caller may do want to the file: the share
// grant on every call, then the immutable and append-only flags and the
// read-only marker, then the file's ACL, or its mode when it has none. via
// is the directory the caller resolved h through, or nil: delete is granted
// when the file grants it or removing the file from via is allowed, as
// throughParent decides. name is the entry in via that names h, empty when
// the caller acts on a handle alone.
func (f Files) Authorize(ctx context.Context, id entity.Identity, h, via entity.Handle, name []byte, want entity.AccessMask) error {
	return f.authorizeFile(ctx, id, h, via, name, want, false)
}

// AuthorizeOpened is Authorize for an access the client checked at its open
// and the server cannot tie to one: NFSv3's READ, WRITE and a size SETATTR,
// I/O through a delegation, and a SETATTR of size or times the walk decides
// after an open. The file's owner is granted its read, write and append data
// whatever its mode or a stored ACL says, since the client's open already
// passed that decision and a later chmod or ACL change must not lose it, as
// knfsd's NFSD_MAY_OWNER_OVERRIDE. It is the one chokepoint's decision still:
// the share grant, the flags and the read-only marker run first, so a read
// share, an immutable file and the marker still refuse.
func (f Files) AuthorizeOpened(ctx context.Context, id entity.Identity, h entity.Handle, want entity.AccessMask) error {
	return f.authorizeFile(ctx, id, h, nil, nil, want, true)
}

// AuthorizeLockFlags is Authorize for a change that turns the immutable and
// append-only flags and nothing else, asking write attributes: a privileged
// caller may make it on a file holding either (RFC 7 §7.8), where the share
// grant allows a write. Any other caller is decided as Authorize decides it, so
// a file holding neither may grant it here; SetAttrs refuses it the change.
// through is the grant of the open the change comes through, nil for none: its
// privilege and its rights are the ones asked, as SetAttrs asks them.
func (f Files) AuthorizeLockFlags(ctx context.Context, id entity.Identity, h entity.Handle, through *entity.OpenGrant) error {
	if through != nil {
		id.Privileged = through.Privileged
	}
	return f.s.kv.View(ctx, func(r kv.Reader) error {
		share, _, err := h.Parse()
		if err != nil {
			return err
		}
		_, file, err := resolveIn(r, share, h)
		if err != nil {
			return err
		}
		if !id.Privileged {
			return authorizeThrough(r, id, file, entity.WriteAttributes, through)
		}
		if err := grantAllows(r, id, file.Share, entity.WriteAttributes); err != nil {
			return err
		}
		return givenBy(through, file, entity.WriteAttributes)
	})
}

// authorizeFile is Authorize, or AuthorizeOpened when opened is set.
func (f Files) authorizeFile(ctx context.Context, id entity.Identity, h, via entity.Handle, name []byte, want entity.AccessMask, opened bool) error {
	return f.s.kv.View(ctx, func(r kv.Reader) error {
		want := want // each run decides delete afresh
		share, _, err := h.Parse()
		if err != nil {
			return err
		}
		_, file, err := resolveIn(r, share, h)
		if err != nil {
			return err
		}
		if want&entity.Delete != 0 {
			if ok, err := f.throughParent(r, id, via, file, name); err != nil {
				return err
			} else if ok {
				want &^= entity.Delete
			}
		}
		return authorizeAs(r, id, file, want, opened)
	})
}

// throughParent reports whether removing file from via, the directory the
// caller resolved it through, is allowed: via must hold an entry naming the
// file, read in the same snapshot as the decision, and mayRemove must allow
// the removal, the sticky rule included. A nil via, or one that is not a
// directory of the file's share holding it, grants nothing, so a caller
// cannot pass any directory it may write as the parent. The entry is looked
// for only once mayRemove allows the removal, so a caller it refuses pays no
// read. name is the entry's name in via, empty when the caller knows none; a
// named entry is one point read, the unnamed fallback scans.
func (f Files) throughParent(r kv.Reader, id entity.Identity, via entity.Handle, file entity.File, name []byte) (bool, error) {
	if len(via) == 0 {
		return false, nil
	}
	share, dirID, err := via.Parse()
	if err != nil || share != file.Share || dirID == file.ID {
		return false, nil
	}
	dir, err := fileIn(r, share, dirID)
	if errors.Is(err, entity.ErrStale) {
		return false, nil
	}
	if err != nil || !dir.IsDir() {
		return false, err
	}
	switch err := mayRemove(r, id, dir, file); {
	case err == nil:
		return f.names(r, dir, file, name)
	case merrs.IsAccessDeniedError(err) || denied(err):
		return false, nil
	default:
		return false, err
	}
}

// names reports whether dir has an entry naming file: a directory's one
// entry is in its parent until it is removed, and any other file's is the
// entry called name, whose key is its folded bytes under dir. An empty name
// is a caller that knows no entry name; it scans dir instead.
func (f Files) names(r kv.Reader, dir, file entity.File, name []byte) (bool, error) {
	if file.IsDir() {
		return file.Parent == dir.ID && file.Nlink > 0, nil
	}
	if len(name) == 0 {
		// decision: a caller with no name, such as a maximal-access question
		// that holds only a directory, still scans, as no key is known to
		// read; the delete and rename paths carry the entry's name and read
		// one key. Withdraw the scan once every caller names its entry.
		//
		// ponytail: the fallback reads O(entries) of dir. Give Granted's
		// callers a name, or index a file to the directories naming it, when
		// a no-name question over a large directory shows in a profile.
		prefix := entriesPrefix(dir.Share, dir.ID)
		for row, err := range r.Scan(prefix, nil) {
			if err != nil {
				return false, err
			}
			e, err := decodeEntry(dir.ID, row.Value)
			if err != nil {
				return false, err
			}
			if e.Child == file.ID {
				return true, nil
			}
		}
		return false, nil
	}
	b, err := f.s.bound(r, dir.Share)
	if err != nil {
		return false, err
	}
	key, err := b.entryKeyFor(dir.Share, dir.ID, name)
	if err != nil {
		return false, err
	}
	v, ok, err := get(r, key)
	if err != nil || !ok {
		return false, err
	}
	e, err := decodeEntry(dir.ID, v)
	if err != nil {
		return false, err
	}
	return e.Child == file.ID, nil
}

// Granted is the part of want the caller would be granted on the file, the
// share grant, the flags, the read-only marker and the file's ACL or mode
// applied as Authorize applies them, delete through via included. It
// refuses nothing: a right denied is left out.
func (f Files) Granted(ctx context.Context, id entity.Identity, h, via entity.Handle, want entity.AccessMask) (entity.AccessMask, error) {
	return f.granted(ctx, id, h, via, want, false)
}

// GrantedUnmarked is Granted as if the file did not hold the read-only marker,
// for the open that made the file: its rights are not judged against the
// marker its own create stored (RFC 17 §5.3).
func (f Files) GrantedUnmarked(ctx context.Context, id entity.Identity, h, via entity.Handle, want entity.AccessMask) (entity.AccessMask, error) {
	return f.granted(ctx, id, h, via, want, true)
}

func (f Files) granted(ctx context.Context, id entity.Identity, h, via entity.Handle, want entity.AccessMask, unmarked bool) (entity.AccessMask, error) {
	var got entity.AccessMask
	err := f.s.kv.View(ctx, func(r kv.Reader) error {
		want := want // each run decides delete afresh
		got = 0
		share, _, err := h.Parse()
		if err != nil {
			return err
		}
		_, file, err := resolveIn(r, share, h)
		if err != nil {
			return err
		}
		if unmarked {
			file.Flags &^= entity.FlagReadOnly
		}
		if want&entity.Delete != 0 {
			// Granted names no entry: a maximal-access caller holds the file
			// and its directory, not the name it was reached by.
			if ok, err := f.throughParent(r, id, via, file, nil); err != nil {
				return err
			} else if ok {
				got, want = entity.Delete, want&^entity.Delete
			}
		}
		rest, err := granted(r, id, file, want)
		got |= rest
		return err
	})
	return got, err
}

// granted is the part of want authorize would allow, each right decided as
// if asked on its own, from one read of the share grant and at most one of
// the ACL.
func granted(r kv.Reader, id entity.Identity, f entity.File, want entity.AccessMask) (entity.AccessMask, error) {
	if want == 0 {
		return 0, nil
	}
	access, err := grantFor(r, f.Share, id)
	if err != nil || access == entity.AccessNone {
		return 0, err
	}
	if id.ReadOnly != entity.NotNarrowed || access == entity.AccessRead {
		want &^= writeRights
	}
	want &^= flagsDenied(f)
	if f.IsReadOnly() && !f.IsDir() {
		want &^= entity.WriteData | entity.AppendData
	}
	return allowed(r, id, f, want, false)
}

// denied reports a refusal by the flags, which no caller overrides, or by a
// read-only narrowing.
func denied(err error) bool {
	var e *merrs.StoreError
	return errors.As(err, &e) && (e.Code == merrs.ErrPermissionDenied || e.Code == merrs.ErrReadOnly)
}

// authorize is the one check every operation makes against the file it acts
// on.
func authorize(r kv.Reader, id entity.Identity, f entity.File, want entity.AccessMask) error {
	return authorizeAs(r, id, f, want, false)
}

// authorizeThrough is authorize for a call that may come through an open: the
// open's grant then stands for the file's mode or ACL, whatever either says
// since (RFC 7 §7.2). It stands only for the file it was made on, and only for
// the rights it holds, privileged or not. The share grant and the file's flags
// still refuse. Its read-only marker does not: it was judged when the open was
// granted, which goes on writing (RFC 7 §7.9). A nil through is a call through
// none.
func authorizeThrough(r kv.Reader, id entity.Identity, f entity.File, want entity.AccessMask, through *entity.OpenGrant) error {
	if through == nil {
		return authorize(r, id, f, want)
	}
	if err := grantAllows(r, id, f.Share, want); err != nil {
		return err
	}
	if err := flagsAllow(f, want); err != nil {
		return err
	}
	return givenBy(through, f, want)
}

// givenBy refuses want of f that the grant through does not hold, or holds of
// another file; nil, a call through no open, is refused nothing here.
func givenBy(through *entity.OpenGrant, f entity.File, want entity.AccessMask) error {
	if through != nil && (through.File != f.ID || through.Granted&want != want) {
		return merrs.NewAccessDeniedError("the open was not granted the access asked")
	}
	return nil
}

// AuthorizeThrough decides want of the file h through an open whose grant is
// g, as ACL and SetAttrs decide it.
func (f Files) AuthorizeThrough(ctx context.Context, id entity.Identity, h entity.Handle, g entity.OpenGrant, want entity.AccessMask) error {
	return f.s.kv.View(ctx, func(r kv.Reader) error {
		share, _, err := h.Parse()
		if err != nil {
			return err
		}
		_, file, err := resolveIn(r, share, h)
		if err != nil {
			return err
		}
		return authorizeThrough(r, id, file, want, &g)
	})
}

// authorizeAs is authorize, its mode or ACL check granting the file's owner
// its data rights when opened is set, as AuthorizeOpened says.
func authorizeAs(r kv.Reader, id entity.Identity, f entity.File, want entity.AccessMask, opened bool) error {
	if err := grantAllows(r, id, f.Share, want); err != nil {
		return err
	}
	if err := flagsAllow(f, want); err != nil {
		return err
	}
	if err := markerAllows(f, want); err != nil {
		return err
	}
	ok, err := allows(r, id, f, want, opened)
	if err != nil {
		return err
	}
	if !ok {
		return merrs.NewAccessDeniedError("the file's mode or ACL denies the access asked")
	}
	return nil
}

// grantAllows is the share grant's part of a check, which privilege never
// skips: no grant refuses everything, and a read-only one every write right.
func grantAllows(r kv.Reader, id entity.Identity, share entity.ShareID, want entity.AccessMask) error {
	access, err := grantFor(r, share, id)
	if err != nil {
		return err
	}
	switch {
	case access == entity.AccessNone:
		return merrs.NewAccessDeniedError("no grant on the share")
	case want&writeRights == 0:
	case id.ReadOnly != entity.NotNarrowed:
		return narrowed(id)
	case access == entity.AccessRead:
		return merrs.NewAccessDeniedError("the share grant is read-only")
	}
	return nil
}

// narrowed is the refusal of a write to a caller its share or a client rule
// holds to read-only: ErrReadOnly, a read-only file system, so the client
// reports the share's state and not a permission, as a read-only export
// answers EROFS. A read-only grant stays access denied: it is the user's own.
//
// decision: a narrowing is ErrReadOnly for every protocol, and SMB's status
// mapping is to answer it write-protected rather than access denied, as a
// Linux SMB client shows write-protected as a read-only file system. A
// maximal-access open is not refused it: Granted leaves the write rights out
// instead, so the file opens without them. If a Windows application is found
// that mishandles write-protected, answer access denied in SMB's mapping, not
// here, where NFS would lose its read-only answer too.
func narrowed(id entity.Identity) error {
	return &merrs.StoreError{Code: merrs.ErrReadOnly, Message: "read-only by its " + id.ReadOnly.String()}
}

// flagsAllow enforces immutable and append-only for every caller, privileged
// or not. An append-only file takes appends and no overwrite; an append-only
// directory takes new entries and loses none.
func flagsAllow(f entity.File, want entity.AccessMask) error {
	if want&flagsDenied(f) != 0 {
		return merrs.NewPermissionDeniedError("immutable or append-only " + f.ID.String())
	}
	return nil
}

// flagsDenied is the rights the file's immutable or append-only flag
// refuses.
func flagsDenied(f entity.File) entity.AccessMask {
	switch {
	case f.IsImmutable():
		return writeRights
	case f.IsAppendOnly():
		denied := entity.Delete | entity.DeleteChild | entity.WriteAttributes | entity.WriteACL |
			entity.WriteOwner | entity.WriteNamedAttrs
		if !f.IsDir() {
			denied |= entity.WriteData
		}
		return denied
	}
	return 0
}

// markerAllows enforces the read-only marker for every caller, privileged
// or not: a file holding it is refused write data and append, so an open for
// writing or overwriting it, and a write or truncate decided on its own call,
// are access denied, and Granted leaves both rights out (RFC 7 §7.9). An open
// granted either before the marker keeps it, in authorizeThrough, and a change
// already decided is not asked again at its clear of setuid and setgid (see
// ClearSetIDOpened). On a directory those rights add entries, and the marker
// leaves them. Delete is not taken away here, since an open asking delete to
// rename the file is allowed: the marker's refusal of a delete is the delete's
// own, markedDelete's (RFC 19 §3.1, step 8).
func markerAllows(f entity.File, want entity.AccessMask) error {
	if f.IsReadOnly() && !f.IsDir() && want&(entity.WriteData|entity.AppendData) != 0 {
		return merrs.NewAccessDeniedError("the read-only marker refuses writing " + f.ID.String())
	}
	return nil
}

// markedDelete is the read-only marker's refusal of an unlink of f, a file
// or a directory: access denied with the marker as its cause, which the
// filesystem answers as ErrAccess with its cause ReadOnly, so a protocol
// answers a read-only delete apart from a denied one (RFC 7 §7.9). A rename
// over f is refused access denied with no cause, as no delete; a rename or
// link of f itself is allowed.
func markedDelete(f entity.File) error {
	return &merrs.StoreError{Code: merrs.ErrAccessDenied, Message: "the read-only marker refuses deleting " + f.ID.String(), Cause: entity.ErrReadOnlyMarker}
}

// allows is the file's own answer, after the grant and the flags: whether
// its ACL, or its mode when no ACL is stored, gives the caller every right in
// want. System security is given to an administrator alone, never for
// privilege, ownership or an entry; any other bit outside the entry rights is
// never given, and a want holding one is refused before the ACL is read.
func allows(r kv.Reader, id entity.Identity, f entity.File, want entity.AccessMask, opened bool) (bool, error) {
	if want&^(entity.EntryRights|entity.SystemSecurity) != 0 || want&entity.SystemSecurity != 0 && !id.Admin {
		return false, nil
	}
	got, err := allowed(r, id, f, want, opened)
	return got == want, err
}

// allowed is the part of want allows would give, each right decided as if
// asked on its own, reading the ACL once at most.
//
// ponytail: reads the ACL key on each check that read attributes alone does
// not answer, so a lookup costs one read more than its entry and file. Carry
// a has-ACL bit in the file record if path walks show it.
func allowed(r kv.Reader, id entity.Identity, f entity.File, want entity.AccessMask, opened bool) (entity.AccessMask, error) {
	want &= entity.EntryRights | entity.SystemSecurity
	if !id.Admin {
		want &^= entity.SystemSecurity
	}
	got := want & entity.SystemSecurity
	want &^= entity.SystemSecurity
	if id.Privileged {
		// Privilege skips the walk but runs nothing that no x bit makes
		// executable, as root's execute does.
		if !f.IsDir() && f.Mode&0o111 == 0 {
			want &^= entity.Execute
		}
		return got | want, nil
	}
	// decision: read attributes is granted to every caller before the ACL is
	// read, though RFC 19 §3.1's walk decides it under a stored ACL and §4.1
	// grants it through a mode bit on a file with none: internal/vfs reads a
	// file's record as the caller, asking read attributes, to act on it (an
	// open, I/O through an open, a lock, a create), so refusing it to a caller
	// with no mode bit, or by a stored ACL, would refuse those. The ACL a file
	// with no stored ACL shows is §4.1's, granting it only through a bit, so
	// this grant to every caller is one that ACL does not show. Overturned if
	// internal/vfs reads the record against the share grant alone and asks
	// read attributes only for the attributes it returns.
	got |= want & entity.ReadAttributes
	want &^= entity.ReadAttributes
	owner := id.Principal == f.Owner
	// decision: an access the client checked at its open, which the server
	// cannot tie to the open, is the owner's still whatever the mode or a
	// stored ACL says after it, as knfsd's NFSD_MAY_OWNER_OVERRIDE: a chmod
	// or ACL change must not lose an open descriptor. Only data is granted
	// here; the share, the flags and, but for the clear of setuid and setgid
	// (see ClearSetIDOpened), the read-only marker were judged before this, as
	// knfsd judges a read-only export and an immutable file before its owner
	// override.
	if opened && owner {
		data := entity.ReadData | entity.WriteData | entity.AppendData
		got |= want & data
		want &^= data
	}
	if want == 0 {
		return got, nil
	}
	acl, _, err := get(r, aclKey(f.Share, f.ID)) // nil when none is stored
	if err != nil {
		return 0, err
	}
	rest, err := storedGrants(id, f, acl, want)
	if err != nil {
		return 0, err
	}
	return got | rest, nil
}

// storedGrants is the part of want that the file's own record gives the
// caller: stored, its stored ACL's bytes, or its mode when nil, and the
// owner's implicit rights, which hold unless the ACL names owner rights.
func storedGrants(id entity.Identity, f entity.File, stored []byte, want entity.AccessMask) (entity.AccessMask, error) {
	var got entity.AccessMask
	owner := id.Principal == f.Owner
	if stored == nil {
		if owner {
			got |= want & ownerImplicit
			want &^= ownerImplicit
		}
		return got | want&modeAllows(id, f), nil
	}
	acl, err := decodeACL(stored)
	if err != nil {
		return 0, err
	}
	if owner && !acl.LimitsOwner() {
		got |= want & ownerImplicit
		want &^= ownerImplicit
	}
	return got | aclGranted(id, f, acl, want), nil
}

// listedRights are the rights a file must all grant its caller to be listed in
// a listing that hides what the caller cannot read.
const listedRights = entity.ReadData | entity.ReadAttributes | entity.ReadNamedAttrs | entity.ReadACL

// listedTo reports whether a listing that hides what the caller cannot read
// lists f, whose stored ACL is stored, nil for none, to a caller that is not
// privileged: whether the file grants it every one of listedRights. The listing's
// own check has decided the share grant, and no flag or narrowing withholds a
// right to read.
//
// decision: read attributes counts only where the file's ACL or mode grants
// it. Granted answers it to every caller, for the filesystem's own reads of a
// record, and the directory's list right would imply it for each entry: by
// either, every entry would be listed to whoever may list the directory, and
// nothing hidden. Ask Granted instead once it answers read attributes from
// the file alone.
func listedTo(id entity.Identity, f entity.File, stored []byte) (bool, error) {
	got, err := storedGrants(id, f, stored, listedRights)
	return got == listedRights, err
}

// aclGrants reports whether the file's stored ACL gives the caller every
// right in want; a file with no stored ACL grants nothing this way.
func aclGrants(r kv.Reader, id entity.Identity, f entity.File, want entity.AccessMask) (bool, error) {
	b, ok, err := get(r, aclKey(f.Share, f.ID))
	if err != nil || !ok {
		return false, err
	}
	acl, err := decodeACL(b)
	if err != nil {
		return false, err
	}
	return aclAllows(id, f, acl, want), nil
}

// aclAllows reports whether the ACL gives the caller every right in want.
func aclAllows(id entity.Identity, f entity.File, acl entity.ACL, want entity.AccessMask) bool {
	return want != 0 && aclGranted(id, f, acl, want) == want
}

// aclGranted walks the ACL's effective entries in order: each right of want
// is decided by the first entry that names it for the caller, and a right no
// entry grants is denied. It returns the rights granted.
//
// decision: the evaluation is RFC 8881 §6.2.1's ordered allow and deny walk.
// The RFC that will own ACL semantics is not written; replace this with its
// rule once it is.
func aclGranted(id entity.Identity, f entity.File, acl entity.ACL, want entity.AccessMask) entity.AccessMask {
	var got entity.AccessMask
	undecided := want
	for _, e := range acl.Entries {
		if !e.Effective() || !applies(id, f, e) {
			continue
		}
		hit := e.Mask & undecided
		if hit == 0 {
			continue
		}
		if e.Type != entity.ACEDeny {
			got |= hit
		}
		if undecided &^= hit; undecided == 0 {
			break
		}
	}
	return got
}

// applies reports whether entry e names the caller. A principal the caller
// holds deny-only makes a deny entry naming it match and an allow entry
// naming it miss, even where matches would answer it: counted as a group, it
// would grant what the proof withheld (RFC 19 §2.3).
//
// decision: an allow entry misses a deny-only principal even when the
// caller also lists it in Groups. Resolution never builds such a caller,
// keeping the lists disjoint; the guard keeps a caller built any other way
// failing closed. Drop it only if Identity's construction enforces the split.
func applies(id entity.Identity, f entity.File, e entity.ACE) bool {
	held := holdsDenyOnly(id, f, e.Who)
	if e.Type == entity.ACEDeny {
		return held || matches(id, f, e.Who)
	}
	return !held && matches(id, f, e.Who)
}

// holdsDenyOnly reports whether the caller holds who deny-only: who itself,
// or GROUP@ when the file's group is one.
func holdsDenyOnly(id entity.Identity, f entity.File, who entity.Principal) bool {
	if who == entity.OwnerGroup {
		who = f.Group
	}
	return !who.IsZero() && slices.Contains(id.DenyOnly, who)
}

// matches reports whether an entry naming who applies to the caller. The
// well-known principals are matched by the identity's fields, never by
// privilege: a privileged caller skips the walk. SYSTEM, CREATOR OWNER and
// CREATOR GROUP match no caller, nor does a special principal with no number
// above, whose allow grants nothing and whose deny is refused when stored.
func matches(id entity.Identity, f entity.File, who entity.Principal) bool {
	switch who {
	case entity.Owner, entity.OwnerRights:
		return id.Principal == f.Owner
	case entity.OwnerGroup:
		return id.InGroup(f.Group)
	case entity.Everyone, entity.Network:
		return true
	case entity.AuthenticatedUsers, entity.BuiltinUsers:
		return id.Authenticated
	case entity.Administrators:
		return id.Admin
	case entity.AnonymousPrincipal, entity.RootPrincipal:
		return id.Principal == who // not one who only holds its gid
	}
	switch {
	case who.IsGroup():
		return id.InGroup(who)
	case who.Kind == entity.PrincipalSpecial:
		return false
	}
	return id.Principal == who
}

// modeAllows is what the file's mode grants this caller: what the owner's
// bits grant to its owner, the group's to a member of its group, the
// others' to the rest, so the decision is the walk of the ACL the file shows
// (RFC 19 §4.1). A caller holding the file's group deny-only is matched
// by that ACL's deny GROUP@ and not its allow GROUP@, so it gets the others'
// bits less what the group's lack.
func modeAllows(id entity.Identity, f entity.File) entity.AccessMask {
	rights := func(shift uint) entity.AccessMask { return entity.ModeRights(f.Mode>>shift&7, f.IsDir()) }
	switch {
	case id.Principal == f.Owner:
		return rights(6)
	case holdsDenyOnly(id, f, entity.OwnerGroup):
		return rights(0) & rights(3)
	case id.InGroup(f.Group):
		return rights(3)
	}
	return rights(0)
}

// mayRemove decides whether the caller may remove the entry naming child
// from d, a decision about two files: delete on the file or delete-a-child
// on the directory, as RFC 8881 has it. In a sticky directory, whether or
// not it has a stored ACL, only the file's owner, the directory's owner or a
// privileged caller may. Neither an immutable or append-only file nor one in such a directory
// loses a name, whoever asks. Like every change to a directory's entries,
// it needs search on the directory too, as POSIX asks both w and x.
//
// decision: search is required of an SMB caller as well, though Windows
// grants every user the privilege to bypass traverse checking. A share's
// default ACLs grant traverse wherever they grant a change, so the rule
// costs nothing there; revisit if an SMB client is refused a change it
// could make on Windows.
func mayRemove(r kv.Reader, id entity.Identity, d, child entity.File) error {
	if err := removable(r, id, d, child); err != nil {
		return err
	}
	if ok, err := allows(r, id, d, entity.Execute, false); err != nil {
		return err
	} else if !ok {
		return merrs.NewAccessDeniedError("no search permission on the directory")
	}
	onDir, err := allows(r, id, d, entity.DeleteChild, false)
	if err != nil {
		return err
	}
	onFile := false
	if !onDir {
		if onFile, err = allows(r, id, child, entity.Delete, false); err != nil {
			return err
		}
	}
	if !onDir && !onFile {
		return merrs.NewAccessDeniedError("neither delete on the file nor delete-a-child on the directory")
	}
	return sticky(id.Principal, id.Privileged, d, child)
}

// sticky refuses who the removal of child from d, a sticky directory, unless
// who owns either or is privileged.
func sticky(who entity.Principal, privileged bool, d, child entity.File) error {
	if d.Mode&entity.ModeSticky != 0 && !privileged && who != child.Owner && who != d.Owner {
		return merrs.NewAccessDeniedError("sticky directory: only an owner removes")
	}
	return nil
}

// mayUnlink is mayRemove for an unlink or a rename that may come through an open: the
// open's grant then stands for every right mayRemove walks, decided when the
// open was made, so neither the file nor the directory is asked again (RFC 7
// §7.2, §7.7). It stands only for the file it was granted on, in the
// directory the open is resolved through, and only when it holds delete,
// privileged or not. What no grant outlives still refuses (removable), and so
// does the sticky rule: a file's own ACL grants an open delete whatever the
// directory's mode, and only an owner removes from a sticky one. Privilege is
// the open's, not id's, which a caller may hold for its lookups alone.
func mayUnlink(r kv.Reader, id entity.Identity, d, child entity.File, through *entity.OpenGrant) error {
	if through == nil {
		return mayRemove(r, id, d, child)
	}
	share, via, err := through.Via.Parse()
	if err != nil || share != d.Share || via != d.ID || through.File != child.ID {
		return merrs.NewAccessDeniedError("the open's grant is on another entry")
	}
	if through.Granted&entity.Delete == 0 {
		return merrs.NewAccessDeniedError("the open was not granted delete")
	}
	if err := removable(r, id, d, child); err != nil {
		return err
	}
	return sticky(id.Principal, through.Privileged, d, child)
}

// AuthorizeUnlink decides the removal of the file h from the directory via,
// through an open whose grant is g, as Unlink decides it.
func (f Files) AuthorizeUnlink(ctx context.Context, id entity.Identity, h, via entity.Handle, g entity.OpenGrant) error {
	return f.s.kv.View(ctx, func(r kv.Reader) error {
		share, _, err := h.Parse()
		if err != nil {
			return err
		}
		_, child, err := resolveIn(r, share, h)
		if err != nil {
			return err
		}
		_, d, err := resolveIn(r, share, via)
		if err != nil {
			return err
		}
		return mayUnlink(r, id, d, child, &g)
	})
}

// removable is the part of mayRemove that an open's grant does not outlive:
// the caller's access to the share, and the flags of the file and of its
// directory.
func removable(r kv.Reader, id entity.Identity, d, child entity.File) error {
	access, err := grantFor(r, d.Share, id)
	if err != nil {
		return err
	}
	switch {
	case access == entity.AccessNone:
		return merrs.NewAccessDeniedError("no grant on the share")
	case id.ReadOnly != entity.NotNarrowed:
		return narrowed(id)
	case access < entity.AccessReadWrite:
		return merrs.NewAccessDeniedError("the share grant does not allow removal")
	}
	for _, f := range []entity.File{d, child} {
		if f.IsImmutable() || f.IsAppendOnly() {
			return merrs.NewPermissionDeniedError("immutable or append-only " + f.ID.String())
		}
	}
	return nil
}
