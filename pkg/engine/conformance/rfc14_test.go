//go:build engine_offload

package conformance

import (
	"bytes"
	"net/netip"
	"testing"

	"github.com/cubbit/dittofs/pkg/engine/enginetest"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/openstate"
)

// RFC 14's rows the engine layer checks, through the fixture's open-state
// table.

// stateClient is the address the open-state client of a row connects from.
var stateClient = netip.MustParseAddr("192.0.2.14")

// L9: an open and a lock held on a file never stop its extent's eviction or
// the reclamation of its segments (RFC 14 §9.3). The file is evicted by the
// engine's own loop on occupancy, as TestRFC8B_OccupancyTriggersEviction
// fills the journal, never by the fixture's Evict.
func TestRFC14_L9(t *testing.T) {
	f := offloadFixture(t)
	_, id := f.File("held")
	p := pattern(fileSize, 470)
	offWrite(t, f, id, 0, p)
	ageOut(f)
	offPass(t, f)
	if len(f.Offloaded(id)) == 0 {
		t.Fatal("the held file is not offloaded; the row needs its extent evictable")
	}
	holdOpenAndLock(t, f, id)
	freed := journalOf(t, f).Counters.FreedBytes

	fillWithFilled(t, f)
	_, next := f.File("next")
	eventually(t, "the held file's extent is evicted", func() bool {
		_ = boundedWrite(t, f, f.Share.ID, next, 0, pattern(fileSize, 471))
		return len(f.Offloaded(id)) == 0
	})
	if got := journalOf(t, f).Counters.FreedBytes; got <= freed {
		t.Errorf("the journal freed %d bytes, want above %d: the held file's segments were not reclaimed", got, freed)
	}
	if got := offRead(t, f, id, 0, fileSize); !bytes.Equal(got, p) {
		t.Error("the held file reads other than its bytes after its eviction")
	}
}

// holdOpenAndLock opens file id of the fixture's share for a new NFSv4
// client of the open-state table and takes an exclusive lock on its first
// page, both kept until the test ends.
func holdOpenAndLock(t *testing.T, f *enginetest.Fixture, id entity.FileID) {
	t.Helper()
	ctx := bounded(t)
	owner := f.FS.Admin.Principal
	c := openstate.Client{ClientRecord: entity.ClientRecord{
		Protocol: entity.ProtocolNFSv4, Name: []byte("l9"), Boot: [8]byte{1}, Owner: owner, Protect: true, Recovery: entity.RecoverStatus,
	}, Proved: true}
	pr, err := f.Opens.Clients().Propose(ctx, c, stateClient)
	if err != nil {
		t.Fatalf("propose the client: %v", err)
	}
	client, _, err := f.Opens.Clients().Connect(ctx, c, &pr)
	if err != nil {
		t.Fatalf("connect the client: %v", err)
	}
	who := openstate.Caller{Client: client, Principal: owner}
	key := openstate.FileKey{Share: f.Share.ID, Shard: f.Share.Shard, ID: id}
	if _, err := f.Opens.Opens().Open(ctx, who, key, openstate.OpenRequest{
		Access: entity.ReadData | entity.WriteData, Owner: openstate.LockOwner{Client: client, Name: []byte("open-owner")},
	}); err != nil {
		t.Fatalf("open the file: %v", err)
	}
	if _, err := f.Opens.Locks().Lock(ctx, who, key, openstate.LockReq{
		Owner:  openstate.LockOwner{Client: client, Name: []byte("lock-owner")},
		Open:   openstate.OpenRef{Kind: openstate.RefAnonymous},
		Ranges: []openstate.LockRange{{ByteRange: openstate.ByteRange{Length: pageSize}, Exclusive: true}},
	}); err != nil {
		t.Fatalf("lock the file: %v", err)
	}
}
