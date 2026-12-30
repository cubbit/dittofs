package metadata

import (
	"bytes"
	"context"
	"errors"
	"iter"
	"maps"
	"slices"
	"time"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	merrs "github.com/cubbit/dittofs/pkg/metadata/errors"
	"github.com/cubbit/dittofs/pkg/metadata/kv"
	"github.com/cubbit/dittofs/pkg/metadata/kv/keys"
)

// Bounds on a file's xattrs, so the release that deletes them stays one
// bounded transaction: RFC 13's limits table defaults, a value of 64 KiB and
// 1024 xattrs a file.
//
// decision: 1024 names of up to 255 bytes can exceed Linux's 64 KiB
// XATTR_LIST_MAX, so listxattr(2) on such a file answers E2BIG; the count is
// RFC 13's, and shares do not tune the bounds yet.
//
// ponytail: fixed here; they are share settings once settings reach the
// namespace.
const (
	maxXattrValue = 64 << 10
	maxXattrs     = 1024
)

// changed stamps a change of f: Change advances to the later of now and
// just past its current value, so a clock behind the last writer's never
// moves it back, and Version is drawn above the file's.
func changed(tx kv.Txn, f *entity.File) {
	f.Change = entity.ServerTime(tx.Now(), f.Change)
	f.Version = nextFileVersion(tx, f.Version)
}

// SetAttrs changes the attributes a names. Only a privileged caller changes
// the immutable and append-only flags, or gives the file to another; a caller
// holding change the owner may set the owner to itself and, like the owner,
// the group to one the caller is in. The owner also changes the mode and the
// times, and a caller holding write the ACL the mode's permission bits: never
// setuid or setgid on a non-directory, and never the sticky bit, which it
// neither sets nor clears.
// A chmod on a file with a stored ACL merges into the ACL, and both are
// written together.
//
// modeMask, when set, makes a's mode apply only to the bits it names, the
// stored mode keeping the rest, as a chmod of those bits, but for a setuid or
// setgid that the change puts in effect for more callers and its caller may not
// set (RFC 7 §2.4): a zero mask changes none. acl, when set, is applied with a
// in this one transaction (RFC 7 §2.6): the parts it names replace the stored
// ones and every other part is kept. A set naming the access list asks write
// the ACL, stores the list as sent and the mode it implies for the owner the
// change leaves, and takes only setuid, setgid and sticky from a's mode. A set
// naming the audit list asks the system-security right, with write the ACL in
// the caller's share grant (RFC 19 §3.5). A set naming the fold is folded
// against the owner and group the change leaves (entity.ACLSet.Folded).
//
// decision: a non-owner holding write the ACL may chmod, though RFC 19 §4.1
// refuses a non-owner's mode set ErrPerm: SetACL already lets it set the
// permission bits, and the special bits are kept from it as above. Refuse it
// ErrPerm, or amend RFC 7 §7.4 and RFC 19 §4.1, once one is agreed.
//
// A change that names sparse on a directory, whose content is no byte range,
// is refused an is-a-directory error, whichever way a mask names it.
//
// A size change is refused: it goes through an existence commit, which
// needs the write path.
//
// An explicit Modify is written to the record here, and a pending write's
// existence commit keeps the later of it and the write's mtime, so a caller
// setting it commits the file's pending existence first, as the filesystem's
// SetAttr does.
//
// through is the grant of the open the change comes through, nil for none: it
// decides the whole change in place of the file's mode or ACL, and its
// privilege in place of id's (RFC 7 §7.2, RFC 19 §3.5).
func (f Files) SetAttrs(ctx context.Context, id entity.Identity, h entity.Handle, a entity.Attrs, modeMask *uint32, acl *entity.ACLSet, through *entity.OpenGrant) (entity.File, error) {
	return f.setAttrs(ctx, id, h, a, modeMask, acl, through, false)
}

// SetAttrsTruncating is SetAttrs for what a truncate changes beside the size,
// made by a caller whose truncate clears setuid and setgid (RFC 7 §9.6): it
// clears them too, but for those a's mode names, in the same transaction, so
// they are clear before the cut is staged. Group execute counts if the file had
// it or the change leaves it, which only the ACL a mode merges into can tell.
func (f Files) SetAttrsTruncating(ctx context.Context, id entity.Identity, h entity.Handle, a entity.Attrs, modeMask *uint32, acl *entity.ACLSet, through *entity.OpenGrant) (entity.File, error) {
	return f.setAttrs(ctx, id, h, a, modeMask, acl, through, true)
}

