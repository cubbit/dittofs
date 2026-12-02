package memory

import (
	"testing"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// The principals an adapter's test of owners needs, written here for the
// reason the share setup is: an adapter's tests may not import the store's
// entity types.

// AddGroup stores a group named name holding gid, and the SID a group's
// record needs beside it, and answers its principal.
func (s *Service) AddGroup(t *testing.T, name, gid string) vfs.Principal {
	t.Helper()
	g := entity.Group{Principal: entity.NewGroup(), Name: name, IDs: entity.ProtocolIDs{
		{Scheme: entity.SchemeGID, Value: gid}, {Scheme: entity.SchemeSID, Value: "S-1-5-21-1-2-3-" + gid},
	}}
	_, err := s.Store.Store.ControlPlane().PutGroup(t.Context(), g, 0, entity.Alloc{})
	must(t, err)
	return g.Principal
}

// MintUnnamedUser stores a user holding uid, the SID a user's record needs
// beside it, and no name, as the directory mints one whose name another
// principal holds, and answers its principal.
func (s *Service) MintUnnamedUser(t *testing.T, uid string) vfs.Principal {
	t.Helper()
	u := entity.User{Principal: entity.NewUser(), IDs: entity.ProtocolIDs{
		{Scheme: entity.SchemeUID, Value: uid}, {Scheme: entity.SchemeSID, Value: "S-1-5-21-1-2-3-" + uid},
	}}
	must(t, s.Store.Store.Minter().Create(t.Context(), entity.MintBatch{Users: []entity.MintUser{{User: u, Unnamed: true}}}))
	return u.Principal
}
