package nlm

import (
	"context"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
)

// freeAll answers FREE_ALL, whose result is void: one HostRestarted of the
// host it names from the request's source address, under the state it
// carries, and the host's entry dropped from the host table, with its
// client's entries of the share table, when the notice's state differs from
// the one it was connected under, so its next call connects it again; under the same state the service keeps the record, and the entry
// with it, so the host can still unlock what it holds. A FREE_ALL from another address names another client
// and frees nothing of this one's (RFC 21 section 6.1).
//
// decision: the notice's state is passed as sent, and the service ends the
// host's record only where it differs from the record's: an equal state is
// the instance a LOCK already connected under it, whose locks the notice is
// not about. Any other state ends the record, an older one included, so a
// duplicated or delayed FREE_ALL from before the host's last reboot ends the
// live instance's locks; states are not compared as newer, since a host
// whose statd lost its state file starts again from a low number. Overturned
// if a client is seen sending FREE_ALL with an unchanged state to free its
// current locks, or a stale notice ending a live host's locks, then by
// comparing as newer within a window.
func (h *Handlers) freeAll(ctx context.Context, r *core.Request, a nlm4Notify) (void, error) {
	name, err := protocol.NLMHostName(a.Name, r.Call.Identity.Client)
	if err != nil {
		return void{}, err
	}
	if err := h.VFS.HostRestarted(ctx, r.Call, name, a.State); err != nil {
		return void{}, err
	}
	if id, ok := h.hosts.dropIf(name, a.State); ok {
		h.shares.dropClient(id)
	}
	return void{}, nil
}