// setAttrs is SetAttrs, and SetAttrsTruncating where truncating says so.
func (f Files) setAttrs(ctx context.Context, id entity.Identity, h entity.Handle, a entity.Attrs, modeMask *uint32, acl *entity.ACLSet, through *entity.OpenGrant, truncating bool) (entity.File, error) {
	if through != nil {
		id.Privileged = through.Privileged
	}
	if a.Changes(entity.AttrSize) {
		return entity.File{}, merrs.NewInvalidArgumentError("a size change goes through the write path")
	}
	// decision: a mode mask with no mode to apply it to is refused, not
	// ignored, since RFC 7 §11.1 gives the mask a meaning only beside a's
	// mode. Ignore it if a protocol is found that sends one alone.
	if modeMask != nil && !a.Changes(entity.AttrMode) {
		return entity.File{}, merrs.NewInvalidArgumentError("a mode mask without a mode")
	}
	if a.FlagMask != nil && !a.Changes(entity.AttrFlags) {
		return entity.File{}, merrs.NewInvalidArgumentError("a flag mask without flags")
	}
	if acl != nil {
		if err := invalidACL(acl.Check()); err != nil {
			return entity.File{}, err
		}
	}
	var out entity.File
	err := f.s.kv.Update(ctx, func(tx kv.Txn) error {
		share, _, err := h.Parse()
		if err != nil {
			return err
		}
		_, file, err := resolveIn(tx, share, h)
		if err != nil {
			return err
		}
		// An ACL set alone asks only its own rights; with attributes beside
		// it, theirs too.
		if acl == nil || a.Mask != 0 {
			if err := mayChange(tx, id, file, a, through); err != nil {
				return err
			}
			if file.IsDir() && a.Names(entity.FlagSparse) {
				return merrs.NewIsDirectoryError(file.ID.String())
			}
		}
		if acl != nil {
			if err := maySet(tx, id, file, acl.Parts, through); err != nil {
				return err
			}
		}
		// A directory's unfolded deltas fold first, so a time set
		// explicitly here is not overtaken by a later delta's on read.
		//
		// ponytail: it folds every unfolded delta in this transaction,
		// unbounded; the primary's regular fold keeps them few. Fold only
		// those before the cut the transaction read when cuts land.
		stored := file.Version
		if file.IsDir() {
			if _, _, err := foldDeltas(tx, &file, -1); err != nil {
				return err
			}
		}
		// The bits a mode change names: its mask's, or all of them; none
		// without one. The clears below touch no other bit, so a mask changes
		// only its own (RFC 7 §2.6), but for those a truncate clears.
		var named uint32
		if a.Changes(entity.AttrMode) {
			named = entity.ModePerm
		}
		if modeMask != nil {
			a.Mode = file.Mode&^*modeMask | a.Mode&*modeMask
			named = *modeMask
		}
		next := file.Apply(a, tx.Now())
		if a.Changes(entity.AttrMode) && !file.IsDir() && next.Mode&named&entity.ModeSetgid != 0 && !id.Privileged && !id.InGroup(next.Group) {
			next.Mode &^= entity.ModeSetgid // a non-member cannot make a setgid program of a group it is not in
		}
		if a.Changes(entity.AttrMode) && !id.Privileged && id.Principal != file.Owner {
			// A write-ACL holder's chmod sets only the permission bits: one
			// who is not the owner cannot make a setuid or setgid program
			// that runs as the owner or the owner's group, nor set or clear
			// the sticky bit that keeps others' entries from it. A directory's
			// setuid and setgid pass as asked: it runs nothing, and its setgid
			// names the group new entries take.
			if !file.IsDir() {
				next.Mode &^= (entity.ModeSetuid | entity.ModeSetgid) & named
			}
			next.Mode = next.Mode&^entity.ModeSticky | file.Mode&entity.ModeSticky
		}
		// With a stored ACL a chmod merges into it, refused whole past the
		// entry limit, and the mode stored, as after a chown, is the one the
		// ACL implies for the file's owner, the special bits kept but for
		// those setIDRefused names (RFC 19 §4.3). A set naming the
		// access list stores the list as sent instead, so a mode sent beside
		// it merges nothing and gives only its special bits.
		if acl != nil || a.Changes(entity.AttrMode) || next.Owner != file.Owner {
			// A file with no stored ACL holds the list its mode implies,
			// defaulted (RFC 19 §4.1), which a set leaving the access list
			// unnamed keeps so (RFC 7 §2.6); one naming it makes the list
			// the client's, defaulted only if its flags say so.
			sent := acl != nil && acl.Parts&entity.ACLAccess != 0
			list := entity.ACLFromMode(next.Mode&entity.ModeRWX, file.IsDir())
			before := entity.ACLFromMode(file.Mode&entity.ModeRWX, file.IsDir())
			if !sent {
				list.Flags = entity.ACLDefaulted
			}
			b, has, err := get(tx, aclKey(share, file.ID))
			if err != nil {
				return err
			}
			if has {
				if list, err = decodeACL(b); err != nil {
					return err
				}
				before = list
			}
			if acl != nil {
				set, err := folded(tx, *acl, next)
				if err != nil {
					return err
				}
				list = set.Over(list)
			}
			merged := has && a.Changes(entity.AttrMode) && !sent
			if merged {
				if list = list.WithMode(next.Mode&entity.ModeRWX, next.Owner, file.IsDir()); !list.Fits() {
					return merrs.NewInvalidArgumentError("the merged ACL would hold more entries than an ACL may")
				}
			}
			if acl != nil || merged {
				if err := tx.Set(aclKey(share, file.ID), encodeACL(list)); err != nil {
					return err
				}
			}
			if has || acl != nil {
				next.Mode = next.Mode&^entity.ModeRWX | list.Mode(next.Owner)
			}
			next.Mode &^= setIDRefused(id, file, next, sent && !sameRunners(before, list))
		}
		if truncating {
			next.Mode &^= (file.Mode&^file.ClearSetID() | next.Mode&^next.ClearSetID()) &^ named
		}
		changed(tx, &next)
		out = next
		if err := chargeFile(tx, share, &file, &next); err != nil {
			return err
		}
		return putFile(tx, stored, next)
	})
	return out, err
}

