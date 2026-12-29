package ops

import (
	"encoding/binary"
	"slices"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// A WRITE is stable before its reply where its flag asks it or its open was made
// with FILE_WRITE_THROUGH, and otherwise once it is flushed. An unbuffered one is
// as any other.
func TestWhenAWriteIsStable(t *testing.T) {
	const through, unbuffered = 1, 2 // MS-SMB2 2.2.21
	f := newOpenFile(t, nil)
	stable := f.opens(t, true)
	for _, c := range []struct {
		name  string
		id    wire.FileID
		flags uint32
		want  vfs.Stability
	}{
		{"plain", f.id, 0, vfs.Unstable},
		{"write-through", f.id, through, vfs.FileSync},
		{"unbuffered", f.id, unbuffered, vfs.Unstable},
		{"write-through and unbuffered", f.id, through | unbuffered, vfs.FileSync},
		{"plain, on a write-through open", stable, 0, vfs.FileSync},
	} {
		rep := f.sends(t, 0x0311, writeOf(c.id, 0, c.flags, pattern(5)), vfs.OpWrite)
		if rep.Status != 0 || f.svc.stability != c.want {
			t.Errorf("%s: status %#x, stability %v; want %v", c.name, uint32(rep.Status), f.svc.stability, c.want)
		}
	}
}

// A WRITE through an open made before its share became read-only is
// STATUS_MEDIA_WRITE_PROTECTED.
func TestAWriteOnAShareMadeReadOnly(t *testing.T) {
	f := newOpenFile(t, nil)
	f.Mem.ReadOnly(t, f.Mem.Store.Share.ID)
	if rep := f.sends(t, 0x0311, writeOf(f.id, 0, 0, pattern(5)), vfs.OpWrite); rep.Status != statusMediaWriteProtected {
		t.Errorf("status %#x, want %#x", uint32(rep.Status), uint32(statusMediaWriteProtected))
	}
}

// A WRITE's data starts at most 256 bytes from its header (MS-SMB2 3.3.5.13),
// wherever before that the client put it, and no further than its message ends,
// though it holds no byte.
func TestWhereAWritesDataMayStart(t *testing.T) {
	const place, at = wire.HeaderLen + 2, 0x70
	f := newOpenFile(t, nil)
	for _, c := range []struct {
		start int
		want  core.Status
	}{
		{at, 0}, {0x100, 0}, {0x101, statusInvalidParameter}, {0x170, statusInvalidParameter},
	} {
		msg := slices.Insert(writeOf(f.id, 0, 0, pattern(5)), at, make([]byte, c.start-at)...)
		binary.LittleEndian.PutUint16(msg[place:], uint16(c.start))
		var due []vfs.Op
		if c.want == 0 {
			due = []vfs.Op{vfs.OpWrite}
		}
		if rep := f.sends(t, 0x0311, msg, due...); rep.Status != c.want {
			t.Errorf("data at %#x: status %#x, want %#x", c.start, uint32(rep.Status), uint32(c.want))
		}
	}
	for _, c := range []struct {
		start int
		want  core.Status
		due   []vfs.Op
	}{
		{at, 0, []vfs.Op{vfs.OpWrite}}, {at + 1, statusInvalidParameter, nil}, {0x100, statusInvalidParameter, nil},
	} {
		msg := writeOf(f.id, 0, 0, nil)
		binary.LittleEndian.PutUint16(msg[place:], uint16(c.start))
		if rep := f.sends(t, 0x0311, msg, c.due...); rep.Status != c.want {
			t.Errorf("no data, at %#x of %#x bytes: status %#x, want %#x", c.start, len(msg), uint32(rep.Status), uint32(c.want))
		}
	}
}
