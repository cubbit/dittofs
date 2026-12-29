package memory

import (
	"encoding/json"
	"errors"
	"net/netip"
	"strconv"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/identity"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv/kvtest"
	"github.com/cubbit/dittofs/pkg/metadata/metadatatest"
	"github.com/cubbit/dittofs/pkg/openstate"
	"github.com/cubbit/dittofs/pkg/sim"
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
	_, err := metadatatest.CreateShare(t.Context(), cp, sh)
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

// GrantEveryone gives every caller read and write on share, one that proved
// nothing included.
func (s *Service) GrantEveryone(t *testing.T, share vfs.ShareID) {
	t.Helper()
	s.grant(t, share, entity.Everyone, entity.AccessReadWrite)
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

// ReadOnly marks share's export policy read-only, the ceiling every caller's
// admission is narrowed to, and keeps the rest of it.
func (s *Service) ReadOnly(t *testing.T, share vfs.ShareID) {
	t.Helper()
	cp := s.Store.Store.ControlPlane()
	ep, err := cp.ExportPolicy(t.Context(), share)
	must(t, err)
	expect := ep.Version
	ep.ReadOnly = true
	_, err = cp.PutExportPolicy(t.Context(), ep, expect)
	must(t, err)
}

// SMBFlags replaces the SMB flags of share's export policy with flags, none
// when zero, and keeps the rest of it.
func (s *Service) SMBFlags(t *testing.T, share vfs.ShareID, flags vfs.SMBFlags) {
	t.Helper()
	cp := s.Store.Store.ControlPlane()
	ep, err := cp.ExportPolicy(t.Context(), share)
	must(t, err)
	expect := ep.Version
	ep.SMB = flags
	_, err = cp.PutExportPolicy(t.Context(), ep, expect)
	must(t, err)
}

// RenameServer sets identity.netbios_name to name, the server's own name
// from then on.
func (s *Service) RenameServer(t testing.TB, name string) {
	t.Helper()
	cp := s.Store.Store.ControlPlane()
	scope := entity.SettingScope{Kind: entity.ScopeInstallation}
	was, _, err := cp.Setting(t.Context(), scope, identity.NetBIOSNameSetting)
	must(t, err)
	value, err := json.Marshal(name)
	must(t, err)
	_, err = cp.PutSetting(t.Context(), entity.Setting{Scope: scope, Key: identity.NetBIOSNameSetting, Value: value}, was.Generation)
	must(t, err)
	s.reapply(t)
}

// SquashRoot sets whether share's export policy squashes a root caller to
// the share's anonymous principal, as a new share's does, and keeps the rest
// of it.
func (s *Service) SquashRoot(t *testing.T, share vfs.ShareID, squash bool) {
	t.Helper()
	to := entity.SquashNone
	if squash {
		to = entity.SquashRoot
	}
	s.squash(t, share, to)
}

// SquashAll makes share's export policy squash every caller to the share's
// anonymous principal, and keeps the rest of it.
func (s *Service) SquashAll(t *testing.T, share vfs.ShareID) {
	t.Helper()
	s.squash(t, share, entity.SquashAll)
}

func (s *Service) squash(t *testing.T, share vfs.ShareID, to entity.Squash) {
	t.Helper()
	cp := s.Store.Store.ControlPlane()
	ep, err := cp.ExportPolicy(t.Context(), share)
	must(t, err)
	expect := ep.Version
	ep.Squash = to
	_, err = cp.PutExportPolicy(t.Context(), ep, expect)
	must(t, err)
}

// Limit holds p, or the whole share for the zero principal, to n bytes on
// share: a hard limit in place of any quota it had there.
func (s *Service) Limit(t *testing.T, share vfs.ShareID, p vfs.Principal, n int64) {
	t.Helper()
	s.Limits(t, share, p, 0, n)
}

// Limits is Limit with a soft limit too, 0 for none of either.
func (s *Service) Limits(t *testing.T, share vfs.ShareID, p vfs.Principal, soft, hard int64) {
	t.Helper()
	cp := s.Store.Store.ControlPlane()
	q, _, err := cp.Quota(t.Context(), share, p)
	must(t, err)
	_, err = cp.SetQuota(t.Context(), share, entity.Quota{Principal: p, Soft: entity.Limit{Bytes: soft}, Hard: entity.Limit{Bytes: hard}}, q.Version)
	must(t, err)
}

// Unserve makes share one the node has read but not bound, as a node holds a
// share between its create and the reconcile pass that binds it: every call
// into it is refused ErrDelay until Serve.
func (s *Service) Unserve(share vfs.ShareID) { s.unserved.Store(share, struct{}{}) }

// Serve binds share again after Unserve.
func (s *Service) Serve(share vfs.ShareID) { s.unserved.Delete(share) }

// Quiesce pauses share, as a move does: every call into it is refused
// ErrDelay.
func (s *Service) Quiesce(t *testing.T, share vfs.ShareID) {
	t.Helper()
	must(t, s.Store.Store.ControlPlane().SetShareState(t.Context(), share, entity.ShareEnabled, entity.ShareQuiesced))
}

// RemoveShare removes share as far as a node's removal ends its live state:
// its path leaves the share list, every handle into it is stale, the calls
// into it are joined, and its open state is dropped, each holder and waiter
// told.
func (s *Service) RemoveShare(t *testing.T, share vfs.ShareID) {
	t.Helper()
	sh, _, err := s.Store.Store.ShareIndex().Share(t.Context(), share)
	must(t, err)
	must(t, s.Store.Store.ControlPlane().DeleteShare(t.Context(), share, entity.SnapshotsRefuse, sh.Generation))
	must(t, s.fs.JoinShare(t.Context(), share))
	must(t, s.open.Recovery().DropShare(t.Context(), share, openstate.ShareRemoved, netip.Addr{}))
}

// AddUser adds a user record called name holding the uid uid, as an AUTH_SYS
// caller claims it, and the SID S-1-5-21-1-2-3-<uid>, since a uid needs one
// beside it, and answers its principal. It holds no share grant.
func (s *Service) AddUser(t testing.TB, name string, uid uint32) vfs.Principal {
	t.Helper()
	id := strconv.FormatUint(uint64(uid), 10)
	u := entity.User{Principal: entity.NewUser(), Name: name, IDs: entity.ProtocolIDs{{Scheme: entity.SchemeUID, Value: id}, storedSID(id)}}
	_, err := s.Store.Store.ControlPlane().PutUser(t.Context(), u, 0, entity.Alloc{})
	must(t, err)
	return u.Principal
}

// FailUserReads fails every read of a user record, and of the index from a
// protocol ID to its user, with a store error from then on, so resolving a
// caller fails as a store that cannot answer does.
func (s *Service) FailUserReads(t *testing.T) {
	t.Helper()
	fail := sim.FaultAction{Err: errors.New("memory: injected store fault")}
	sch, err := sim.NewSchedule(1, sim.NewTestClock(time.Unix(0, 0)),
		sim.Rule{Op: kvtest.OpGet, Key: "U‖*", Action: fail},
		sim.Rule{Op: kvtest.OpGet, Key: "PX*", Action: fail})
	must(t, err)
	s.faults.SetFault(sch)
}

// FailClientDeletes fails every delete of a client record, and of the keys
// under it, with a store error from then on, so an expiry finds a lapsed
// client and leaves it known with its lease ended, its state not released:
// the state between a lease's end and the sweep that ends it.
func (s *Service) FailClientDeletes(t *testing.T) {
	t.Helper()
	sch, err := sim.NewSchedule(1, sim.NewTestClock(time.Unix(0, 0)),
		sim.Rule{Op: kvtest.OpDelete, Key: "CL‖*", Action: sim.FaultAction{Err: errors.New("memory: injected store fault")}})
	must(t, err)
	s.faults.SetFault(sch)
}