// setIDRefused is the setuid and setgid that a change of was to next by id leaves
// in effect and id may not set, where the change gives execute: by a class of the
// mode that gains it, or by relisted, an access list set whose entries for execute
// are not the ones before. That makes a program of the file for more callers, as
// setting the bit does (RFC 7 §2.4). Setuid is in effect once anybody may execute
// the file, setgid once its group may: it marks mandatory locking until then. A
// directory runs nothing. A change of the owner or group leaves no setgid in
// effect, whoever makes it, by the mode the whole change leaves (RFC 7 §9.6).
func setIDRefused(id entity.Identity, was, next entity.File, relisted bool) uint32 {
	const execute, groupExecute = 0o111, 0o010
	given := next.Owner != was.Owner || next.Group != was.Group
	if next.IsDir() || !given && (id.Privileged || !relisted && next.Mode&^was.Mode&execute == 0) {
		return 0
	}
	var refused uint32
	if id.Principal != was.Owner && next.Mode&execute != 0 {
		refused |= entity.ModeSetuid
	}
	if (given || id.Principal != was.Owner || !id.InGroup(next.Group)) && next.Mode&groupExecute != 0 {
		refused |= entity.ModeSetgid
	}
	return refused
}

// sameRunners reports that a and b have the same effective entries for execute in
// the same order, so whoever may execute a file under one may under the other. The
// mode does not tell: its group bits show that some named principal has execute, and
// not which.
//
// decision: entries that only take execute away count as giving it. Whether they do
// depends on the groups of each caller, and the owner can set the bit again. Compare
// what each list grants if a tool is found that narrows such a program's list and
// needs its bit kept.
func sameRunners(a, b entity.ACL) bool {
	runners := func(l entity.ACL) (out []entity.ACE) {
		for _, e := range l.Entries {
			if e.Effective() && e.Mask&entity.Execute != 0 {
				out = append(out, entity.ACE{Type: e.Type, Who: e.Who})
			}
		}
		return out
	}
	return slices.Equal(runners(a), runners(b))
}

// OverwriteMarkers sets the markers of the file h names that mask names to what
// flags holds of them, for an open replacing the file's content: by the
// overwrite's right, write data and write attributes, not ownership (RFC 7
// §7.7). A mask naming any other flag, and a file with no content to replace,
// a directory or a symbolic link, are refused.
//
// decision: a method of its own, though RFC 7 §7.7 gives this right to SetAttrs
// through the open's grant, which SetAttrs does not take. Fold it into SetAttrs
// once that takes an OpenGrant.
func (f Files) OverwriteMarkers(ctx context.Context, id entity.Identity, h entity.Handle, flags, mask entity.FileFlags) (entity.File, error) {
	if mask&^entity.Markers != 0 {
		return entity.File{}, merrs.NewInvalidArgumentError("an overwrite replaces the markers alone")
	}
	var out entity.File
	err := f.s.kv.Update(ctx, func(tx kv.Txn) error {
		share, _, err := h.Parse()
		if err != nil {
			return err
		}
		_, file, err := resolveIn(tx, share, h)
		if err != nil {
			return err
		}
		switch {
		case file.IsDir():
			return merrs.NewIsDirectoryError(file.ID.String())
		case !file.HasContent():
			return merrs.NewInvalidArgumentError("an overwrite of a file with no content")
		}
		if err := authorize(tx, id, file, entity.WriteData|entity.WriteAttributes); err != nil {
			return err
		}
		out = file.Apply(entity.Attrs{}.WithFlagsIn(flags, mask), tx.Now())
		changed(tx, &out)
		return putFile(tx, file.Version, out)
	})
	return out, err
}

// folded is set as f, with the owner and group a change or a create leaves it,
// stores it (entity.ACLSet.Folded). No caller matches an owner or a group
// whose record is deleted, so no entry is folded into it.
func folded(r kv.Reader, set entity.ACLSet, f entity.File) (entity.ACLSet, error) {
	if set.Parts&entity.ACLFoldOwner == 0 {
		return set, nil
	}
	owner, err := living(r, f.Owner)
	if err != nil {
		return entity.ACLSet{}, err
	}
	group, err := living(r, f.Group)
	if err != nil {
		return entity.ACLSet{}, err
	}
	return set.Folded(owner, group), nil
}

// living is p, or the zero principal when p is a user, a group or a machine
// no record holds.
func living(r kv.Reader, p entity.Principal) (entity.Principal, error) {
	var ok bool
	var err error
	switch p.Kind {
	case entity.PrincipalSpecial:
		return p, nil
	case entity.PrincipalGroup:
		_, ok, err = groupIn(r, p)
	default:
		_, ok, err = userIn(r, p)
	}
	if err != nil || !ok {
		return entity.Principal{}, err
	}
	return p, nil
}

// invalidACL is the store's refusal of an ACL read or set entity refuses,
// an invalid argument wrapping err; nil for none.
func invalidACL(err error) error {
	if err == nil {
		return nil
	}
	return &merrs.StoreError{Code: merrs.ErrInvalidArgument, Message: err.Error(), Cause: err}
}

