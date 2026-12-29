package vfs

import (
	"bytes"
	"errors"
	"testing"

	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/openstate"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// A share grant cut after an open counts from the next call: neither the open
// nor a lock taken through it changes anything more, below the file's end or at
// it, and the open still reads, whatever the file's mode says by then (RFC 19
// §3.1).
func TestAGrantCutAfterAnOpenCountsFromTheNextCall(t *testing.T) {
	d, ctx := newDeleter(t), t.Context()
	h, _ := d.fs.Create(t, d.fs.Admin, d.dir, "f", metadata.Regular(0o666))
	opened := d.opened(t, "f", entity.ReadData|entity.WriteData|entity.AppendData)
	data := []byte("data")
	d.must(t, errOf(d.Write(ctx, d.pc, opened, 0, data, vfs.Unstable)))
	state, err := d.Lock(ctx, d.pc, opened, vfs.LockReq{Owner: vfs.LockOwner{Client: d.pc.Client, Name: []byte("o")}, Ranges: span(0, 10, true)})
	d.must(t, err)
	g := entity.ShareGrant{Share: d.share, Principal: d.alice.Principal, Access: entity.AccessRead}
	d.must(t, errOf(d.cp.SetGrant(ctx, g, grantVersion(t, d.cp, d.share, g.Principal))))
	for name, ref := range map[string]vfs.OpenRef{
		"an open": opened,
		"a lock":  {Kind: openstate.RefLocked, State: state, Handle: h},
	} {
		for _, off := range []int64{0, int64(len(data))} {
			if err := errOf(d.Write(ctx, d.pc, ref, off, []byte("x"), vfs.Unstable)); !errors.Is(err, vfs.ErrAccess) {
				t.Errorf("a write through %s at %d once the grant is read: %v, want ErrAccess", name, off, err)
			}
		}
		if err := errOf(d.Deallocate(ctx, d.pc, ref, 0, 1)); !errors.Is(err, vfs.ErrAccess) {
			t.Errorf("a deallocate through %s once the grant is read: %v, want ErrAccess", name, err)
		}
	}
	d.set(t, h, entity.Attrs{}.WithMode(0o600)) // from here the open alone allows the read
	got := make([]byte, 16)
	if r, err := d.Read(ctx, d.pc, opened, 0, got); err != nil || !bytes.Equal(got[:r.N], data) {
		t.Errorf("a read once the grant is read: %q, %v; want %q", got[:r.N], err, data)
	}
}
