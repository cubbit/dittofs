package vfs

import (
	"bytes"
	"errors"
	"testing"

	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// A share grant cut after an open counts from the next call: the open writes
// nothing more, below the file's end or at it, and still reads (RFC 19 §3.1).
func TestAGrantCutAfterAnOpenCountsFromTheNextCall(t *testing.T) {
	d, ctx := newDeleter(t), t.Context()
	d.fs.Create(t, d.fs.Admin, d.dir, "f", metadata.Regular(0o666))
	ref := d.opened(t, "f", entity.ReadData|entity.WriteData|entity.AppendData)
	data := []byte("data")
	d.must(t, errOf(d.Write(ctx, d.pc, ref, 0, data, vfs.Unstable)))
	g := entity.ShareGrant{Share: d.share, Principal: d.alice.Principal, Access: entity.AccessRead}
	d.must(t, errOf(d.cp.SetGrant(ctx, g, grantVersion(t, d.cp, d.share, g.Principal))))
	for _, off := range []int64{0, int64(len(data))} {
		if err := errOf(d.Write(ctx, d.pc, ref, off, []byte("x"), vfs.Unstable)); !errors.Is(err, vfs.ErrAccess) {
			t.Errorf("a write at %d once the grant is read: %v, want ErrAccess", off, err)
		}
	}
	got := make([]byte, 16)
	if r, err := d.Read(ctx, d.pc, ref, 0, got); err != nil || !bytes.Equal(got[:r.N], data) {
		t.Errorf("a read once the grant is read: %q, %v; want %q", got[:r.N], err, data)
	}
}