// maySet decides whether the caller may set the parts named of f's ACL
// (RFC 19 §3.5): the access list asks write the ACL; the audit list asks the
// system-security right, which no entry grants, with write the ACL allowed
// by the share grant and the file's flags, whatever the file's own ACL
// gives the caller. Through an open, its grant holds each right.
func maySet(r kv.Reader, id entity.Identity, f entity.File, parts entity.ACLParts, through *entity.OpenGrant) error {
	if parts&entity.ACLAccess != 0 {
		if err := authorizeThrough(r, id, f, entity.WriteACL, through); err != nil {
			return err
		}
	}
	if parts&entity.ACLAudit == 0 {
		return nil
	}
	if err := grantAllows(r, id, f.Share, entity.WriteACL); err != nil {
		return err
	}
	if err := flagsAllow(f, entity.WriteACL); err != nil {
		return err
	}
	return authorizeThrough(r, id, f, entity.SystemSecurity, through)
}

// JudgeOwnerChange refuses the owner and group a change a of f names that
// the caller may not set: a different owner other than the caller only by a
// privileged caller, a different group only by a privileged caller or by one in
// it. It reads nothing, so a caller may judge a change before charging the
// owner and group it names.
//
// decision: an unprivileged caller may set the owner to itself, taking the
// file, or the group to one it is in, though this reads nothing and so does
// not ask the change-the-owner right that RFC 7 §7.4 makes the condition of
// both: mayChange asks it of a caller other than f's owner, and
// mayChangeThrough of the open's grant. A caller of this alone, as the
// service's quota rehoming is, relies on the right being asked elsewhere, as
// the service asks it first (rightsOf). Ask it here, reading the ACL, once a
// path judges an owner change with this alone and no rights check.
func JudgeOwnerChange(id entity.Identity, f entity.File, a entity.Attrs) error {
	switch {
	case id.Privileged:
		return nil
	case a.Changes(entity.AttrOwner) && a.Owner != f.Owner && a.Owner != id.Principal:
		return merrs.NewPrivilegeRequiredError("change owner")
	case a.Changes(entity.AttrGroup) && a.Group != f.Group && !id.InGroup(a.Group):
		return merrs.NewPermissionDeniedError("change group")
	}
	return nil
}

// mayChange decides whether the caller may make the attribute change a,
// through an open whose grant is through, or through none for nil.
func mayChange(r kv.Reader, id entity.Identity, f entity.File, a entity.Attrs, through *entity.OpenGrant) error {
	// Every change is a write to the share, which a read-only grant refuses
	// before any privilege below is considered.
	if err := grantAllows(r, id, f.Share, entity.WriteAttributes); err != nil {
		return err
	}
	const locked = entity.FlagImmutable | entity.FlagAppendOnly
	turned := a.FlagsOver(f.Flags) ^ f.Flags
	if f.Flags&locked != 0 {
		// The one change such a file accepts, from anyone, is a privileged
		// caller setting or clearing those two flags.
		if a.Mask != entity.AttrFlags || turned&^locked != 0 {
			return merrs.NewPermissionDeniedError("immutable or append-only " + f.ID.String())
		}
		if !id.Privileged {
			return merrs.NewPrivilegeRequiredError("clear immutable or append-only")
		}
		return givenBy(through, f, entity.WriteAttributes)
	}
	if through != nil {
		return mayChangeThrough(r, id, f, a, through)
	}
	if id.Privileged {
		return nil
	}
	owner := id.Principal == f.Owner
	if a.Changes(entity.AttrMode) && !owner {
		// A chmod asks write the ACL, which the owner holds implicitly and
		// an entry can grant to another.
		if err := authorize(r, id, f, entity.WriteACL); err != nil {
			return err
		}
		if a.Mask &^= entity.AttrMode; a.Mask == 0 {
			return nil
		}
	}
	if err := JudgeOwnerChange(id, f, a); err != nil {
		return err
	}
	const owners = entity.AttrOwner | entity.AttrGroup
	if a.Mask&owners != 0 && !owner {
		// A non-owner's chown or chgrp asks change the owner (RFC 19 §3.1),
		// which one may hold without write attributes. What goes with it is
		// judged as it is on its own.
		if err := authorize(r, id, f, entity.WriteOwner); err != nil {
			return err
		}
		if a.Mask &^= owners; a.Mask == 0 {
			return nil
		}
	}
	// A writer sets the access and modify times to the server's on write
	// data alone, as utimensat's UTIME_NOW allows (RFC 7 §7.7); one refused
	// write data is judged as for a time it gives, and a change naming any
	// time the client gives, beside a server's or alone, asks what that
	// time asks.
	if a.OnlyServerTimes() {
		err := authorize(r, id, f, entity.WriteData)
		if err == nil || !merrs.IsAccessDeniedError(err) && !denied(err) {
			return err
		}
	}
	switch {
	case turned&locked != 0:
		return merrs.NewPrivilegeRequiredError("set or clear immutable or append-only")
	case a.Mask != 0 && !owner:
		if a.Mask&^times != 0 {
			return merrs.NewPermissionDeniedError("only the owner changes the mode or flags")
		}
		// A non-owner sets a time it gives only through write attributes
		// an ACL entry grants; one that a mode bit grants allows no set of
		// a time the client gives.
		ok, err := aclGrants(r, id, f, entity.WriteAttributes)
		if err != nil {
			return err
		}
		if !ok {
			return merrs.NewPermissionDeniedError("only the owner, or write attributes in an ACL, changes the times")
		}
	}
	return authorize(r, id, f, entity.WriteAttributes)
}

