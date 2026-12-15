package enginetest

import (
	"net/netip"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/openstate"
)

// stateClient is the address HoldOpenAndLock's client connects from.
var stateClient = netip.MustParseAddr("192.0.2.14")

// HoldOpenAndLock opens file id of the fixture's share, for reading and
// writing, for a new NFSv4 client of the running open-state table, and takes
// an exclusive lock on its first n bytes; both are kept until the test ends.
func (f *Fixture) HoldOpenAndLock(id entity.FileID, n int64) {
	f.t.Helper()
	ctx := f.t.Context()
	owner := f.FS.Admin.Principal
	c := openstate.Client{ClientRecord: entity.ClientRecord{
		Protocol: entity.ProtocolNFSv4, Name: []byte("held"), Boot: [8]byte{1}, Owner: owner, Protect: true, Recovery: entity.RecoverStatus,
	}, Proved: true}
	pr, err := f.Opens.Clients().Propose(ctx, c, stateClient)
	if err != nil {
		f.t.Fatalf("fixture: propose the client: %v", err)
	}
	client, _, err := f.Opens.Clients().Connect(ctx, c, &pr)
	if err != nil {
		f.t.Fatalf("fixture: connect the client: %v", err)
	}
	who := openstate.Caller{Client: client, Principal: owner}
	key := openstate.FileKey{Share: f.Share.ID, Shard: f.Share.Shard, ID: id}
	if _, err := f.Opens.Opens().Open(ctx, who, key, openstate.OpenRequest{
		Access: entity.ReadData | entity.WriteData, Owner: openstate.LockOwner{Client: client, Name: []byte("open-owner")},
	}); err != nil {
		f.t.Fatalf("fixture: open the file: %v", err)
	}
	if _, err := f.Opens.Locks().Lock(ctx, who, key, openstate.LockReq{
		Owner:  openstate.LockOwner{Client: client, Name: []byte("lock-owner")},
		Open:   openstate.OpenRef{Kind: openstate.RefAnonymous},
		Ranges: []openstate.LockRange{{ByteRange: openstate.ByteRange{Length: uint64(n)}, Exclusive: true}},
	}); err != nil {
		f.t.Fatalf("fixture: lock the file: %v", err)
	}
}
