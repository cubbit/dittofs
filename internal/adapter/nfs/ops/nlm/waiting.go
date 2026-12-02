package nlm

import (
	"bytes"
	"context"
	"fmt"
	"net/netip"
	"sync"

	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// waitKey names a waiter as LockWaitOver hands it back: the file, the
// owner's client and name, and the range as the service holds it.
type waitKey struct {
	file   vfs.FileID
	client vfs.ClientID
	owner  string
	off, n uint64
}

// waiting is a blocking LOCK's wire form, kept until its waiter ends: what
// NLMPROC4_GRANTED must carry, which LockWaitOver's waiter does not, and the
// two addresses the grant travels between.
type waiting struct {
	args  nlm4TestArgs // the request's cookie, mode and lock, its range as sent
	share vfs.ShareID
	from  netip.Addr // the floating address the request reached
	host  netip.Addr // the host's address
}

// waits is the waiting-request table: each blocking LOCK the service holds
// as a waiter, under the key its LockWaitOver names.
//
// ponytail: one GetAttr per blocking LOCK reads the FileID the key needs,
// since the service's waiter names the file by ID and no handle; carry the
// request's handle on the waiter if a profile shows the extra call.
type waits struct {
	mu sync.Mutex
	m  map[waitKey]*waiting
}

func keyOf(file vfs.FileID, o vfs.LockOwner, r vfs.ByteRange) waitKey {
	return waitKey{file: file, client: o.Client, owner: string(o.Name), off: r.Offset, n: r.Length}
}

// put keeps w under k, replacing a repeated request's entry, so a LOCK sent
// twice keeps one entry and is granted once.
func (t *waits) put(k waitKey, w *waiting) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.m == nil {
		t.m = map[waitKey]*waiting{}
	}
	t.m[k] = w
}

func (t *waits) get(k waitKey) *waiting {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.m[k]
}

// drop removes k's entry where it is still w; a nil w removes any.
func (t *waits) drop(k waitKey, w *waiting) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if e, ok := t.m[k]; ok && (w == nil || e == w) {
		delete(t.m, k)
	}
}

// dropWhere removes every entry of which match holds.
func (t *waits) dropWhere(match func(waitKey, *waiting) bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for k, w := range t.m {
		if match(k, w) {
			delete(t.m, k)
		}
	}
}

// cancelled removes the entry of the waiter a CANCEL dropped: the client's
// owner over rng on the file fh names.
//
// ponytail: a scan of every entry, since a CANCEL names the file by handle
// and the table keys it by ID; index the entries by handle too if hosts with
// many waiters are seen.
func (t *waits) cancelled(fh []byte, o vfs.LockOwner, rng vfs.ByteRange) {
	t.dropWhere(func(k waitKey, w *waiting) bool {
		return k.client == o.Client && k.owner == string(o.Name) && k.off == rng.Offset && k.n == rng.Length &&
			bytes.Equal(w.args.Lock.FH, fh)
	})
}

// LockWaitOver ends an NLM host's lock wait. Not granted, the waiter's entry
// is dropped and nothing is sent: NLM has no message withdrawing
// NLM4_BLOCKED, and the host's next request on a removed share's handles is
// NLM4_STALE_FH (RFC 21 section 6.1). Granted, one NLMPROC4_GRANTED is sent
// with the request's cookie, handle, owner and range as sent, from the
// floating address the request reached, bounded by ctx; the host's
// NLM4_GRANTED is an acknowledgement and its NLM4_DENIED a refusal, each
// ending the entry, and any other answer, or none, is an error, which keeps
// the entry and the lock for the service's next send.
//
// decision: a grant is always the synchronous NLMPROC4_GRANTED, never
// GRANTED_MSG, so the call's reply is the host's answer and nothing need be
// matched to a pending grant. Overturned if a supported client is shown to
// serve only GRANTED_MSG.
//
// decision: a grant whose entry is gone, lost with an adapter stop and start
// or dropped by a repeated LOCK answered NLM4_GRANTED, is acknowledged
// unsent: the lock stays the host's, which a blocked host learns from its
// own repeated LOCK. An error would have the service resend it for as long
// as the host's record lives, and a refusal release a lock the host may
// already have been told it holds. Overturned if a host is seen holding such
// a lock it never learns of.
func (h *Handlers) LockWaitOver(ctx context.Context, lw vfs.LockWaiter, granted bool) (refused bool, err error) {
	k := keyOf(lw.File, lw.Owner, lw.Range.ByteRange)
	w := h.waits.get(k)
	if !granted || w == nil {
		h.waits.drop(k, w)
		return false, nil
	}
	var args resources.Buf
	if err := w.args.EncodeWire(wire.VersNLM4, &args); err != nil {
		return false, err
	}
	res, err := h.RPC.Call(ctx, w.from, w.host, wire.ProgNLM, wire.VersNLM4, procGranted, args.B)
	if err != nil {
		return false, err
	}
	var rep nlm4Res
	if _, err := rep.DecodeWire(res, wire.VersNLM4); err != nil {
		return false, fmt.Errorf("nlm: the host's answer to GRANTED: %w", err)
	}
	refused, err = grantAnswer(rep.Stat)
	if err == nil {
		h.waits.drop(k, w)
	}
	return refused, err
}

// grantAnswer is what a host's status answering NLMPROC4_GRANTED tells the
// service: NLM4_GRANTED an acknowledgement, NLM4_DENIED a refusal.
//
// decision: only NLM4_DENIED refuses a grant, since a refusal hands the lock
// to the next waiter; a status that means "not now", NLM4_DENIED_GRACE_PERIOD
// from a host in its own grace, NLM4_DENIED_NOLOCKS or NLM4_FAILED, is an
// error, as a silence is, and the service sends the grant again. NLM4_DENIED
// is what a host answers for a grant it holds no blocked request for.
// Overturned if a host is seen answering another status for a grant it will
// never take.
func grantAnswer(stat uint32) (refused bool, err error) {
	switch stat {
	case nlm4Granted:
		return false, nil
	case nlm4Denied:
		return true, nil
	}
	return false, fmt.Errorf("nlm: the host answered GRANTED with status %d", stat)
}

// Revoked drops the waiting entries of state the service ended: a removed
// or moved share's, and, when the client itself ended, every one of the
// client's, with its entries in the host and share tables, so a call after
// it never runs under the ended client. A single grant's revocation and a
// lost shard's end no waiter here; the lost shard's notice is the callbacks
// value's to send.
//
// ponytail: a lost shard's waiters keep their entries, which hold a few
// hundred bytes each until the adapter stops; on one node a shard's state is
// lost only with the node, and the table with it. Drop them by shard when a
// shard can be lost while the adapter runs.
func (h *Handlers) Revoked(ctx context.Context, what vfs.Revocation) {
	switch what.Reason {
	case vfs.RevokedGrant, vfs.RevokedShardState:
	case vfs.RevokedShare:
		h.waits.dropWhere(func(k waitKey, w *waiting) bool { return k.client == what.Client && w.share == what.Share })
	default:
		h.waits.dropWhere(func(k waitKey, _ *waiting) bool { return k.client == what.Client })
		h.hosts.dropClient(what.Client)
		h.shares.dropClient(what.Client)
	}
}
