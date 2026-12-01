package memory_test

import (
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest/memory"
)

// A restart's report of a lost shard to a client whose Recovery is notice is
// held while the node has no notice Callbacks, and delivered to the one
// registered after, carrying the number the restart raised. The client here
// is of NFSv4's kind: the report is picked by its recovery, never its kind.
func TestARestartsNoticeIsHeldForTheNoticeCallbacks(t *testing.T) {
	s := memory.New(t)
	ctx := t.Context()
	f, err := s.Create(ctx, s.Admin(), s.Store.Root, []byte("f"), vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: vfs.Attrs{}.WithMode(0o644)})
	if err != nil {
		t.Fatal(err)
	}
	c := s.Admin()
	info := vfs.ClientInfo{Protocol: entity.ProtocolNFSv4, Name: []byte("host"), Boot: entity.NSMBoot(1), Recovery: entity.RecoverNotice}
	if c.Client, _, err = s.Connect(ctx, c, info, &vfstest.Callbacks{}); err != nil {
		t.Fatalf("Connect of a notice client of NFSv4's kind: %v", err)
	}
	c.Caps = vfs.NLMCaps
	o := vfs.LockOwner{Client: c.Client, Name: []byte("p")}
	r := []vfs.LockRange{{ByteRange: vfs.ByteRange{Offset: 0, Length: 10}, Exclusive: true}}
	if _, err := s.Lock(ctx, c, vfs.Anonymous(f.Handle), vfs.LockReq{Owner: o, Ranges: r}); err != nil {
		t.Fatal(err)
	}

	s = s.Restart(t)
	raised, err := s.Store.Store.NSMState(ctx)
	if err != nil {
		t.Fatal(err)
	}
	cb := &vfstest.Callbacks{}
	if err := s.NoticeCallbacks(ctx, cb); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for len(cb.Delivered()) == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond) // polls the delivery, which runs on a goroutine of its own
	}
	got := cb.Delivered()
	if len(got) != 1 || got[0].Method != "Revoked" {
		t.Fatalf("the notice Callbacks got %+v, want one Revoked", got)
	}
	rv := got[0].Args[0].(vfs.Revocation)
	if rv.Client != c.Client || rv.Reason != vfs.RevokedShardState || rv.State != raised || raised == 0 {
		t.Errorf("the held report is %+v, want client %d's lost shard under the raised state %d", rv, c.Client, raised)
	}
}
