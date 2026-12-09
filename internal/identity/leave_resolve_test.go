package identity_test

import (
	"context"
	"errors"
	"testing"

	pid "github.com/cubbit/dittofs/pkg/identity"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/vfs/vfserr"
)

// RFC 18 §3.5: once the installation is not joined, every call on an
// established pass-through session is refused, while the same principal
// signed in by local NTLM, which gives no SIDs, and the unlink of a
// delete-on-close mark it made are served.
func TestLeaveRefusesPassThroughSessions(t *testing.T) {
	fx := newPassThrough(t)
	res := fx.signedIn(t, "alice in CORP", ntlmStep(string(alicePW), "alice", "CORP", true))
	ctx := context.Background()
	p := entity.SharePolicy{Share: fx.share(t, res.Identity.Evidence.Principal), Squash: entity.SquashNone}
	if _, err := fx.s.Resolve(ctx, res.Identity, p, pid.ReadOnlyNotNarrowed); err != nil {
		t.Fatalf("Resolve of the pass-through session while joined: %v", err)
	}

	fx.apply(t, false)
	if _, err := fx.s.Resolve(ctx, res.Identity, p, pid.ReadOnlyNotNarrowed); !errors.Is(err, vfserr.ErrAccess) {
		t.Errorf("Resolve of the pass-through session after the leave: err %v, want ErrAccess", err)
	}
	local := pid.Identity{Proof: pid.ProofSecret, Client: res.Identity.Client,
		Evidence: pid.Evidence{Name: res.Identity.Evidence.Name, Principal: res.Identity.Evidence.Principal}}
	if _, err := fx.s.Resolve(ctx, local, p, pid.ReadOnlyNotNarrowed); err != nil {
		t.Errorf("Resolve of a local NTLM session after the leave: %v, want served", err)
	}
	if _, err := fx.s.ResolveMark(ctx, res.Identity.Evidence.Principal, p, pid.ReadOnlyNotNarrowed); err != nil {
		t.Errorf("ResolveMark of the pass-through session's principal after the leave: %v, want served", err)
	}
}
