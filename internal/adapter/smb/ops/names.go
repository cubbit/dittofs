package ops

import (
	"context"

	"github.com/cubbit/dittofs/pkg/vfs"
)

// sidNames is the translation's SIDNames over the service's Spell and Find,
// bound to the call c (RFC 22 §16.3). The well-known SIDs are the service's
// too: the adapter keeps no table of its own.
type sidNames struct {
	svc vfs.Service
	c   vfs.Call
}

// SID is p's SID.
func (n sidNames) SID(ctx context.Context, p vfs.Principal) (vfs.SID, error) {
	sp, err := n.svc.Spell(ctx, p, vfs.SchemeSID)
	return sp.SID, err
}

// PrincipalBySID is the principal holding s, minted from the directory only
// for a proven caller, as Find judges it.
func (n sidNames) PrincipalBySID(ctx context.Context, s vfs.SID) (vfs.Principal, error) {
	return n.svc.Find(ctx, n.c, vfs.Spelling{Scheme: vfs.SchemeSID, SID: s})
}
