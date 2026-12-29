package vfs

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/netip"
	"slices"
	"time"

	"github.com/cubbit/dittofs/internal/vfs/pseudofs"
	"github.com/cubbit/dittofs/pkg/identity"
	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	merrs "github.com/cubbit/dittofs/pkg/metadata/errors"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// allRights is every right a caller can be granted, the fourteen entry
// rights, which a share's root reports as its maximal access.
const allRights = entity.EntryRights

// Root resolves a share by the path or the name the client sent, admits the
// call, authorises it on the share's root, and answers the root's handle
// with the share's info; the zero ShareRef answers the pseudo-root, which
// admits nothing. A ShareRef naming both a path and a name is ErrInvalid,
// one naming no share ErrNotFound, and so is a host call's zero ShareRef,
// such as MOUNT's empty path: a host reaches a share's root by its path, and
// the pseudo-root is a place no host protocol has a use for.
func (fs *Filesystem) Root(ctx context.Context, c vfs.Call, ref vfs.ShareRef) (vfs.Handle, vfs.ShareInfo, error) {
	ctx, done, err := fs.enter(ctx)
	if err != nil {
		return nil, vfs.ShareInfo{}, err
	}
	defer done()
	var share entity.ShareID
	ix := fs.meta.ShareIndex()
	switch {
	case ref == vfs.ShareRef{} && hostRefused(c, hostMount):
		return nil, vfs.ShareInfo{}, vfs.ErrInvalid
	case ref == vfs.ShareRef{} && hostCall(c):
		return nil, vfs.ShareInfo{}, vfs.ErrNotFound
	case ref == vfs.ShareRef{}:
		t, err := fs.tree(ctx)
		if err != nil {
			return nil, vfs.ShareInfo{}, err
		}
		return t.Root().Handle(), vfs.ShareInfo{}, nil
	case ref.Path != "" && ref.Name != "":
		return nil, vfs.ShareInfo{}, vfs.ErrInvalid
	case ref.Path != "":
		share, err = ix.ByPath(ctx, ref.Path)
	default:
		share, err = ix.ByName(ctx, ref.Name)
	}
	if err != nil {
		return nil, vfs.ShareInfo{}, storeErr(err)
	}
	a, release, err := fs.admit(ctx, c, share, hostMount)
	if err != nil {
		return nil, vfs.ShareInfo{}, err
	}
	defer release()
	h := a.root()
	if err := fs.authz.Decide(ctx, a.caller, vfs.OpRoot, h, nil, nil, entity.ReadAttributes); err != nil {
		return nil, vfs.ShareInfo{}, storeErr(err)
	}
	info := shareInfo(a.share, a.policy)
	// The root's maximal access is an open's, so unless privilege counts on
	// every call it leaves out what only privilege grants.
	if info.MaximalAccess, err = fs.authz.Rights(ctx, forOpen(a.caller, c, false), h, nil, allRights); err != nil {
		return nil, vfs.ShareInfo{}, storeErr(err)
	}
	return h, info, nil
}

// shareInfo is what a share tells a client about itself, its maximal access
// left zero.
func shareInfo(sh entity.Share, p entity.ExportPolicy) vfs.ShareInfo {
	return vfs.ShareInfo{
		Name:    sh.Name,
		Path:    sh.Path,
		Flavors: flavors(p),
		Hidden:  p.SMB&entity.SMBHidden != 0 || entity.HiddenShareName(sh.Name),
		Clients: p.Clients,
		SMB:     p.SMB &^ entity.SMBHidden,
	}
}

