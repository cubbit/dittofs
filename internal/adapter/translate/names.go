package translate

import (
	"context"
	"strings"

	"github.com/cubbit/dittofs/pkg/vfs"
)

// Names resolves principals for NFSv4's spelling: RFC 18's mapping, reached
// through vfs.Service's Spell and Find and bound to one call's caller, so a
// who is spelled for that call's proof kind (RFC 19 §5.1). The translation
// spells the names that need no lookup itself, asks Names for every other,
// and passes every error Names returns through.
type Names interface {
	// Who is p's NFSv4 who: the owner string for the call's proof kind, or
	// the SID's string form at the NFSv4 domain.
	Who(ctx context.Context, p vfs.Principal) (string, error)
	// PrincipalByWho is the principal who names, among groups when group,
	// else among users; vfs.ErrUnknownPrincipal for a who no principal holds.
	PrincipalByWho(ctx context.Context, who string, group bool) (vfs.Principal, error)
}

// SIDNames is Names for a security descriptor's spelling. The well-known
// principals are looked up as every other is; the null SID alone is the
// translation's. Every error but vfs.ErrUnknownPrincipal is passed through.
type SIDNames interface {
	// SID is p's SID; vfs.ErrUnknownPrincipal for one that has none, a
	// deleted principal or a bare number, which is shown as the null SID.
	SID(ctx context.Context, p vfs.Principal) (vfs.SID, error)
	// PrincipalBySID is the principal s names; vfs.ErrUnknownPrincipal for a
	// SID no principal holds.
	PrincipalBySID(ctx context.Context, s vfs.SID) (vfs.Principal, error)
}

// specialWhos are the principals NFSv4 spells with a special name, each
// spelled exactly as RFC 8881 section 6.2.1.5 spells it (RFC 21 §11.3).
var specialWhos = []struct {
	who string
	p   vfs.Principal
}{
	{"OWNER@", vfs.Owner},
	{"GROUP@", vfs.OwnerGroup},
	{"EVERYONE@", vfs.Everyone},
	{"AUTHENTICATED@", vfs.AuthenticatedUsers},
	{"NETWORK@", vfs.Network},
	{"ANONYMOUS@", vfs.AnonymousPrincipal},
}

// unmodelledWhos are the special names of RFC 8881 section 6.2.1.5 whose
// principals have no ID (RFC 18 §2.1).
var unmodelledWhos = []string{"INTERACTIVE@", "BATCH@", "DIALUP@", "SERVICE@"}

// rootWho is root's who, and with the group flag gid 0's (RFC 21 §11.3).
const rootWho = "0"

// nullSID is the SID that names nobody, a deleted principal's (RFC 19 §5.2).
const nullSID = "S-1-0-0"

// who is p's who, and whether the group flag goes with it: a special name,
// root's and its group's 0, or what n spells, the flag set exactly for a group
// or GROUP@ (RFC 21 §11.3). byNames reports a who n spelled.
func who(ctx context.Context, p vfs.Principal, n Names) (w string, group, byNames bool, err error) {
	for _, s := range specialWhos {
		if s.p == p {
			return s.who, p == vfs.OwnerGroup, false, nil
		}
	}
	if p == vfs.RootPrincipal || p == vfs.RootGroupPrincipal {
		return rootWho, p.IsGroup(), false, nil
	}
	w, err = n.Who(ctx, p)
	return w, p.IsGroup(), true, err
}

// principal is the principal w names on a set, among groups when group:
// deleted for the null SID at any domain, which names nobody; a special name,
// or the 0 of root and with the group flag of its group, with no lookup; and
// what n finds for any other who.
func principal(ctx context.Context, w string, group bool, n Names) (p vfs.Principal, deleted bool, err error) {
	if isNullSID(w) {
		return vfs.Principal{}, true, nil
	}
	for _, s := range specialWhos {
		if s.who == w {
			return s.p, false, nil
		}
	}
	if w == rootWho {
		if group {
			return vfs.RootGroupPrincipal, false, nil
		}
		return vfs.RootPrincipal, false, nil
	}
	p, err = n.PrincipalByWho(ctx, w, group)
	return p, false, err
}

// unmodelled reports a special name whose principal has no ID.
func unmodelled(w string) bool {
	for _, u := range unmodelledWhos {
		if u == w {
			return true
		}
	}
	return false
}

// isNullSID reports the null SID at a domain, S-1-0-0@domain, whatever the
// domain: the SID names nobody in any domain (RFC 19 §5.2).
func isNullSID(w string) bool {
	name, domain, ok := cutDomain(w)
	return ok && name == nullSID && domain != ""
}

// sidSpelled reports a who in the SID's string form at a domain, which Names
// answers only for a principal spelled by its SID, since identity spells no
// name that reads as a SID.
func sidSpelled(w string) bool {
	name, _, ok := cutDomain(w)
	if !ok || !strings.HasPrefix(name, "S-1-") {
		return false
	}
	return strings.Trim(name[len("S-1-"):], "0123456789-") == ""
}

// cutDomain splits w at its last '@', where an owner string's domain starts.
func cutDomain(w string) (name, domain string, ok bool) {
	i := strings.LastIndexByte(w, '@')
	if i < 0 {
		return w, "", false
	}
	return w[:i], w[i+1:], true
}
