package memory_test

import (
	"net/netip"
	"reflect"
	"testing"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest/memory"
)

// Admit replaces a share's flavours, minimums and client rules, an empty
// minimum the lowest, and keeps every other field of its export policy as it
// was: read-only, squash, the anonymous principal, the SMB flags and
// ManageGIDs.
func TestAdmitKeepsTheRestOfThePolicy(t *testing.T) {
	s := memory.New(t)
	ctx, cp := t.Context(), s.Store.Store.ControlPlane()
	share, _ := s.AddShare(t, "s", "/s")
	old, err := cp.ExportPolicy(ctx, share)
	must(t, err)
	kept := entity.ExportPolicy{
		Share: share, ReadOnly: true, Squash: entity.SquashAll, Anonymous: s.Store.Admin.Principal,
		SMB: entity.SMBEncrypt, ManageGIDs: true,
		Flavors: []entity.AuthFlavor{entity.FlavorNone}, MinProof: entity.ProofClaimed,
		Clients: []entity.ClientRule{{Match: entity.ClientMatch{CIDR: netip.MustParsePrefix("192.168.0.0/16")}, Access: entity.AccessRead}},
	}
	_, err = cp.PutExportPolicy(ctx, kept, old.Version)
	must(t, err)
	lab := netip.MustParsePrefix("10.0.0.0/8")
	for _, c := range []struct {
		name string
		in   memory.Policy
		want entity.ExportPolicy // the fields Admit writes
	}{
		{"Kerberos from the lab", memory.Policy{Flavors: []string{"kerberos"}, MinProof: "ticket", MinProtection: "privacy", Clients: []netip.Prefix{lab}},
			entity.ExportPolicy{Flavors: []entity.AuthFlavor{entity.FlavorKerberos}, MinProof: entity.ProofTicket, MinProtection: entity.ProtectionPrivacy,
				Clients: []entity.ClientRule{{Match: entity.ClientMatch{CIDR: lab}, Access: entity.AccessReadWrite}}}},
		{"nothing named", memory.Policy{}, entity.ExportPolicy{}},
	} {
		s.Admit(t, share, c.in)
		got, err := cp.ExportPolicy(ctx, share)
		must(t, err)
		if got.ReadOnly != kept.ReadOnly || got.Squash != kept.Squash || got.Anonymous != kept.Anonymous ||
			got.SMB != kept.SMB || got.ManageGIDs != kept.ManageGIDs {
			t.Errorf("%s: the policy is %+v, want read-only, squash, anonymous, SMB and ManageGIDs kept from %+v", c.name, got, kept)
		}
		if !reflect.DeepEqual(got.Flavors, c.want.Flavors) || got.MinProof != c.want.MinProof ||
			got.MinProtection != c.want.MinProtection || !reflect.DeepEqual(got.Clients, c.want.Clients) {
			t.Errorf("%s: flavours %v, minimums %v and %v, clients %v; want %v, %v and %v, %v", c.name,
				got.Flavors, got.MinProof, got.MinProtection, got.Clients, c.want.Flavors, c.want.MinProof, c.want.MinProtection, c.want.Clients)
		}
	}
}
