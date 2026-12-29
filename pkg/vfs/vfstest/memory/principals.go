package memory

import (
	"bytes"
	"strconv"
	"testing"

	"github.com/cubbit/dittofs/pkg/auth/sid"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// The principals an adapter's test of owners needs, written here for the
// reason the share setup is: an adapter's tests may not import the store's
// entity types.

// storedSID is the SID of the account rid of a domain of the tests' own, in
// the binary form a record holds.
func storedSID(rid string) entity.ProtocolID {
	var b bytes.Buffer
	sid.EncodeSID(&b, sid.ParseSIDMust("S-1-5-21-1-2-3-"+rid))
	return entity.ProtocolID{Scheme: entity.SchemeSID, Value: b.String()}
}

// AddGroup adds a local group called name holding gid and a SID of the
// installation's domain, and answers its principal.
func (s *Service) AddGroup(t testing.TB, name string, gid uint32) vfs.Principal {
	t.Helper()
	g := entity.Group{Principal: entity.NewGroup(), Name: name, IDs: entity.ProtocolIDs{{Scheme: entity.SchemeGID, Value: strconv.FormatUint(uint64(gid), 10)}}}
	_, err := s.Store.Store.ControlPlane().PutGroup(t.Context(), g, 0, entity.Alloc{RID: true})
	must(t, err)
	return g.Principal
}

// AddMember makes the user or group member a direct member of group.
func (s *Service) AddMember(t testing.TB, group, member vfs.Principal) {
	t.Helper()
	must(t, s.Store.Store.ControlPlane().AddMember(t.Context(), entity.Membership{Group: group, Member: member}))
}

// RemoveUser deletes the user p, so p names a deleted principal, and
// applies the identity server a new State, as a node does after the change.
func (s *Service) RemoveUser(t testing.TB, p vfs.Principal) {
	t.Helper()
	u, err := s.Store.Store.Principals().User(t.Context(), p)
	must(t, err)
	must(t, s.Store.Store.ControlPlane().DeleteUser(t.Context(), p, u.Generation))
	s.reapply(t)
}

// DisableUser marks the user p disabled, so p names a disabled principal,
// and applies the identity server a new State, as RemoveUser does.
func (s *Service) DisableUser(t testing.TB, p vfs.Principal) {
	t.Helper()
	u, err := s.Store.Store.Principals().User(t.Context(), p)
	must(t, err)
	u.Disabled = true
	_, err = s.Store.Store.ControlPlane().PutUser(t.Context(), u, u.Generation, entity.Alloc{})
	must(t, err)
	s.reapply(t)
}

// MintUnnamedUser stores a user holding uid, the SID a user's record needs
// beside it, and no name, as the directory mints one whose name another
// principal holds, and answers its principal.
func (s *Service) MintUnnamedUser(t *testing.T, uid string) vfs.Principal {
	t.Helper()
	u := entity.User{Principal: entity.NewUser(), IDs: entity.ProtocolIDs{
		{Scheme: entity.SchemeUID, Value: uid}, storedSID(uid),
	}}
	must(t, s.Store.Store.Minter().Create(t.Context(), entity.MintBatch{Users: []entity.MintUser{{User: u, Unnamed: true}}}))
	return u.Principal
}