// ListShares is every share not hidden that the caller would be admitted to,
// each without its maximal access, which only Root computes; with a name, the
// one of them it names under the share-name fold, looked up in the name index,
// or none.
//
// decision: a quiesced share is listed. Its refusal is a retry, not a
// refusal of the caller, and a listing that dropped every paused share would
// show it gone for the pause. Leave it out if a client is found that maps a
// listed share it cannot reach yet to an error it does not retry.
//
// decision: the listing runs admission alone, which refuses a caller no grant
// reaches, and judges nothing on the share's root, so a share whose root's
// access list refuses the caller is listed, as an SMB server's share
// enumeration lists one. Only its existence and name are shown. Judge the root
// too, as the pseudo-filesystem's listing does, if share names are found to be
// secret.
func (fs *Filesystem) ListShares(ctx context.Context, c vfs.Call, name string) ([]vfs.ShareInfo, error) {
	ctx, done, err := fs.enter(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	ids, err := fs.listed(ctx, name)
	if err != nil {
		return nil, storeErr(err)
	}
	var out []vfs.ShareInfo
	for _, id := range ids {
		a, ok, err := fs.wouldAdmit(ctx, c, id, hostMount)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		if name != "" && entity.FoldShareName(a.share.Name) != entity.FoldShareName(name) {
			continue // renamed since the index was read
		}
		if info := shareInfo(a.share, a.policy); !info.Hidden {
			out = append(out, info)
		}
	}
	return out, nil
}

// listed is the share name names, none where no share has it, or every share
// for an empty name. A name no share may have is not looked up: a client
// chose it, and its length could pass a store key's limit.
func (fs *Filesystem) listed(ctx context.Context, name string) ([]entity.ShareID, error) {
	if name == "" {
		_, shares, err := fs.meta.ShareIndex().List(ctx)
		ids := make([]entity.ShareID, len(shares))
		for i, sh := range shares {
			ids[i] = sh.ID
		}
		return ids, err
	}
	if !entity.ValidShareName(name) {
		return nil, nil
	}
	id, err := fs.meta.ShareIndex().ByName(ctx, name)
	switch {
	case merrs.IsNotFoundError(err):
		return nil, nil
	case err != nil:
		return nil, err
	}
	return []entity.ShareID{id}, nil
}

// wouldAdmit reports whether the call c would be admitted to share, now
// or, for a paused share, once it resumes: its security minimums, client
// rules and resolution run as for an enabled share. It answers the share and
// its policy as read; w is as admit takes it. It counts nothing, and errs
// wherever admission failed rather than refused, a share it could not read for
// a conflict included.
func (fs *Filesystem) wouldAdmit(ctx context.Context, c vfs.Call, share entity.ShareID, w how) (*admitted, bool, error) {
	a, err := fs.check(ctx, c, share, true, false, w)
	switch {
	case err == nil, errors.Is(err, &vfs.Delay{Cause: vfs.DelayFrozen}):
		return a, true, nil
	case refused(err):
		return a, false, nil
	}
	return a, false, err
}

// refused reports an admission refusing the call, as against failing: a
// share gone, a security minimum or a client rule unmet, or a caller
// resolution refuses.
func refused(err error) bool {
	return errors.Is(err, vfs.ErrStale) || errors.Is(err, vfs.ErrWrongSecurity) || errors.Is(err, vfs.ErrAccess)
}

// SecInfo is the flavours a client may use for the object name names in dir,
// an empty name naming dir itself: in a pseudo directory, a share's own for
// the place it is mounted, and every flavour admitted by a share below that
// admits the client for a directory above shares; in a share, the share's
// own. ".." is read as Lookup reads it: in a dir that is no directory it is
// refused ErrNotDir, a TypeError, and at a share's root, for a call that sees
// the pseudo-filesystem, it names the pseudo directory the share is mounted
// in (RFC 17 §4.3 and §5.10). A share is admitted with its state and client
// rules but not its security minimums, since what SecInfo answers is how to
// meet them; ".." in a share is admitted to the share first. Any other name
// in a share is looked up only for a caller that meets the share's minimum:
// through Lookup, its admission and its traverse decision included, so a name
// dir does not hold is ErrNotFound and a dir that is no directory ErrNotDir,
// a TypeError. A caller below the minimum, which Lookup refuses
// ErrWrongSecurity, is answered the share's flavours with no lookup.
func (fs *Filesystem) SecInfo(ctx context.Context, c vfs.Call, dir vfs.Handle, name []byte) ([]vfs.AuthFlavor, error) {
	ctx, done, err := fs.enter(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	if pseudofs.IsHandle(dir) {
		var n *pseudofs.Node
		if len(name) == 0 {
			n, err = fs.pseudoNode(ctx, dir)
		} else {
			n, _, err = fs.pseudoChild(ctx, c, dir, name)
		}
		if err != nil {
			return nil, err
		}
		return fs.nodeFlavors(ctx, c, n)
	}
	share, _, err := dir.Parse()
	if err != nil {
		return nil, vfs.ErrStale
	}
	a, release, err := fs.admit(ctx, c, share, unsecured)
	if err != nil {
		return nil, err
	}
	defer release()
	if len(name) > 0 && string(name) != ".." {
		if _, _, err := fs.Lookup(ctx, c, dir, name); err != nil && !errors.Is(err, vfs.ErrWrongSecurity) {
			return nil, err
		}
	}
	if string(name) != ".." {
		return flavors(a.policy), nil
	}
	d, err := fs.meta.Files().Get(ctx, a.caller.Identity, dir)
	switch {
	case err != nil:
		return nil, storeErr(err)
	case !d.IsDir():
		return nil, typeErr(vfs.ErrNotDir, d)
	case !d.IsRoot() || !seesPseudoFS(c):
		return flavors(a.policy), nil
	}
	n, _, err := fs.mount(ctx, share)
	if err != nil {
		return nil, err
	}
	return fs.nodeFlavors(ctx, c, n.Parent)
}

// nodeFlavors is SecInfo's answer for the pseudo-filesystem node n: the
// flavours of the share mounted there, admitted to it without its security
// minimums, or every flavour of each share below that would admit the call
// so, in the shares' order, none twice.
func (fs *Filesystem) nodeFlavors(ctx context.Context, c vfs.Call, n *pseudofs.Node) ([]vfs.AuthFlavor, error) {
	if n.Share != nil {
		a, release, err := fs.admit(ctx, c, *n.Share, unsecured)
		if err != nil {
			return nil, err
		}
		defer release()
		return flavors(a.policy), nil
	}
	var out []vfs.AuthFlavor
	for _, share := range n.Shares {
		a, ok, err := fs.wouldAdmit(ctx, c, share, unsecured)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		for _, f := range flavors(a.policy) {
			if !slices.Contains(out, f) {
				out = append(out, f)
			}
		}
	}
	return out, nil
}

// pseudoCapabilities is what a pseudo directory reports it can carry: the
// installation's fixed capabilities, so it reports a filesystem's attributes
// as a share does (RFC 17 §4.9).
var pseudoCapabilities = vfs.Capabilities{
	CaseSensitive: true, CasePreserving: true, Fold: entity.FoldIdentity, MaxNameBytes: 255, UTF8Only: true, TimeGranularity: time.Nanosecond,
}

// StatFS is the share's usage and share-wide quota, what its files can
// carry, the number of the pseudo-filesystem node it is mounted on, and the
// high half of its files' 128-bit IDs;
// inside a project, for bytes and for files each, the project's usage and
// quota where they leave less room under the hard limit than the share's.
// A quota with no hard limit leaves unbounded room and is never the tighter.
// A pseudo directory holds nothing, is mounted on nothing, and answers the
// pseudo-filesystem's capabilities alone.
func (fs *Filesystem) StatFS(ctx context.Context, c vfs.Call, h vfs.Handle) (vfs.FilesystemInfo, error) {
	ctx, done, err := fs.enter(ctx)
	if err != nil {
		return vfs.FilesystemInfo{}, err
	}
	defer done()
	a, release, err := fs.admitHandle(ctx, c, h)
	if err != nil || a == nil {
		if err = fs.pseudoOnly(ctx, h, err); err != nil {
			return vfs.FilesystemInfo{}, err
		}
		return vfs.FilesystemInfo{Capabilities: pseudoCapabilities}, nil
	}
	defer release()
	if err := fs.authz.Decide(ctx, a.caller, vfs.OpStatFS, h, nil, nil, entity.ReadAttributes); err != nil {
		return vfs.FilesystemInfo{}, storeErr(err)
	}
	capacity := fs.meta.Capacity()
	u, err := capacity.Usage(ctx, a.share.ID)
	if err != nil {
		return vfs.FilesystemInfo{}, storeErr(err)
	}
	q, _, err := capacity.Quota(ctx, a.share.ID, metadata.QuotaTarget{})
	if err != nil {
		return vfs.FilesystemInfo{}, storeErr(err)
	}
	f, err := fs.meta.Files().Get(ctx, a.caller.Identity, h)
	if err != nil {
		return vfs.FilesystemInfo{}, storeErr(err)
	}
	if f.Project != 0 {
		pq, _, err := capacity.Quota(ctx, a.share.ID, metadata.QuotaTarget{Project: f.Project})
		if err != nil {
			return vfs.FilesystemInfo{}, storeErr(err)
		}
		pu, err := capacity.ProjectUsage(ctx, a.share.ID, f.Project)
		if err != nil {
			return vfs.FilesystemInfo{}, storeErr(err)
		}
		if room(pq.Hard.Bytes, pu.Bytes) < room(q.Hard.Bytes, u.Bytes) {
			u.Bytes, q.Hard.Bytes, q.Soft.Bytes, q.Advisory.Bytes = pu.Bytes, pq.Hard.Bytes, pq.Soft.Bytes, pq.Advisory.Bytes
		}
		if room(pq.Hard.Files, pu.Files) < room(q.Hard.Files, u.Files) {
			u.Files, q.Hard.Files, q.Soft.Files, q.Advisory.Files = pu.Files, pq.Hard.Files, pq.Soft.Files, pq.Advisory.Files
		}
	}
	mount, _, err := fs.mount(ctx, a.share.ID)
	if err != nil {
		return vfs.FilesystemInfo{}, err
	}
	caseSensitive := a.share.Fold == entity.FoldIdentity
	return vfs.FilesystemInfo{
		Share: a.share.ID,
		Capabilities: vfs.Capabilities{
			CaseSensitive: caseSensitive, CasePreserving: true, Fold: a.share.Fold, Names: a.share.Names, MaxNameBytes: 255,
			ACLs: true, Xattrs: true, Streams: true, Links: true, TimeGranularity: 1,
			UTF8Only: !caseSensitive || a.share.Names == entity.NamesWindows,
		},
		Usage:     u,
		Quota:     q,
		MountedOn: mount.Number(), FileIDHigh: a.share.FileIDHigh(),
	}, nil
}

// room is what a hard limit leaves above used; a zero limit leaves all.
func room(limit, used int64) int64 {
	if limit == 0 {
		return math.MaxInt64
	}
	return limit - used
}

// Quota is p's usage and quota in h's share, the zero quota when p has none.
// The zero p is whoever the share maps the caller to, the owner of what the
// caller creates there (RFC 17 §5.6). Root and the anonymous principal, which
// can be given no quota, have none; named as p they are ErrInvalid, as anyone
// but a user or a group is.
//
// decision: a caller who may read h's attributes may read any principal's
// quota and usage in the share, as a share's StatFS shows its own to every
// caller and a quota names an amount, not a file. Overturned if quotas are
// found to disclose what a principal holds: then only the principal itself,
// its groups' members, or an admin may read one.
//
// decision: a principal with no quota of its own answers the zero quota, no
// limit, since the store keeps no per-kind default. Answer the default once
// one is kept.
func (fs *Filesystem) Quota(ctx context.Context, c vfs.Call, h vfs.Handle, p vfs.Principal) (vfs.Usage, vfs.Quota, error) {
	ctx, done, err := fs.enter(ctx)
	if err != nil {
		return vfs.Usage{}, vfs.Quota{}, err
	}
	defer done()
	a, release, err := fs.admitHandle(ctx, c, h)
	if err != nil || a == nil {
		return vfs.Usage{}, vfs.Quota{}, fs.pseudoOnly(ctx, h, err)
	}
	defer release()
	if err := fs.authz.Decide(ctx, a.caller, vfs.OpQuota, h, nil, nil, entity.ReadAttributes); err != nil {
		return vfs.Usage{}, vfs.Quota{}, storeErr(err)
	}
	if p == (vfs.Principal{}) {
		p = a.caller.Principal
		if p.Kind != entity.PrincipalUser && p.Kind != entity.PrincipalGroup {
			return vfs.Usage{}, vfs.Quota{}, nil
		}
	}
	capacity := fs.meta.Capacity()
	q, _, err := capacity.Quota(ctx, a.share.ID, metadata.QuotaTarget{Principal: p})
	if err != nil {
		return vfs.Usage{}, vfs.Quota{}, storeErr(err)
	}
	u, err := capacity.PrincipalUsage(ctx, a.share.ID, p)
	return u, q, storeErr(err)
}

// Snapshots is the snapshots visible at h: none, as no snapshot is read yet
// (see vfs.SnapshotInfo). The call is admitted like any other.
func (fs *Filesystem) Snapshots(ctx context.Context, c vfs.Call, h vfs.Handle) ([]vfs.SnapshotInfo, error) {
	ctx, done, err := fs.enter(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	a, release, err := fs.admitHandle(ctx, c, h)
	if err != nil || a == nil {
		return nil, fs.pseudoOnly(ctx, h, err)
	}
	release()
	return nil, nil
}

// MoveTarget names no gateway node for any handle: none exists until RFC 15's
// topology does (RFC 17 §4.9). The call is admitted like any other.
func (fs *Filesystem) MoveTarget(ctx context.Context, c vfs.Call, h vfs.Handle) (netip.Addr, error) {
	ctx, done, err := fs.enter(ctx)
	if err != nil {
		return netip.Addr{}, err
	}
	defer done()
	a, release, err := fs.admitHandle(ctx, c, h)
	if err != nil || a == nil {
		return netip.Addr{}, fs.pseudoOnly(ctx, h, err)
	}
	release()
	return netip.Addr{}, nil
}

// pseudoOnly is a call's answer when admitHandle admitted it to no share:
// its error, or for a pseudo directory nil when it names a node, ErrStale
// otherwise.
func (fs *Filesystem) pseudoOnly(ctx context.Context, h vfs.Handle, err error) error {
	if err != nil {
		return err
	}
	_, err = fs.pseudoNode(ctx, h)
	return err
}

// errNoIdentity is the Principals area's answer while the filesystem is
// built without the Deps field the call passes through to: ErrUnavailable,
// one of the errors RFC 18 §3.1 allows SignIn, so it fails closed.
var errNoIdentity = fmt.Errorf("vfs: no identity component signs in, names the server or spells principals: %w", vfs.ErrUnavailable)

// SignIn passes through to Deps.Auth, its answer unchanged.
func (fs *Filesystem) SignIn(ctx context.Context, step vfs.SignInStep) (vfs.SignInResult, error) {
	ctx, done, err := fs.enter(ctx)
	if err != nil {
		return vfs.SignInResult{}, err
	}
	defer done()
	if fs.auth == nil {
		return vfs.SignInResult{}, errNoIdentity
	}
	return fs.auth.SignIn(ctx, step)
}

// ServerNames passes through to Deps.Auth, its answer unchanged.
func (fs *Filesystem) ServerNames(ctx context.Context) (vfs.ServerNames, error) {
	ctx, done, err := fs.enter(ctx)
	if err != nil {
		return vfs.ServerNames{}, err
	}
	defer done()
	if fs.auth == nil {
		return vfs.ServerNames{}, errNoIdentity
	}
	return fs.auth.ServerNames(ctx)
}

// Keyless passes through to Deps.Auth. A report that reaches a filesystem not
// serving is dropped: a stop drains the adapters first (RFC 17 §2.5), so none
// does. So is one where there is no Deps.Auth, which answers no sign-in either.
func (fs *Filesystem) Keyless(ctx context.Context, k vfs.KeylessSetup) {
	ctx, done, err := fs.enter(ctx)
	if err != nil {
		return
	}
	defer done()
	if fs.auth != nil {
		fs.auth.Keyless(ctx, k)
	}
}

// Spell passes through to Deps.Names.
func (fs *Filesystem) Spell(ctx context.Context, p vfs.Principal, as vfs.Scheme) (vfs.Spelling, error) {
	ctx, done, err := fs.enter(ctx)
	if err != nil {
		return vfs.Spelling{}, err
	}
	defer done()
	if fs.names == nil {
		return vfs.Spelling{}, errNoIdentity
	}
	return fs.names.Spell(ctx, p, as)
}

// Find passes through to Deps.Names, letting the directory mint a principal
// only for a call whose Identity proved one.
func (fs *Filesystem) Find(ctx context.Context, c vfs.Call, sp vfs.Spelling) (vfs.Principal, error) {
	ctx, done, err := fs.enter(ctx)
	if err != nil {
		return vfs.Principal{}, err
	}
	defer done()
	if fs.names == nil {
		return vfs.Principal{}, errNoIdentity
	}
	return fs.names.Find(ctx, sp, identity.FindOpts{Mint: c.Identity.Proof >= vfs.ProofSecret})
}

// owners is attrs with the owner and group o spells, found as Find finds
// them. Its callers run it once the call is admitted.
func (fs *Filesystem) owners(ctx context.Context, c vfs.Call, attrs vfs.Attrs, o vfs.Owners) (vfs.Attrs, error) {
	for _, s := range []struct {
		sp   *vfs.Spelling
		with func(vfs.Attrs, vfs.Principal) vfs.Attrs
	}{{o.Owner, vfs.Attrs.WithOwner}, {o.Group, vfs.Attrs.WithGroup}} {
		if s.sp == nil {
			continue
		}
		if fs.names == nil {
			return attrs, errNoIdentity
		}
		p, err := fs.names.Find(ctx, *s.sp, identity.FindOpts{Mint: c.Identity.Proof >= vfs.ProofSecret})
		if err != nil {
			return attrs, err
		}
		attrs = s.with(attrs, p)
	}
	return attrs, nil
}