// mayChangeThrough is mayChange's decision on a change made through an open:
// its grant holds change the owner for an owner or a group, write the ACL for a
// mode and write attributes for the rest, but for the times set to the server's
// alone, which write data gives too (RFC 7 §7.7). What a right does not give
// keeps its rule: whom the owner and the group may be set to, and that only a
// privileged caller changes the two locking flags.
func mayChangeThrough(r kv.Reader, id entity.Identity, f entity.File, a entity.Attrs, through *entity.OpenGrant) error {
	var want entity.AccessMask
	if a.Mask&(entity.AttrOwner|entity.AttrGroup) != 0 {
		want |= entity.WriteOwner
	}
	if a.Changes(entity.AttrMode) {
		want |= entity.WriteACL
	}
	rest := a
	rest.Mask &^= entity.AttrOwner | entity.AttrGroup | entity.AttrMode
	switch {
	case rest.Mask == 0:
	case rest.OnlyServerTimes() && through.Granted&entity.WriteData != 0:
		want |= entity.WriteData
	default:
		want |= entity.WriteAttributes
	}
	if err := authorizeThrough(r, id, f, want, through); err != nil {
		return err
	}
	const locked = entity.FlagImmutable | entity.FlagAppendOnly
	switch {
	case id.Privileged:
		return nil
	case (a.FlagsOver(f.Flags)^f.Flags)&locked != 0:
		return merrs.NewPrivilegeRequiredError("set or clear immutable or append-only")
	}
	return JudgeOwnerChange(id, f, a)
}

// times are the attributes a non-owner may set with write attributes from
// an ACL entry.
const times = entity.AttrBirth | entity.AttrAccess | entity.AttrModify | entity.AttrAccessNow | entity.AttrModifyNow

// AccessMove is a file's access time as a read moved it.
type AccessMove struct {
	File entity.Handle
	To   time.Time
}

// MoveAccess stores the access times reads moved, for a caller that judged
// each read, as many in a transaction as the backend's limits allow. It only
// moves a file's time later, so one the store has since moved past is left,
// and it skips a file that is gone. It stamps no Change and draws no Version,
// since a read changes nothing a client caches, and keeps the
// exclusive-create verifier, which only a SetAttrs clears.
func (f Files) MoveAccess(ctx context.Context, moves []AccessMove) error {
	for batch := range slices.Chunk(moves, f.s.k) {
		if err := f.s.kv.Update(ctx, func(tx kv.Txn) error { return moveAccess(tx, batch) }); err != nil {
			return err
		}
	}
	return nil
}

func moveAccess(tx kv.Txn, moves []AccessMove) error {
	for _, m := range moves {
		share, id, err := m.File.Parse()
		if err != nil {
			return err
		}
		file, err := fileIn(tx, share, id)
		if errors.Is(err, entity.ErrStale) {
			continue
		}
		if err != nil {
			return err
		}
		if !m.To.After(file.Access) {
			continue
		}
		file.Access = m.To
		if err := putFile(tx, file.Version, file); err != nil {
			return err
		}
	}
	return nil
}

// ClearSetID clears setuid and setgid on a regular file, as an unprivileged
// caller's write clears them, and changes nothing else: unlike a chmod, it
// merges nothing into a stored ACL. It asks the right of the change that
// clears them: write data admits a change anywhere, and append data alone
// one that only appends, starting at or past the size, as appends says. A
// file with neither bit is left as it is.
func (f Files) ClearSetID(ctx context.Context, id entity.Identity, h entity.Handle, appends bool) (entity.File, error) {
	return f.clearSetID(ctx, id, h, appends, func(tx kv.Reader, file entity.File, want entity.AccessMask) error {
		return authorize(tx, id, file, want)
	})
}

// ClearSetIDOpened is ClearSetID for a change the client checked at its open,
// as AuthorizeOpened is for the access itself: the file's owner clears setuid
// and setgid whatever the mode or a stored ACL says, since the write or
// truncate that clears them was allowed on that same access, and a chmod after
// the open must not turn it into a refusal. Where the change comes through an
// open whose grant is through, not nil, that grant decides instead, whoever
// owns the file. Its write data admits an append too (RFC 14 §2.2), also to an
// append-only file, which refuses write data itself.
//
// decision: unlike AuthorizeOpened it does not ask the read-only marker, which
// is read when the access is decided (RFC 7 §7.9): the caller has decided the
// change, on the open's grant or on the file, and a marker set since an open
// does not refuse a write through it. It holds while every caller decides the
// change first, the file locked against a change of its marker until the clear;
// ask the marker here if one does not.
func (f Files) ClearSetIDOpened(ctx context.Context, id entity.Identity, h entity.Handle, appends bool, through *entity.OpenGrant) (entity.File, error) {
	return f.clearSetID(ctx, id, h, appends, func(tx kv.Reader, file entity.File, want entity.AccessMask) error {
		if through == nil {
			file.Flags &^= entity.FlagReadOnly
			return authorizeAs(tx, id, file, want, true)
		}
		g := *through
		if g.Granted&entity.WriteData != 0 {
			g.Granted |= entity.AppendData
		}
		return authorizeThrough(tx, id, file, want, &g)
	})
}

