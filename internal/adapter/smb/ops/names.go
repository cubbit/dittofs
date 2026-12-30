package ops

import (
	"context"

	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// sidNames is the translation's SIDNames over the service's Spell and Find,
// bound to the call c and to what its session's lookups may ask (RFC 22 §16.3). The well-known SIDs are the service's
// too: the adapter keeps no table of its own.
type sidNames struct {
	svc     vfs.Service
	c       vfs.Call
	lookups *protocol.Lookups
}

// SID is p's SID.
func (n sidNames) SID(ctx context.Context, p vfs.Principal) (vfs.SID, error) {
	sp, err := n.svc.Spell(ctx, p, vfs.SchemeSID)
	return sp.SID, err
}

// PrincipalBySID is the principal holding s, minted from the directory only
// for a proven caller, as Find judges it.
//
// decision: a descriptor's SIDs are looked up before the call that sets them is
// authorised, so a set that is then refused can leave behind the records of the
// principals it names. The set needs them: an ACL may name a user who never
// signed in. The records grant nothing, and there is at most one for each
// account of the directory's domain. Overturned if a record comes to grant
// something by itself.
func (n sidNames) PrincipalBySID(ctx context.Context, s vfs.SID) (p vfs.Principal, err error) {
	err = n.lookups.Do(func() error {
		p, err = n.svc.Find(ctx, n.c, vfs.Spelling{Scheme: vfs.SchemeSID, SID: s})
		return err
	})
	return p, err
}
