package mount

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// mntArgs is MNT's and UMNT's argument, the dirpath to mount (RFC 1813
// Appendix I).
type mntArgs struct {
	// decision: a dirpath is capped at MNTPATHLEN, 1024 bytes (RFC 1813
	// Appendix I), so a longer one fails decoding as GARBAGE_ARGS and never
	// reaches Root. Overturned if a supported client sends a longer one.
	Path string `xdr:"max=1024"`
}

// mntRes is mountres3 past its status: the arm MNT3_OK selects, nil for any
// other status, whose arm is void.
type mntRes struct {
	OK *mntOK `xdr:"arm"`
}

// mntOK is mountres3_ok: the mounted directory's handle and its share's
// flavours.
type mntOK struct {
	Handle []byte `xdr:"max=64"` // fhandle3, FHSIZE3
	// decision: auth_flavors has no bound in RFC 1813; 8 holds every flavour
	// a share admits with a number, five, and is knfsd's limit (from memory).
	// Overturned if a share can admit more.
	Flavors []uint32 `xdr:"max=8"`
}

// applyWait bounds how long MNT waits for a share the service answers a
// delay for, and applyPoll is how often it tries again meanwhile, a tenth of
// a node's reconcile interval.
//
// decision: 3 s is three of a node's reconcile intervals. A node reads the
// share list's version once a second, and at once after a share create made
// on it; a pass already running when the create commits does not see the
// share, the next, within the second, binds it, and the third second covers
// that binding's store calls. So a MNT sent straight after a create is
// answered the mount, not an error. Overturned if a node is seen taking
// longer to serve a share it has read, or the service signals a delay's end,
// which MNT would then wait on instead of trying again.
const (
	applyWait = 3 * time.Second
	applyPoll = 100 * time.Millisecond
)

// errNotExported is MNT's answer to a path no share's path prefixes by whole
// components, or one holding an empty, "." or ".." component past the
// share's path: ErrAccess, MNT3ERR_ACCES.
var errNotExported = fmt.Errorf("mount: no share exports the path: %w", vfs.ErrAccess)

// mnt answers MNT: the directory the path names, its handle and its share's
// flavours by their RPC numbers. While the service answers it a delay, a
// share this node has not applied yet or a quiesced one, MNT tries again
// every applyPoll, up to applyWait, then answers what the last try met.
//
// decision: MNT and EXPORT skip the proof and protection minimums, because a
// Linux client sends MNT as AUTH_UNIX even for sec=krb5, and every NFSv3
// Kerberos mount of a Kerberos-only share would otherwise be refused before
// the client learns the share's flavours (RFC 21 section 6.3). The route
// states it, MountCaps carrying HostCall, and the service lowers the
// minimums; nothing here does. The ceiling is what an AUTH_SYS MNT learns:
// the share's flavours and a directory's handle, a bearer token over NFSv3,
// but every call made with it meets the share's minimums and is refused.
// Overturned if a supported client is shown to send MNT over RPCSEC_GSS, or
// a handle is shown to reach anything without a later admitted call.
//
// decision: a delay is never answered no reply. MOUNT has no status asking
// for a retry, and the node serves it over TCP alone, where a client left
// unanswered waits out its own timeout, or for good where its RPC layer does
// not resend: so MNT waits up to applyWait for the share, and a delay past
// it is answered as the error table maps it. A quiesce shorter than the wait
// mounts; a longer one is refused rather than silent. Overturned if a
// supported client is found to retry a mount on some status, which a delay
// past the wait would then answer.
//
// ponytail: a delay retries the whole walk, Root of each prefix of the path
// and every lookup below the share's, up to 31 times, and each waiting MNT
// holds its goroutine for up to applyWait, with no limit of its own on how
// many wait at once on a connection. Retry only the step that met the delay,
// and bound the MNTs waiting per connection, if the retries show in a
// profile or a client is seen sending MNTs of a share not yet served faster
// than the wait ends them.
func (h *Handlers) mnt(ctx context.Context, r *core.Request, a mntArgs) (mntRes, error) {
	for waited := time.Duration(0); ; waited += applyPoll {
		res, err := h.resolve(ctx, r, a.Path)
		if !errors.Is(err, vfs.ErrDelay) || waited >= applyWait {
			return res, err
		}
		select {
		case <-h.after(applyPoll):
		case <-ctx.Done():
			return mntRes{}, err
		}
	}
}

