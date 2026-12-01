package nlm

import (
	"bytes"
	"context"
	"sync"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// share answers SHARE: one Open by the request's handle of the file, by the
// host's client and the request's oh as the open's owner, with the access and
// deny mode the request names, a reclaim where reclaim is set. The open
// conflicts with every other protocol's deny modes, and a refusal by one is
// NLM4_DENIED. A host with no record is connected under state 0, which
// creates its record, adopted by its next LOCK under its real state, so the
// deny mode outlives that LOCK. The open's reference is kept in the share
// table for the host's UNSHARE. A second SHARE of one owner on one file
// upgrades its open, so a repeated SHARE is one open. A host's opens are
// bounded by open state, and a SHARE past the bound is NLM4_DENIED_NOLOCKS;
// a host's first SHARE refused anywhere leaves it no record, as the service
// drops the record of a host its refused open leaves holding nothing.
func (h *Handlers) share(ctx context.Context, r *core.Request, a nlm4ShareArgs) (shareReply, error) {
	req, err := shareReq(&a.Share)
	if err != nil {
		return shareReply{}, err
	}
	req.Reclaim = a.Reclaim
	return shareReply{}, h.asHost(ctx, r, a.Share.CallerName, nil, true, func(cl vfs.ClientID) error {
		req.Owner.Client = cl
		res, err := h.VFS.Open(ctx, r.Call, req)
		if err != nil {
			return err
		}
		// Seq 0 names the open's current sequence, so the reference an
		// earlier of two concurrent SHAREs stores is never older than the open.
		res.Ref.State.Seq = 0
		h.shares.put(shareKey{cl, string(a.Share.FH), string(a.Share.OH)}, res.Ref)
		return nil
	})
}

// shareReq is the open of a decoded nlm4_share: the existing file its handle
// names, its access and deny mode, owned by its oh. Its owner's Client is
// the caller's to set. The handle and oh are copied out of the request's
// buffer, which is reused once the call is answered, as the share table
// keeps the open's reference, which carries the handle.
//
// decision: an empty oh is refused, answered NLM4_FAILED: the service finds
// no open again by an owner with an empty Name, so each SHARE of it would be
// a new open and neither a repeated SHARE nor an UNSHARE after an adapter
// stop and start could meet the one held. Overturned if a client is seen
// sending an empty oh, then by giving such an owner a Name of its own.
func shareReq(s *nlm4Share) (vfs.OpenRequest, error) {
	if len(s.OH) == 0 {
		return vfs.OpenRequest{}, errNoShareOwner
	}
	acc, deny, err := shareMode(s.Mode, s.Access)
	if err != nil {
		return vfs.OpenRequest{}, err
	}
	return vfs.OpenRequest{
		H:           bytes.Clone(s.FH),
		Disposition: vfs.OpenExisting,
		Access:      acc,
		Deny:        deny,
		Owner:       vfs.LockOwner{Name: bytes.Clone(s.OH)},
	}, nil
}

// shareKey names a share reservation's open: the host's client, the file's
// handle and the oh, which UNSHARE names in place of the open.
type shareKey struct {
	client vfs.ClientID
	fh, oh string
}

// shares is the node's share table: the reference of each open a SHARE took,
// which its UNSHARE closes. The service keeps the open, so an UNSHARE that
// misses here, after an adapter stop and start, finds it through the service.
//
// An entry is dropped by its UNSHARE, or with every entry of its client on
// the Revoked that ends the client, a FREE_ALL's included.
//
// ponytail: one table per node, so a host reaching another node finds none
// of its entries there and every UNSHARE takes the miss's path. Share it
// when a host can reach another node with its opens kept.
type shares struct {
	mu sync.Mutex
	m  map[shareKey]vfs.OpenRef
}

func (t *shares) put(k shareKey, ref vfs.OpenRef) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.m == nil {
		t.m = map[shareKey]vfs.OpenRef{}
	}
	t.m[k] = ref
}

func (t *shares) get(k shareKey) (vfs.OpenRef, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	ref, ok := t.m[k]
	return ref, ok
}

// dropIf drops k's entry while it is still ref, judged under the table's
// lock, so an entry a concurrent SHARE put in its place is kept. The handle
// is the key's, so the reference's state and open name it.
func (t *shares) dropIf(k shareKey, ref vfs.OpenRef) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if e, ok := t.m[k]; ok && e.Kind == ref.Kind && e.State == ref.State && e.Open == ref.Open {
		delete(t.m, k)
	}
}

// dropClient drops every entry of client cl, whose record the service ended.
func (t *shares) dropClient(cl vfs.ClientID) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for k := range t.m {
		if k.client == cl {
			delete(t.m, k)
		}
	}
}
