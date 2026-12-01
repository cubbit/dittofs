package memory

import (
	"net/netip"
	"testing"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kvstore/kvstoretest"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// The share setup an adapter's test needs, in the service's terms: an
// adapter's tests may not import the store's entity types, so the records
// are written here, where the store is built.

// AddShare makes a share named name at path, its content bound, on which the
// administrator holds every right and every other principal none, and
// answers its ID and its root's handle.
func (s *Service) AddShare(t *testing.T, name, path string) (vfs.ShareID, vfs.Handle) {
	t.Helper()
	sh := entity.Share{ID: entity.NewShareID(), Name: name, Path: path, Root: entity.NewFileID()}
	cp := s.Store.Store.ControlPlane()
	_, err := kvstoretest.CreateShare(t.Context(), cp, sh)
	must(t, err)
	s.Content.Bind(sh.ID)
	s.grant(t, sh.ID, s.Store.Admin.Principal, entity.AccessAdmin)
	return sh.ID, entity.NewHandle(sh.ID, sh.Root)
}

// Grant gives p read and write on share.
func (s *Service) Grant(t *testing.T, share vfs.ShareID, p vfs.Principal) {
	t.Helper()
	s.grant(t, share, p, entity.AccessReadWrite)
}

// grant sets p's grant on share to a, replacing any it holds.
func (s *Service) grant(t *testing.T, share vfs.ShareID, p vfs.Principal, a entity.ShareAccess) {
	t.Helper()
	cp := s.Store.Store.ControlPlane()
	g, _, err := cp.ShareGrant(t.Context(), share, p)
	must(t, err)
	_, err = cp.SetGrant(t.Context(), entity.ShareGrant{Share: share, Principal: p, Access: a}, g.Version)
	must(t, err)
}

// Policy is what Admit writes into a share's export policy: the flavours
// SECINFO answers and the minimums every caller must meet, by the names the
// management API takes ("sys", "kerberos"; "ticket"; "privacy"), an empty
// minimum the lowest, and the clients admitted, read-write, every one where
// Clients is empty.
type Policy struct {
	Flavors       []string
	MinProof      string
	MinProtection string
	Clients       []netip.Prefix
}

// Admit replaces the flavours, minimums and client rules of share's export
// policy with p's, and keeps the rest of it.
func (s *Service) Admit(t *testing.T, share vfs.ShareID, p Policy) {
	t.Helper()
	cp := s.Store.Store.ControlPlane()
	ep, err := cp.ExportPolicy(t.Context(), share)
	must(t, err)
	expect := ep.Version
	ep.Flavors, ep.MinProof, ep.MinProtection, ep.Clients = nil, entity.ProofNone, entity.ProtectionNone, nil
	for _, f := range p.Flavors {
		var af entity.AuthFlavor
		must(t, af.UnmarshalText([]byte(f)))
		ep.Flavors = append(ep.Flavors, af)
	}
	if p.MinProof != "" {
		must(t, ep.MinProof.UnmarshalText([]byte(p.MinProof)))
	}
	if p.MinProtection != "" {
		must(t, ep.MinProtection.UnmarshalText([]byte(p.MinProtection)))
	}
	for _, c := range p.Clients {
		ep.Clients = append(ep.Clients, entity.ClientRule{Match: entity.ClientMatch{CIDR: c}, Access: entity.AccessReadWrite})
	}
	_, err = cp.PutExportPolicy(t.Context(), ep, expect)
	must(t, err)
}

// Quiesce pauses share, as a move does: every call into it is refused
// ErrDelay.
func (s *Service) Quiesce(t *testing.T, share vfs.ShareID) {
	t.Helper()
	must(t, s.Store.Store.ControlPlane().SetShareState(t.Context(), share, entity.ShareEnabled, entity.ShareQuiesced))
}

// RemoveShare starts share's removal: its path leaves the share list, and
// every handle into it is stale.
func (s *Service) RemoveShare(t *testing.T, share vfs.ShareID) {
	t.Helper()
	sh, _, err := s.Store.Store.ShareIndex().Share(t.Context(), share)
	must(t, err)
	must(t, s.Store.Store.ControlPlane().DeleteShare(t.Context(), share, entity.SnapshotsRefuse, sh.Generation))
}
