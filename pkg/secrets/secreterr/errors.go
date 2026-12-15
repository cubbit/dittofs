// Package secreterr holds the secret provider's refusals, apart from the
// provider, so a caller that only answers them by name, such as the
// management API, imports none of what the provider is built on.
package secreterr

import "errors"

var (
	// ErrWrongRole is a call naming a role other than the one its kind is
	// sealed under.
	ErrWrongRole = errors.New("secrets: wrong role for the secret's kind")
	// ErrWrongKind is a reference whose stored secret is of another kind or
	// owner than the caller expects.
	ErrWrongKind = errors.New("secrets: secret of another kind or owner")
	// ErrNoRoleKey is a call naming a role whose wrapping key this node does
	// not hold. RFC 13 §7 has Resolve fail this way and names no error; Seal
	// refuses the same. It is no wrong role: the role is the right one for
	// the kind.
	ErrNoRoleKey = errors.New("secrets: this node holds no key of the role")
	// ErrKindChanged is a new version naming another kind or owner than the
	// stored one.
	ErrKindChanged = errors.New("secrets: a new version changes the kind or owner")
	// ErrUnproven is a remote store's credential refused whatever its value:
	// a new version of one, and, through the API, every set of one, a first
	// set too.
	//
	// decision: a remote store's credential changes only once the store's
	// capability check finds the namespace's claim at the location it
	// reaches (RFC 13 §5.2). Neither is built, and a check without the claim
	// would pass any reachable bucket, so the change is refused and fails
	// closed. Withdraw when both are built.
	ErrUnproven = errors.New("secrets: credential change cannot be proven yet (RFC 13 §5.2)")
)
