package nsm

import (
	"context"
	"errors"
	"fmt"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// Handlers is what NSM's handlers share: the service a received notice calls.
type Handlers struct {
	VFS vfs.Service
}

// notify answers SM_NOTIFY, whose result is void: one HostRestarted of the
// host it names from the request's source address, under the state it
// carries. The service ends the host's record when that state differs from
// the record's, which reaches NLM's handlers as the Revoked that ends the
// client and drops its entries there, and writes none for a host with no
// record. A notice from another address names another client and frees
// nothing of this one's (RFC 21 section 6.1); one whose name is too long to
// be a host's matches none.
//
// decision: a notice matches a host only when its mon_name equals, byte for
// byte, the caller_name the host locked with, as the host's client Name holds
// it. On Linux both come from gethostname, but a short name against a fully
// qualified one, or sm-notify -v, leaves the host's old locks held.
// Overturned if notices matching no host are seen from hosts that hold
// locks, then by a looser match.
func (h *Handlers) notify(ctx context.Context, r *core.Request, a statChge) (void, error) {
	name, err := protocol.NLMHostName(a.MonName, r.Call.Identity.Client)
	if err != nil {
		return void{}, nil
	}
	if err := h.VFS.HostRestarted(ctx, r.Call, name, a.State); err != nil {
		return void{}, fmt.Errorf("%w: %v", errNotice, err)
	}
	return void{}, nil
}

// errNotice is a HostRestarted that failed. SM_NOTIFY's result is void, so
// every such failure has the one answer the program has, the fault
// SYSTEM_ERR, and the table needs one row for it, not one per service error.
var errNotice = errors.New("nsm: the notice was not applied")