// clearSetID is ClearSetID with the access judged by may.
func (f Files) clearSetID(ctx context.Context, id entity.Identity, h entity.Handle, appends bool, may func(kv.Reader, entity.File, entity.AccessMask) error) (entity.File, error) {
	var out entity.File
	err := f.s.kv.Update(ctx, func(tx kv.Txn) error {
		share, _, err := h.Parse()
		if err != nil {
			return err
		}
		_, file, err := resolveIn(tx, share, h)
		if err != nil {
			return err
		}
		err = may(tx, file, entity.WriteData)
		if appends && (merrs.IsAccessDeniedError(err) || denied(err)) {
			err = may(tx, file, entity.AppendData)
		}
		if err != nil {
			return err
		}
		out = file
		m := file.ClearSetID()
		if m == file.Mode {
			return nil
		}
		was := file.Version
		file.Mode = m
		changed(tx, &file)
		out = file
		return putFile(tx, was, file)
	})
	return out, err
}

// ACL is the parts named of the file's access-control list, and nothing
// else (RFC 7 §2.6): the stored one, or the one its mode implies. The access
// list asks read the ACL; the audit list asks the system-security right,
// which alone suffices to read it, ACLAudit refused without it and
// ACLAuditIfHeld leaving the list out. ACLListFlags adds the flags of each
// list returned. Through an open, whose grant is through, the grant holds each
// right in place of the file's mode or ACL; nil is a read through none. The
// view's owner and group are the file's in the same read, and ask no right of
// their own.
func (f Files) ACL(ctx context.Context, id entity.Identity, h entity.Handle, parts entity.ACLParts, through *entity.OpenGrant) (entity.ACLView, error) {
	if err := invalidACL(parts.CheckRead()); err != nil {
		return entity.ACLView{}, err
	}
	var out entity.ACLView
	err := f.s.kv.View(ctx, func(r kv.Reader) error {
		share, _, err := h.Parse()
		if err != nil {
			return err
		}
		_, file, err := resolveIn(r, share, h)
		if err != nil {
			return err
		}
		if parts&entity.ACLAccess != 0 {
			if err := authorizeThrough(r, id, file, entity.ReadACL, through); err != nil {
				return err
			}
		}
		audit := false
		if parts&(entity.ACLAudit|entity.ACLAuditIfHeld) != 0 {
			switch err := authorizeThrough(r, id, file, entity.SystemSecurity, through); {
			case err == nil:
				audit = true
			case parts&entity.ACLAudit != 0 || !merrs.IsAccessDeniedError(err):
				return err
			}
		}
		acl, err := aclOf(r, file)
		if err != nil {
			return err
		}
		flags := parts&entity.ACLListFlags != 0
		out = entity.ACLView{Owner: file.Owner, Group: file.Group}
		if parts&entity.ACLAccess != 0 {
			out.ACL.Entries = acl.Entries
			if flags {
				out.ACL.Flags = acl.Flags
			}
		}
		if audit {
			out.ACL.Audit = acl.Audit
			if flags {
				out.ACL.AuditFlags = acl.AuditFlags
			}
		}
		return nil
	})
	return out, err
}

// aclOf is f's stored ACL, or, where none is stored, the one its mode
// implies, which carries the defaulted flag (RFC 19 §4.1).
func aclOf(r kv.Reader, f entity.File) (entity.ACL, error) {
	b, ok, err := get(r, aclKey(f.Share, f.ID))
	if err != nil || !ok {
		acl := entity.ACLFromMode(f.Mode&entity.ModeRWX, f.IsDir())
		acl.Flags = entity.ACLDefaulted
		return acl, err
	}
	return decodeACL(b)
}

// SetACL stores an ACL whole, both lists and their flags, and the mode it
// implies, in one transaction, so the two always agree. Setuid, setgid and
// sticky are kept from the file, but for the ones a set through SetAttrs
// clears. It is refused as a set naming every part would be
// (entity.ACLSet.Check), and asks write the ACL alone, not the
// system-security right the audit list asks of a client: a client's set
// goes through SetAttrs, which asks each part's own.
func (f Files) SetACL(ctx context.Context, id entity.Identity, h entity.Handle, acl entity.ACL) (entity.File, error) {
	if err := invalidACL(entity.ACLSet{ACL: acl, Parts: entity.ACLAccess | entity.ACLAudit | entity.ACLListFlags}.Check()); err != nil {
		return entity.File{}, err
	}
	acl = acl.Stored()
	var out entity.File
	err := f.s.kv.Update(ctx, func(tx kv.Txn) error {
		share, _, err := h.Parse()
		if err != nil {
			return err
		}
		_, file, err := resolveIn(tx, share, h)
		if err != nil {
			return err
		}
		if err := authorize(tx, id, file, entity.WriteACL); err != nil {
			return err
		}
		before, err := aclOf(tx, file)
		if err != nil {
			return err
		}
		was := file
		file.Mode = file.Mode&^entity.ModeRWX | acl.Mode(file.Owner)
		file.Mode &^= setIDRefused(id, was, file, !sameRunners(before, acl))
		changed(tx, &file)
		if err := tx.Set(aclKey(share, file.ID), encodeACL(acl)); err != nil {
			return err
		}
		out = file
		return putFile(tx, was.Version, file)
	})
	return out, err
}

