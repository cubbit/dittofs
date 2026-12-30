package vfs

import (
	"context"
	"sort"

	"github.com/cubbit/dittofs/internal/vfs/authz"
	"github.com/cubbit/dittofs/internal/vfs/pseudofs"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// tree is the pseudo-filesystem of the share list as it is now: the one
// built last, while the share list's version has not moved, else one built
// afresh from the list. Both are a function of the list alone, so keeping
// one decides nothing a rebuild would decide otherwise. One call rebuilds
// at a time, and a call that waited for it answers its tree when the list
// has not moved again; a call whose context ends while it waits answers the
// context's error. A rebuild first serves the shard of each share the list
// holds and open state does not serve yet, so a share added while serving
// holds open state without a restart.
//
// ponytail: a share added while serving is served by the first call to see
// the share list move, standing in for the node's own share arrival; a serve
// that fails is logged, and the tree published all the same, so only that
// share's calls fail: admission serves it again for each (servedShard).
// Replace it with the node serving the shards it is primary of, once shards
// have primaries.
//
// decision: the first call that needs the pseudo-filesystem builds it, not
// Start, as RFC 17 §2.5 has it: a share list moved since Start is rebuilt
// here anyway, so a build at Start would only move the first build's cost.
// Overturned if Start must refuse a share list it cannot read, or the first
// call's latency matters.
func (fs *Filesystem) tree(ctx context.Context) (*pseudofs.Tree, error) {
	v, err := fs.meta.ShareIndex().Version(ctx)
	if err != nil {
		return nil, storeErr(err)
	}

	return fs.treeAt(ctx, v.Version)
}

// treeAt is tree for a caller that read the share list's version v itself,
// as admission reads it with the share.
func (fs *Filesystem) treeAt(ctx context.Context, v uint64) (*pseudofs.Tree, error) {
	if t := fs.pseudo.Load(); t != nil && t.Version() == v {
		return t, nil
	}
	select {
	case fs.build <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-fs.build }()
	old := fs.pseudo.Load()
	if old != nil && old.Version() >= v {
		return old, nil
	}
	if fs.beforeBuild != nil {
		fs.beforeBuild()
	}
	in, err := fs.meta.Installation(ctx)
	if err != nil {
		return nil, storeErr(err)
	}

	list, shares, err := fs.meta.ShareIndex().List(ctx)
	if err != nil {
		return nil, storeErr(err)
	}
	placed := make([]pseudofs.Share, len(shares))
	var added []entity.Share
	fs.mu.Lock()
	for i, sh := range shares {
		placed[i] = pseudofs.Share{ID: sh.ID, Path: sh.Path}
		if !fs.served[sh.ID] {
			added = append(added, sh)
		}
	}
	fs.mu.Unlock()
	for _, sh := range added {
		if err := fs.serve(ctx, []entity.Share{sh}); err != nil {
			fs.log.Warn("vfs: a share's shard not served", "share", sh.ID, "err", err)
		}
	}
	t := pseudofs.Build(in.ID, list.Version, placed)
	fs.pseudo.Store(t)
	return t, nil
}

// pseudoNode is the pseudo directory h names: ErrStale when its path leads
// to no share now.
func (fs *Filesystem) pseudoNode(ctx context.Context, h vfs.Handle) (*pseudofs.Node, error) {
	t, err := fs.tree(ctx)
	if err != nil {
		return nil, err
	}
	n, ok := t.Node(h)
	if !ok {
		return nil, vfs.ErrStale
	}
	return n, nil
}

// pseudoChild is the node name names in the pseudo directory dir, ".." its
// parent, and the tree it is in. ".." at the pseudo-root is ErrNotFound for
// a call that sees the pseudo-filesystem, as NFSv4's LOOKUPP at the top of a
// server's namespace is answered, and the pseudo-root itself for any other
// (RFC 17 §5.10). A name longer than a pseudo directory reports it carries is
// ErrNameTooLong, as a share's store refuses one.
func (fs *Filesystem) pseudoChild(ctx context.Context, c vfs.Call, dir vfs.Handle, name []byte) (*pseudofs.Node, *pseudofs.Tree, error) {
	if len(name) > pseudoCapabilities.MaxNameBytes {
		return nil, nil, vfs.ErrNameTooLong
	}
	t, err := fs.tree(ctx)
	if err != nil {
		return nil, nil, err
	}
	n, ok := t.Node(dir)
	if !ok {
		return nil, nil, vfs.ErrStale
	}
	if string(name) == ".." {
		if n == t.Root() && seesPseudoFS(c) {
			return nil, nil, vfs.ErrNotFound
		}
		return n.Parent, t, nil
	}
	if child := n.Child(string(name)); child != nil {
		return child, t, nil
	}
	return nil, nil, vfs.ErrNotFound
}

// pseudoFile is the pseudo directory n's attributes as the call c, admitted
// as w says, reads them: a read-only directory of no share, its ids from its
// path, its change attribute the share list's version, and its Subdirs, and
// its Nlink with them, the children a listing of it shows c, so a link count
// reveals no share c cannot see (RFC 17 §4.9).
//
// ponytail: each File counts its children as a listing of n would, admitting
// the caller to the shares below each, O(shares) admissions, and a listing
// counts again for each entry it fills. Keep the admitted set per caller with
// admission's cache once one exists.
func (fs *Filesystem) pseudoFile(ctx context.Context, c vfs.Call, w how, t *pseudofs.Tree, n *pseudofs.Node) vfs.File {
	var subdirs int64
	for _, child := range n.Children {
		if fs.shows(ctx, c, w, child) {
			subdirs++
		}
	}
	return vfs.File{
		ID: n.ID(), Type: entity.Directory, Mode: 0o555, Parent: n.Parent.ID(),
		Number: n.Number(), Version: entity.VersionOf(t.Version()), Nlink: uint32(2 + subdirs), Subdirs: subdirs,
	}
}

// shows reports whether a listing of child's parent shows child to the call
// c, admitted as w says: whether a share at or below child would admit c.
//
// decision: a share whose admission fails, as against refusing, counts as
// not shown, where a listing fails: a File is answered for one directory,
// and a sibling share's failure, or its removal racing the count, is not
// that directory's. Fail the File too if a count that leaves out a failing
// share is found to mislead a client.
//
// decision: a share's mount is counted wherever admission admits c, without
// the read-attributes decision the listing's crossing makes: the chokepoint
// grants that right to every caller a grant admits, and admission refuses a
// grant of none, so the crossing refuses no caller admitted here, and asking
// it would cost a read for each share. Ask it here too if the chokepoint
// ever refuses read attributes to a caller admission admits.
func (fs *Filesystem) shows(ctx context.Context, c vfs.Call, w how, child *pseudofs.Node) bool {
	for _, share := range child.Shares {
		if _, ok, err := fs.wouldAdmit(ctx, c, share, w); err == nil && ok {
			return true
		}
	}
	return false
}

// reaching is the first share at or below the pseudo-filesystem node n that
// would admit the call c, admitted as w says, or nil when none would.
func (fs *Filesystem) reaching(ctx context.Context, c vfs.Call, w how, n *pseudofs.Node) (*admitted, error) {
	for _, share := range n.Shares {
		a, ok, err := fs.wouldAdmit(ctx, c, share, w)
		if err != nil {
			return nil, err
		}
		if ok {
			return a, nil
		}
	}
	return nil, nil
}

// mount is the node share is mounted at in the pseudo-filesystem as it is
// now, and the tree it is in: ErrStale when the share left the tree since
// admission.
func (fs *Filesystem) mount(ctx context.Context, share entity.ShareID) (*pseudofs.Node, *pseudofs.Tree, error) {
	t, err := fs.tree(ctx)
	if err != nil {
		return nil, nil, err
	}
	n := t.Mount(share)
	if n == nil {
		return nil, nil, vfs.ErrStale
	}
	return n, t, nil
}

// mountParent is the pseudo directory share is mounted in, with its File as
// the call c reads it. No share is mounted above another (RFC 16 §2.3.1), so
// it is always a pseudo directory.
func (fs *Filesystem) mountParent(ctx context.Context, c vfs.Call, share entity.ShareID) (vfs.Handle, vfs.File, error) {
	n, t, err := fs.mount(ctx, share)
	if err != nil {
		return nil, vfs.File{}, err
	}
	return n.Parent.Handle(), fs.pseudoFile(ctx, c, 0, t, n.Parent), nil
}

// pseudoLookup is Lookup in a pseudo directory. A name where a share is
// mounted crosses into the share: the call is admitted to it, and answers
// the share's root as the caller may read it.
//
// decision: a lookup walks to any pseudo directory and is refused only at a
// share's mount, with the share's admission error, though a listing leaves
// out what leads to no share the caller would be admitted to. A client
// refused by a share's flavour must reach its mount to be told so and ask
// SECINFO there, and a path is all a walk learns. Hide a path from a lookup
// too if share paths are found to be secret.
func (fs *Filesystem) pseudoLookup(ctx context.Context, c vfs.Call, dir vfs.Handle, name []byte) (vfs.Handle, vfs.File, error) {
	if hostRefused(c, 0) {
		return nil, vfs.File{}, vfs.ErrInvalid
	}
	n, t, err := fs.pseudoChild(ctx, c, dir, name)
	if err != nil {
		return nil, vfs.File{}, err
	}
	if n.Share == nil {
		return n.Handle(), fs.pseudoFile(ctx, c, 0, t, n), nil
	}
	a, release, err := fs.admit(ctx, c, *n.Share, 0)
	if err != nil {
		return nil, vfs.File{}, err
	}
	defer release()
	h, f, err := fs.cross(ctx, a, vfs.OpLookup, name, true)
	return h, f, storeErr(err)
}

// cross decides a caller admitted to a's share crossing into it at its
// mount, named name, for op: through authz, so the decision is audited as
// any other, then, with file, the root's attributes as the caller reads
// them. It answers the store's error, unmapped.
func (fs *Filesystem) cross(ctx context.Context, a *admitted, op vfs.Op, name []byte, file bool) (vfs.Handle, vfs.File, error) {
	h := a.root()
	if err := fs.authz.Decide(ctx, a.caller, op, h, nil, name, entity.ReadAttributes); err != nil {
		return nil, vfs.File{}, err
	}
	if !file {
		return h, vfs.File{}, nil
	}
	f, err := fs.meta.Files().Get(ctx, a.caller.Identity, h)
	if err != nil {
		return nil, vfs.File{}, err
	}
	return h, f, nil
}

// pseudoReadDir is ReadDir of a pseudo directory: its children after the
// cursor, in cursor order, each listed as pseudoEntry says. A failure of any
// share's reads fails the listing.
//
// ponytail: each listing admits the caller to every share below each child,
// O(shares) admissions a page, and reads each mounted share's root again.
// Keep the admitted set per caller with admission's cache once one exists.
func (fs *Filesystem) pseudoReadDir(ctx context.Context, c vfs.Call, dir vfs.Handle, after vfs.Cursor, max int, want vfs.EntryFields) (vfs.Page, error) {
	if hostRefused(c, 0) {
		return vfs.Page{}, vfs.ErrInvalid
	}
	t, err := fs.tree(ctx)
	if err != nil {
		return vfs.Page{}, err
	}
	n, ok := t.Node(dir)
	if !ok {
		return vfs.Page{}, vfs.ErrStale
	}
	var page vfs.Page
	from := sort.Search(len(n.Children), func(i int) bool { return n.Children[i].Cursor() > uint64(after) })
	page.EOF = true
	for _, child := range n.Children[from:] {
		if max > 0 && len(page.Entries) == max {
			page.EOF = false
			break
		}
		e, listed, err := fs.pseudoEntry(ctx, c, vfs.OpReadDir, t, child, want)
		if err != nil {
			return vfs.Page{}, err
		}
		if !listed {
			continue
		}
		page.Entries = append(page.Entries, e)
		page.Next = e.Cursor
	}
	return page, nil
}

// pseudoLookupEntry is LookupEntry in a pseudo directory: the child name
// names, as pseudoReadDir lists it, and ErrNotFound for one it leaves out.
func (fs *Filesystem) pseudoLookupEntry(ctx context.Context, c vfs.Call, dir vfs.Handle, name []byte, want vfs.EntryFields) (vfs.DirEntry, error) {
	if hostRefused(c, 0) {
		return vfs.DirEntry{}, vfs.ErrInvalid
	}
	t, err := fs.tree(ctx)
	if err != nil {
		return vfs.DirEntry{}, err
	}
	n, ok := t.Node(dir)
	if !ok {
		return vfs.DirEntry{}, vfs.ErrStale
	}
	child := n.Child(string(name))
	if child == nil {
		return vfs.DirEntry{}, vfs.ErrNotFound
	}
	e, listed, err := fs.pseudoEntry(ctx, c, vfs.OpLookupEntry, t, child, want)
	if err == nil && !listed {
		err = vfs.ErrNotFound
	}
	return e, err
}

// pseudoEntry is a pseudo directory's child as op lists it to the call c,
// and false where it is left out: it is listed only when it leads to a share
// the caller would be admitted to. A share's mount lists as the share's root,
// its File as the caller may read it, and is left out where the crossing
// into it is refused, whatever the listing asks of its entries; a paused
// share's mount, which the caller reaches after a retry, is crossed the same
// way and lists as its pseudo directory, its handle and File both.
//
// decision: a paused share's mount is listed, as ListShares lists the share,
// since its admission's ErrDelay is a retry and not a refusal, and it lists
// as the pseudo directory it is mounted on, the one node whose handle and
// attributes agree while the share's root answers nothing but ErrDelay: a
// root's handle beside a pseudo directory's attributes would give one handle
// two file ids. Lookup of the name answers ErrDelay meanwhile, and once the
// share resumes both answer the root. RFC 17 §4.9 lists what leads to a share
// the caller would be admitted to and says nothing of a paused one. Leave the
// mount out instead if a client is seen caching the pseudo handle as the
// share and not taking the root's handle a later Lookup answers.
//
// decision: a pseudo directory above a share, such as /hr over /hr/payroll,
// is listed to a caller admission admits there though its share grant gives
// it nothing below: only the mount checks the grant, by crossing into the
// share, so a caller with no grant learns the path one level up and not the
// mount. A lookup reaches any pseudo directory anyway, so this hides nothing
// a walk does not learn. Check the grants below a pseudo directory too if
// share paths are found to be secret.
func (fs *Filesystem) pseudoEntry(ctx context.Context, c vfs.Call, op vfs.Op, t *pseudofs.Tree, child *pseudofs.Node, want vfs.EntryFields) (vfs.DirEntry, bool, error) {
	e := vfs.DirEntry{Name: []byte(child.Name), Cursor: vfs.Cursor(child.Cursor()), Type: vfs.TypeDirectory}
	admitted, err := fs.reaching(ctx, c, 0, child)
	if err != nil || admitted == nil {
		return vfs.DirEntry{}, false, err
	}
	// A mount's number is its pseudo directory's, the file id it is
	// mounted on, never the share root's.
	e.Number = child.Number()
	var f vfs.File
	if child.Share == nil {
		e.Handle = child.Handle()
		if want&vfs.EntryFile != 0 {
			f = fs.pseudoFile(ctx, c, 0, t, child)
		}
	} else {
		paused := admitted.share.State == entity.ShareQuiesced
		h, root, err := fs.cross(ctx, admitted, op, e.Name, want&vfs.EntryFile != 0 && !paused)
		if authz.Refused(err) {
			return vfs.DirEntry{}, false, nil
		}
		if err != nil {
			return vfs.DirEntry{}, false, storeErr(err)
		}
		e.Handle, f = h, root
		if paused {
			e.Handle = child.Handle()
			if want&vfs.EntryFile != 0 {
				f = fs.pseudoFile(ctx, c, 0, t, child)
			}
		}
	}
	if want&vfs.EntryFile != 0 {
		e.File = &f
	}
	if want&vfs.EntryHandle == 0 {
		e.Handle = nil
	}
	return e, true, nil
}
