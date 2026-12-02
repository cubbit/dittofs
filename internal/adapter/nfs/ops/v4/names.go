package v4

import (
	"context"
	"errors"
	"strconv"

	"github.com/cubbit/dittofs/internal/adapter/translate"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// names is the translation's Names over the service's Spell and Find, bound
// to one call: a who is spelled for that call's proof kind, and found with
// that call's Find (RFC 19 §5.1, RFC 21 §11.3).
type names struct {
	svc vfs.Service
	c   vfs.Call
}

// newNames is the Names of the call c to svc.
func newNames(svc vfs.Service, c vfs.Call) translate.Names { return names{svc: svc, c: c} }

// Who is p's who for the call's proof kind (RFC 18 §4.5): on a Claimed or
// None call its decimal uid, or gid for a group; on a proven call, and for a
// principal with no number on any, the who scheme's spelling, an owner string
// or the SID's string form at the NFSv4 domain, the null SID's for a
// principal no record holds.
//
// decision: a principal NFS has no owner string for is spelled by its SID
// rather than left out (RFC 21 §11.3). Leaving it out makes every
// read-modify-write from an NFS client a silent delete of that entry, a deny
// included, and a who that is a SID is legal UTF-8 an NFS tool passes
// through unread. Overturned if a widely used NFS client is shown to refuse
// or mangle such a who; the fallback then is to refuse the NFS ACL write of a
// file holding an unspellable entry, never to drop it.
func (n names) Who(ctx context.Context, p vfs.Principal) (string, error) {
	group := p.Kind == vfs.PrincipalGroup
	if n.c.Identity.Proof < vfs.ProofSecret {
		scheme := vfs.SchemeUID
		if group {
			scheme = vfs.SchemeGID
		}
		sp, err := n.svc.Spell(ctx, p, scheme)
		if err == nil {
			return strconv.FormatUint(uint64(sp.Num), 10), nil
		}
		if !errors.Is(err, vfs.ErrUnknownPrincipal) {
			return "", err
		}
	}
	scheme := vfs.SchemeWho
	if group {
		scheme = vfs.SchemeWhoGroup
	}
	sp, err := n.svc.Spell(ctx, p, scheme)
	if err != nil {
		return "", err
	}
	return sp.Text, nil
}

// PrincipalByWho finds who in the group or the user who scheme, so RFC 18
// §4.5's parsing of names, SIDs and decimals has one copy, the service's.
func (n names) PrincipalByWho(ctx context.Context, who string, group bool) (vfs.Principal, error) {
	scheme := vfs.SchemeWho
	if group {
		scheme = vfs.SchemeWhoGroup
	}
	return n.svc.Find(ctx, n.c, vfs.Spelling{Scheme: scheme, Text: who})
}