// Xattrs lists a file's xattrs in name order.
func (f Files) Xattrs(ctx context.Context, id entity.Identity, h entity.Handle) iter.Seq2[entity.Xattr, error] {
	return func(yield func(entity.Xattr, error) bool) {
		var xs []entity.Xattr
		err := f.viewXattrs(ctx, id, h, func(r kv.Reader, file entity.File) (err error) {
			xs, err = xattrsOf(r, file)
			return err
		})
		if err != nil {
			yield(entity.Xattr{}, err)
			return
		}
		for _, x := range xs {
			if !yield(x, nil) {
				return
			}
		}
	}
}

// viewXattrs runs fn over h's file in one snapshot, once id may read its
// xattrs. As a View, it may run fn more than once.
func (f Files) viewXattrs(ctx context.Context, id entity.Identity, h entity.Handle, fn func(kv.Reader, entity.File) error) error {
	return f.s.kv.View(ctx, func(r kv.Reader) error {
		share, _, err := h.Parse()
		if err != nil {
			return err
		}
		_, file, err := resolveIn(r, share, h)
		if err != nil {
			return err
		}
		if err := authorize(r, id, file, entity.ReadNamedAttrs); err != nil {
			return err
		}
		return fn(r, file)
	})
}

// XattrSizes lists a file's xattrs whose names sort after after, all of them
// where it is nil, in name order and without their values. It stops once the
// names and values of those listed pass room bytes, the last one of them
// included, and more is whether it did, so that others may be left.
//
// ponytail: a value is read to learn its length, one at a time. Keep the
// length beside the name once a profile shows files that hold many large ones.
func (f Files) XattrSizes(ctx context.Context, id entity.Identity, h entity.Handle, after []byte, room int) (xs []entity.XattrSize, more bool, err error) {
	err = f.viewXattrs(ctx, id, h, func(r kv.Reader, file entity.File) error {
		xs, more = nil, false
		prefix, left := xattrsPrefix(file.Share, file.ID), room
		var from []byte
		if after != nil {
			from = xattrKey(file.Share, file.ID, after)
		}
		for row, err := range r.Scan(prefix, from) {
			if err != nil {
				return err
			}
			name, _, err := keys.ReadString(row.Key[len(prefix):])
			if err != nil {
				return err
			}
			v, err := xattrValue(row.Value)
			if err != nil {
				return err
			}
			xs = append(xs, entity.XattrSize{Name: bytes.Clone(name), Size: len(v)})
			left -= len(name) + len(v)
			if more = left < 0; more {
				return nil
			}
		}
		return nil
	})
	return xs, more, err
}

// xattrBatch is how many values XattrValues reads at once, and so how many
// that have outgrown their Size it can hold before it leaves them out.
const xattrBatch = 16

// XattrValues answers the xattrs of a file that want names, in want's order
// and from one snapshot, without those the file does not hold and those whose
// value is longer than want's Size: so it answers no more bytes than want
// counts, and a short answer tells its caller the file changed since the
// listing want is from.
func (f Files) XattrValues(ctx context.Context, id entity.Identity, h entity.Handle, want []entity.XattrSize) (xs []entity.Xattr, err error) {
	err = f.viewXattrs(ctx, id, h, func(r kv.Reader, file entity.File) error {
		xs = nil
		for batch := range slices.Chunk(want, xattrBatch) {
			ks := make([][]byte, len(batch))
			for i, x := range batch {
				ks[i] = xattrKey(file.Share, file.ID, x.Name)
			}
			vs, err := r.GetMany(ks)
			if err != nil {
				return err
			}
			for i, b := range vs {
				if b == nil {
					continue
				}
				v, err := xattrValue(b)
				if err != nil {
					return err
				}
				if len(v) <= batch[i].Size {
					xs = append(xs, entity.Xattr{File: file.ID, Name: batch[i].Name, Value: v})
				}
			}
		}
		return nil
	})
	return xs, err
}

func xattrsOf(r kv.Reader, f entity.File) ([]entity.Xattr, error) {
	prefix := xattrsPrefix(f.Share, f.ID)
	var xs []entity.Xattr
	for row, err := range r.Scan(prefix, nil) {
		if err != nil {
			return nil, err
		}
		name, _, err := keys.ReadString(row.Key[len(prefix):])
		if err != nil {
			return nil, err
		}
		x, err := decodeXattr(f.ID, name, row.Value)
		if err != nil {
			return nil, err
		}
		xs = append(xs, x)
	}
	return xs, nil
}

// CheckXattr refuses an xattr whose name or value the store would not set,
// each with an error of its own (RFC 17 §4.3), in this order: an empty name
// or one holding a NUL ErrInvalidName, a name past maxNameBytes
// ErrNameTooLong, a value past maxXattrValue ErrXattrTooBig. Exported so the
// service judges them before a set's mode, as SetXattr judges them before
// the file.
func CheckXattr(x entity.Xattr) error {
	if len(x.Name) == 0 || bytes.IndexByte(x.Name, 0) >= 0 {
		return entity.ErrInvalidName
	}
	if len(x.Name) > maxNameBytes {
		return entity.ErrNameTooLong
	}
	if len(x.Value) > maxXattrValue {
		return entity.ErrXattrTooBig
	}
	return nil
}