// resolve is the directory path names: Root with the longest of path's
// whole-component prefixes that is a share's path, then each component past
// it looked up in turn with the caller's call. No share's path is another's
// ancestor, so at most one prefix is a share's.
//
// decision: a directory below a share's root mounts, as knfsd mounts one
// below an export, and NFSv4 reaches it through LOOKUP under the same
// admission, so it gives no access a lookup from the root does not. A
// missing component is MNT3ERR_NOENT, a component that is no directory, the
// last included, MNT3ERR_NOTDIR, and a step the caller may not traverse
// MNT3ERR_ACCES; a path no share's path prefixes stays MNT3ERR_ACCES, as
// knfsd answers any path it does not export.
//
// decision: the lookups below the root are admitted as MNT is, without the
// share's MinProof and MinProtection: the route's HostCall lowers them for a
// Lookup as for Root (RFC 21 section 6.3), since a client that sends MNT as
// AUTH_UNIX for sec=krb5 would otherwise mount a Kerberos-only share at its
// root alone, while the NFS calls after the mount still meet them. The
// ceiling is what an AUTH_SYS MNT learns below the root: whether each
// component exists and is a directory, for the names its claimed caller may
// traverse, and the handle, which every later call meets the minimums with.
// Overturned if that disclosure is found to matter on a Kerberos-only share:
// the lookups then meet the minimums, and such a share mounts over NFSv3 at
// its root alone.
//
// decision: the lookups act as the caller the share maps the call to, its
// squash applied, so a root caller on a squashing share looks up as the
// share's anonymous principal, as every NFS call with the handle then acts,
// where knfsd's mountd resolves the path as root. A mount so reaches no
// directory the client's own calls could not. Overturned if a client is
// found to need a mount, sent as root, of a directory only root may
// traverse.
//
// decision: the path is matched as the client sent it, and an empty, "." or
// ".." component past the share's path is MNT3ERR_ACCES, as a path no share
// has is, so "/data/", "//data" and "/data/." are refused where rpc.mountd
// cleans them first. Overturned by the answer to how MNT matches a path,
// recommended as the service cleaning an NFS path lexically before matching,
// so every adapter meets one rule.
func (h *Handlers) resolve(ctx context.Context, r *core.Request, path string) (mntRes, error) {
	for at := len(path); at > 0; at = strings.LastIndexByte(path[:at], '/') {
		fh, info, err := h.VFS.Root(ctx, r.Call, vfs.ShareRef{Path: path[:at]})
		if errors.Is(err, vfs.ErrNotFound) {
			continue
		}
		if err != nil {
			return mntRes{}, err
		}
		if fh, err = h.below(ctx, r, fh, path[at:]); err != nil {
			return mntRes{}, err
		}
		return mntRes{OK: &mntOK{Handle: fh, Flavors: flavorNumbers(info.Flavors)}}, nil
	}
	return mntRes{}, errNotExported
}

// below is the directory rest names below dir: rest is empty, naming dir, or
// "/" and the components past the share's path, each looked up in turn and
// each a directory. Every component is checked before the first lookup, so
// a path holding an empty, "." or ".." component is ErrAccess wherever it
// stands, never what a lookup before it meets.
func (h *Handlers) below(ctx context.Context, r *core.Request, dir vfs.Handle, rest string) (vfs.Handle, error) {
	if rest == "" {
		return dir, nil
	}
	names := strings.Split(rest[1:], "/")
	if slices.ContainsFunc(names, func(name string) bool { return name == "" || name == "." || name == ".." }) {
		return nil, errNotExported
	}
	for _, name := range names {
		fh, f, err := h.VFS.Lookup(ctx, r.Call, dir, []byte(name))
		if err != nil {
			return nil, err
		}
		if !f.IsDir() {
			return nil, vfs.ErrNotDir
		}
		dir = fh
	}
	return dir, nil
}

// after is a channel closed once d has passed on h's Ticks, or on the host's
// clock where it is nil.
func (h *Handlers) after(d time.Duration) <-chan struct{} {
	if h.Ticks != nil {
		return h.Ticks.After(d)
	}
	ch := make(chan struct{})
	time.AfterFunc(d, func() { close(ch) })
	return ch
}

// flavorNumbers is each flavour by its RPC number: AUTH_NONE 0, AUTH_SYS 1
// (RFC 5531 Appendix A), and the Kerberos V5 pseudo-flavours 390003 to
// 390005 by service (RFC 2623 section 2.2). FlavorNTLM has no RPC number and
// is left out, as is a flavour this table does not know.
func flavorNumbers(fs []vfs.AuthFlavor) []uint32 {
	out := make([]uint32, 0, len(fs))
	for _, f := range fs {
		if n, ok := rpcFlavor[f]; ok {
			out = append(out, n)
		}
	}

	return out
}

// rpcFlavor is each flavour with an RPC number, by it.
var rpcFlavor = map[vfs.AuthFlavor]uint32{
	vfs.FlavorNone:  wire.AuthNone,
	vfs.FlavorSys:   wire.AuthSys,
	vfs.FlavorKrb5:  wire.AuthKrb5,
	vfs.FlavorKrb5i: wire.AuthKrb5i,
	vfs.FlavorKrb5p: wire.AuthKrb5p,
}