// SetXattr sets one xattr: CheckXattr's refusals first, then a name the file
// does not hold, on a file holding maxXattrs, no space; replacing a held name
// adds no xattr.
func (f Files) SetXattr(ctx context.Context, id entity.Identity, h entity.Handle, x entity.Xattr, through *entity.OpenGrant) error {
	if err := CheckXattr(x); err != nil {
		return err
	}
	return f.changeXattr(ctx, id, h, through, func(tx kv.Txn, file entity.File) error {
		key := xattrKey(file.Share, file.ID, x.Name)
		if _, ok, err := get(tx, key); err != nil {
			return err
		} else if !ok {
			xs, err := xattrsOf(tx, file)
			if err != nil {
				return err
			}
			if len(xs) >= maxXattrs {
				return errXattrsFull()
			}
		}
		return tx.Set(key, encodeXattr(x.Value))
	})
}

// ChangeXattrs applies xs in order, all or none, as one change of the file.
// Names match folded by FoldUpcase, whatever the share's own rule. An xattr
// with a value replaces the value of the first stored name in byte order that
// matches, keeping its spelling, or is stored as given when none matches; one
// with an empty value removes every name that matches, none being no error.
//
// It refuses first what CheckXattr refuses of any of xs, then ErrXattrTooBig
// where the values together pass maxXattrValue, a repeated name's counted each
// time, since one transaction holds them all; and no space where the file
// would hold more than maxXattrs once all of xs is applied.
//
// ponytail: reads every xattr of the file, its value too, to match names by
// their folds. Read the names alone, or keep a folded index, when a file with
// many large xattrs shows in a profile.
func (f Files) ChangeXattrs(ctx context.Context, id entity.Identity, h entity.Handle, xs []entity.Xattr, through *entity.OpenGrant) error {
	if err := checkXattrs(xs); err != nil {
		return err
	}
	return f.changeXattr(ctx, id, h, through, func(tx kv.Txn, file entity.File) error {
		return applyXattrs(tx, file, xs)
	})
}

// checkXattrs is what ChangeXattrs and a create refuse of a list before any
// file is read.
func checkXattrs(xs []entity.Xattr) error {
	total := 0
	for _, x := range xs {
		if err := CheckXattr(x); err != nil {
			return err
		}
		total += len(x.Value)
	}
	if total > maxXattrValue {
		return entity.ErrXattrTooBig
	}
	return nil
}

// applyXattrs applies xs to file's xattrs in tx, as ChangeXattrs says.
func applyXattrs(tx kv.Txn, file entity.File, xs []entity.Xattr) error {
	stored, err := xattrsOf(tx, file)
	if err != nil {
		return err
	}
	held := map[string][]string{} // by folded name, its spellings in byte order
	for _, x := range stored {
		k := string(entity.FoldUpcase.Fold(x.Name))
		held[k] = append(held[k], string(x.Name))
	}
	count := len(stored)
	last := map[string][]byte{} // each name changed, its last value, empty where removed
	for _, x := range xs {
		k := string(entity.FoldUpcase.Fold(x.Name))
		names := held[k]
		if len(x.Value) == 0 {
			for _, n := range names {
				last[n] = nil
			}
			count -= len(names)
			delete(held, k)
			continue
		}
		if len(names) == 0 {
			names = []string{string(x.Name)}
			held[k] = names
			count++
		}
		last[names[0]] = x.Value
	}
	if count > maxXattrs {
		return errXattrsFull()
	}
	for _, n := range slices.Sorted(maps.Keys(last)) {
		key := xattrKey(file.Share, file.ID, []byte(n))
		if v := last[n]; len(v) == 0 {
			err = tx.Delete(key)
		} else {
			err = tx.Set(key, encodeXattr(v))
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// errXattrsFull is the refusal of an xattr past maxXattrs.
func errXattrsFull() error {
	return &merrs.StoreError{Code: merrs.ErrNoSpace, Message: "the file holds as many xattrs as it may"}
}

// RemoveXattr removes one xattr; removing one that is not there is an
// error, as both protocols report it.
func (f Files) RemoveXattr(ctx context.Context, id entity.Identity, h entity.Handle, name []byte, through *entity.OpenGrant) error {
	return f.changeXattr(ctx, id, h, through, func(tx kv.Txn, file entity.File) error {
		key := xattrKey(file.Share, file.ID, name)
		if _, ok, err := get(tx, key); err != nil {
			return err
		} else if !ok {
			return merrs.NewNotFoundError(string(name), "xattr")
		}
		return tx.Delete(key)
	})
}

// changeXattr runs one change of a file's xattrs and stamps the file's
// Change and Version with it. It asks write named attributes, of the open's
// grant where through is one.
func (f Files) changeXattr(ctx context.Context, id entity.Identity, h entity.Handle, through *entity.OpenGrant, change func(kv.Txn, entity.File) error) error {
	return f.s.kv.Update(ctx, func(tx kv.Txn) error {
		share, _, err := h.Parse()
		if err != nil {
			return err
		}
		_, file, err := resolveIn(tx, share, h)
		if err != nil {
			return err
		}
		if err := authorizeThrough(tx, id, file, entity.WriteNamedAttrs, through); err != nil {
			return err
		}
		if err := change(tx, file); err != nil {
			return err
		}
		was := file.Version
		changed(tx, &file)
		return putFile(tx, was, file)
	})
}
