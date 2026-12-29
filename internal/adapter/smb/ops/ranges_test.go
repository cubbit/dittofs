package ops

import (
	"bytes"
	"context"
	"errors"
	"math"
	"slices"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/adaptertest/smbharness"
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/ops/ioctl"
	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest"
)

// The control codes of a file's data, marker, ID and snapshots (MS-FSCC 2.3,
// MS-SMB2 2.2.31).
const (
	setZeroData          = 0x000980C8
	queryAllocatedRanges = 0x000940CF
	setSparse            = 0x000900C4
	getObjectID          = 0x0009009C
	createOrGetObjectID  = 0x000900C0
	enumerateSnapshots   = 0x00144064

	writeAttributes = 0x00000100 // MS-SMB2 2.2.13.1.1

	block       = 4096
	rangeLen    = 16
	mostRanges  = 4096
	noRangeRoom = 8 << 20
)

// extent is a range of a file, as FILE_ALLOCATED_RANGE_BUFFER has it.
type extent struct{ off, n int64 }

func rangesOf(x ...extent) []byte {
	var b []byte
	for _, e := range x {
		b = append(b, le(e.off, e.n)...)
	}
	return b
}

// holed makes the file name, size bytes with a block of data at each of blocks
// and holes between.
func (f *opened) holed(t *testing.T, name string, size int64, blocks ...int64) {
	t.Helper()
	f.spread(t, name, size, block, blocks...)
}

// spread is holed with blocks of unit bytes.
func (f *opened) spread(t *testing.T, name string, size, unit int64, blocks ...int64) {
	t.Helper()
	h := f.make(t, name, vfs.CreateArgs{Kind: vfs.CreateRegular})
	if _, err := f.Mem.SetAttr(t.Context(), f.Mem.Admin(), vfs.Target{H: h}, vfs.AttrChange{Attrs: vfs.Attrs{}.WithSize(size)}); err != nil {
		t.Fatal(err)
	}
	for _, at := range blocks {
		if _, err := f.Mem.Write(t.Context(), f.Mem.Admin(), vfs.Anonymous(h), at*unit, bytes.Repeat([]byte{'d'}, int(unit)), vfs.Unstable); err != nil {
			t.Fatal(err)
		}
	}
}

// asksRanges fails t where a query of x with room bytes is not answered want
// with the ranges got.
func (f *opened) asksRanges(t *testing.T, what string, id wire.FileID, x extent, room uint32, want core.Status, got ...extent) {
	t.Helper()
	body := rangesOf(got...)
	if want == statusBufferTooSmall {
		body = le(uint32(4), uint32(0), uint32(rangeLen)) // an error context of the 4 bytes that say one range
	}
	if status, out := f.control(t, queryAllocatedRanges, id, rangesOf(x), room, false); status != want || !bytes.Equal(out, body) {
		t.Errorf("%s, with room for %d bytes: answered %#x with %.99x, want %#x with %.99x", what, room, uint32(status), out, uint32(want), body)
	}
}

// A query answers the file's data within the range asked, whole ranges alone,
// and as many as the client has room for, cut where there are more.
func TestAQueryOfAllocatedRanges(t *testing.T) {
	f := newOpened(t, 0)
	const size = 5 * block // data, hole, data, hole
	f.holed(t, "f", size, 0, 2)
	id := f.open(t, "f", readData, 0)
	first, second, all := extent{0, block}, extent{2 * block, block}, extent{0, size}
	for _, room := range []uint32{0, 15} {
		f.asksRanges(t, "all of it", id, all, room, statusBufferTooSmall)
		f.asksRanges(t, "a hole", id, extent{block, 10}, room, statusBufferTooSmall)
		f.asksRanges(t, "no byte", id, extent{0, 0}, room, 0)
		f.asksRanges(t, "from the end", id, extent{size, 10}, room, 0)
		f.asksRanges(t, "from past the end", id, extent{size + 1, 10}, room, 0)
	}
	for _, room := range []uint32{16, 31} {
		f.asksRanges(t, "all of it", id, all, room, statusBufferOverflow, first)
		f.asksRanges(t, "the first range and the hole after it", id, extent{0, 2 * block}, room, 0, first)
	}
	for _, c := range []struct {
		what string
		x    extent
		want []extent
	}{
		{"all of it", all, []extent{first, second}},
		{"far past its end", extent{0, math.MaxInt64}, []extent{first, second}},
		{"inside the data", extent{10, 20}, []extent{{10, 20}}},
		{"across the hole", extent{block - 1, block + 2}, []extent{{block - 1, 1}, {2 * block, 1}}},
		{"up to the data", extent{block, block}, nil},
		{"inside the second data", extent{2*block + 5, size}, []extent{{2*block + 5, block - 5}}},
		{"the hole at its end", extent{3 * block, size}, nil},
	} {
		f.asksRanges(t, c.what, id, c.x, 32, 0, c.want...)
	}
	for _, x := range []extent{{-1, 1}, {0, -1}, {1, math.MaxInt64}, {math.MinInt64, 0}} {
		f.asksRanges(t, "a range no file has", id, x, 32, statusInvalidParameter)
	}
	if status, _ := f.control(t, queryAllocatedRanges, id, make([]byte, rangeLen-1), 32, false); status != statusInvalidParameter {
		t.Errorf("an input a byte short is answered %#x, want %#x", uint32(status), uint32(statusInvalidParameter))
	}
}

// A query answers 4096 ranges at most, cut, and a second from there the last.
func TestAQueryOfManyRanges(t *testing.T) {
	f := newOpened(t, 0)
	var blocks []int64
	var want []extent
	for i := range int64(mostRanges + 1) {
		blocks = append(blocks, 2*i)
		want = append(want, extent{2 * i, 1})
	}
	const size = 2*mostRanges + 1
	f.spread(t, "f", size, 1, blocks...)
	id := f.open(t, "f", readData, 0)
	f.asksRanges(t, "every range", id, extent{0, size}, noRangeRoom, statusBufferOverflow, want[:mostRanges]...)
	from := want[mostRanges-1].off + 1
	f.asksRanges(t, "the rest", id, extent{from, size - from}, noRangeRoom, 0, want[mostRanges])
}

// sought sends a query of the file's 7 blocks, with do run as its nth Seek
// arrives, and answers its status and its output.
func (f *opened) sought(t *testing.T, id wire.FileID, n int, do func()) (core.Status, []byte) {
	t.Helper()
	held := make(chan struct{})
	var holds []*vfstest.Hold
	for range n {
		holds = append(holds, f.Faults.Hold(vfs.OpSeek))
	}
	go func() {
		defer close(held)
		for i, h := range holds {
			<-h.Reached()
			if i == n-1 {
				do()
			}
			h.Release()
		}
	}()
	status, out := f.control(t, queryAllocatedRanges, id, rangesOf(extent{0, 7 * block}), 64, false)
	<-held
	return status, out
}

// A query a Seek delays past its time answers what it found as cut, so none is
// taken for the last, and one that found nothing the Seek's error. Any other
// error is the query's own.
func TestAQueryOfRangesCutShort(t *testing.T) {
	delay := &vfs.Delay{Cause: vfs.DelayJournal}
	for _, c := range []struct {
		name string
		at   int // the Seek that fails: a query makes two for each range
		err  error
		want core.Status
		got  []extent
	}{
		{"the first", 1, delay, statusIODeviceError, nil},
		{"the end of the first range", 2, delay, statusIODeviceError, nil},
		{"the end of the third", 6, delay, statusBufferOverflow, []extent{{0, block}, {2 * block, block}}},
		{"the one after three ranges", 7, delay, statusBufferOverflow, []extent{{0, block}, {2 * block, block}, {4 * block, block}}},
		{"one that is no delay", 7, vfs.ErrCorrupt, wire.StatusFileCorruptError, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newOpened(t, 0)
			f.holed(t, "f", 7*block, 0, 2, 4, 6)
			id := f.open(t, "f", readData, 0)
			for range c.at - 1 {
				f.Faults.Hold(vfs.OpSeek).Release()
			}
			f.Faults.Fail(vfs.OpSeek, c.err)
			status, out := f.control(t, queryAllocatedRanges, id, rangesOf(extent{0, 7 * block}), 64, false)
			if status != c.want || !bytes.Equal(out, rangesOf(c.got...)) {
				t.Errorf("answered %#x with % x, want %#x with % x", uint32(status), out, uint32(c.want), rangesOf(c.got...))
			}
		})
	}
}

// expiring is a context whose deadline passes when over is closed.
type expiring struct {
	context.Context
	over chan struct{}
}

func (c expiring) Done() <-chan struct{} { return c.over }

func (c expiring) Err() error {
	select {
	case <-c.over:
		return context.DeadlineExceeded
	default:
		return nil
	}
}

// A query whose deadline passes answers the ranges it found as cut, whatever
// error the service gives for it.
func TestAQueryOfRangesPastItsDeadline(t *testing.T) {
	f := newOpened(t, 0)
	f.holed(t, "f", 7*block, 0, 2, 4, 6)
	id := f.open(t, "f", readData, 0)
	open, _ := f.state.Files.Get(f.state.Tree.ID, id)
	for range 4 { // the two of each of the first two ranges
		f.Faults.Hold(vfs.OpSeek).Release()
	}
	fifth := f.Faults.Hold(vfs.OpSeek)
	f.Faults.Fail(vfs.OpSeek, vfs.ErrUnavailable)
	ctx := expiring{t.Context(), make(chan struct{})}
	go func() {
		<-fifth.Reached()
		close(ctx.over)
		fifth.Release()
	}()
	query := ioctl.Table(&ioctl.Handlers{VFS: f.Rec})[queryAllocatedRanges]
	out, err := query.Run(ctx, &core.Request{Call: f.call, Version: 0x0311, State: f.state}, ioctl.Call{Open: open, Input: rangesOf(extent{0, 7 * block}), Room: 64})
	if want := rangesOf(extent{0, block}, extent{2 * block, block}); !errors.Is(err, ioctl.ErrRangesCut) || !bytes.Equal(out, want) {
		t.Errorf("answered % x, %v; want the ranges cut after % x", out, err, want)
	}
}

// A query goes on over a file changed between two of its Seeks: a truncate ends
// it at the new end, a success, and data zeroed once it was found is no range.
func TestAQueryOfRangesOfAFileChangedMeanwhile(t *testing.T) {
	truncate := func(f *opened, h vfs.Handle, blocks int64) error {
		_, err := f.Mem.SetAttr(t.Context(), f.Mem.Admin(), vfs.Target{H: h}, vfs.AttrChange{Attrs: vfs.Attrs{}.WithSize(blocks * block)})
		return err
	}
	for name, c := range map[string]struct {
		at   int // the Seek the change comes before: a query makes two for each range
		does func(f *opened, h vfs.Handle) error
		want []extent
	}{
		"cut before a range's start is sought": {3, func(f *opened, h vfs.Handle) error { return truncate(f, h, 1) }, []extent{{0, block}}},
		"cut before its end is sought":         {4, func(f *opened, h vfs.Handle) error { return truncate(f, h, 2) }, []extent{{0, block}}},
		"zeroed before its end is sought": {4, func(f *opened, h vfs.Handle) error {
			_, err := f.Mem.Deallocate(t.Context(), f.Mem.Admin(), vfs.Anonymous(h), 2*block, block)
			return err
		}, []extent{{0, block}, {4 * block, block}, {6 * block, block}}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newOpened(t, 0)
			f.holed(t, "f", 7*block, 0, 2, 4, 6)
			id := f.open(t, "f", readData, 0)
			h, _, err := f.Mem.Lookup(t.Context(), f.Mem.Admin(), f.Mem.Store.Root, []byte("f"))
			if err != nil {
				t.Fatal(err)
			}
			status, out := f.sought(t, id, c.at, func() {
				if err := c.does(f, h); err != nil {
					t.Error(err)
				}
			})
			if status != 0 || !bytes.Equal(out, rangesOf(c.want...)) {
				t.Errorf("answered %#x with % x, want success with % x", uint32(status), out, rangesOf(c.want...))
			}
		})
	}
}

// A zero clears its range up to the file's end, which it never moves, and one
// whose range is none is refused.
func TestAZeroedRange(t *testing.T) {
	f := newOpened(t, 0)
	id := wire.FileID{}
	for _, c := range []struct {
		name     string
		from, to int64
		want     core.Status
		holds    string
	}{
		{"inside", 2, 4, 0, "ab\x00\x00efgh"},
		{"across the end", 6, 100, 0, "abcdef\x00\x00"},
		{"past the end", 8, 100, 0, "abcdefgh"},
		{"of no byte", 3, 3, 0, "abcdefgh"},
		{"as far as an offset goes", 0, math.MaxInt64, 0, "\x00\x00\x00\x00\x00\x00\x00\x00"},
		{"that ends before it starts", 4, 3, statusInvalidParameter, "abcdefgh"},
		{"from -1", -1, 4, statusInvalidParameter, "abcdefgh"},
		{"up to -1", 0, -1, statusInvalidParameter, "abcdefgh"},
	} {
		f.put(t, c.name, []byte("abcdefgh"))
		id = f.open(t, c.name, readData|writeData, 0)
		if status, out := f.control(t, setZeroData, id, le(c.from, c.to), 0, c.want == 0); status != c.want || len(out) != 0 {
			t.Errorf("a zero %s is answered %#x with % x, want %#x alone", c.name, uint32(status), out, uint32(c.want))
		}
		f.holds(t, "a zero "+c.name, c.name, []byte(c.holds))
	}
	if status, _ := f.control(t, setZeroData, id, make([]byte, 15), 0, false); status != statusInvalidParameter {
		t.Errorf("an input a byte short is answered %#x, want %#x", uint32(status), uint32(statusInvalidParameter))
	}
}

// The open's rights, the file's type and another open's lock refuse a zero and a
// query, one of no byte too.
func TestRangesAreJudged(t *testing.T) {
	f := newOpened(t, 0)
	f.put(t, "f", pattern(20))
	write, read := f.open(t, "f", writeData, 0), f.open(t, "f", readData, 0)
	f.make(t, "dir", vfs.CreateArgs{Kind: vfs.CreateDir})
	dir := f.open(t, "dir", readData|writeData, directoryFile)
	for _, n := range []int64{0, 5} {
		f.asksRanges(t, "a query through an open that may not read", write, extent{0, n}, 32, statusAccessDenied)
		f.asksRanges(t, "a query of a directory", dir, extent{0, n}, 32, statusInvalidParameter)
		for _, c := range []struct {
			name string
			id   wire.FileID
			want core.Status
		}{{"through an open that may not write", read, statusAccessDenied}, {"of a directory", dir, statusInvalidParameter}} {
			if status, _ := f.control(t, setZeroData, c.id, le(int64(0), n), 0, true); status != c.want {
				t.Errorf("a zero of %d bytes %s is answered %#x, want %#x", n, c.name, uint32(status), uint32(c.want))
			}
		}
	}
	lock := smbharness.Request{Msg: lockOf(read, 0, one(0, 10, exclusive|failNow)...), Version: 0x0311, Call: f.call, State: f.state, Expect: adaptertest.Expect{Call: vfs.OpLock}}
	if rep := smbharness.Row(t, f.Runner, f.table, lock); rep.Status != 0 {
		t.Fatalf("the lock is answered %#x", uint32(rep.Status))
	}
	if status, _ := f.control(t, setZeroData, write, le(int64(5), int64(15)), 0, true); status != statusFileLockConflict {
		t.Errorf("a zero of a range another open locked is answered %#x, want %#x", uint32(status), uint32(statusFileLockConflict))
	}
	holder, _ := f.state.Files.Get(f.state.Tree.ID, read)
	got := make([]byte, 20)
	if _, err := f.Mem.Read(t.Context(), f.call, holder.Ref, 0, got); err != nil || !bytes.Equal(got, pattern(20)) {
		t.Errorf("a zero refused leaves % x (%v), want % x", got, err, pattern(20))
	}
}

// SET_SPARSE sets the marker, or clears it where its first byte is 0, and changes
// neither another attribute nor the file's holes.
func TestSetSparse(t *testing.T) {
	f := newOpened(t, 0)
	f.holed(t, "f", 3*block, 0, 2)
	h, _, err := f.Mem.Lookup(t.Context(), f.Mem.Admin(), f.Mem.Store.Root, []byte("f"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Mem.SetAttr(t.Context(), f.Mem.Admin(), vfs.Target{H: h}, vfs.AttrChange{Attrs: vfs.Attrs{}.WithFlags(vfs.FlagHidden)}); err != nil {
		t.Fatal(err)
	}
	id := f.open(t, "f", readData|writeAttributes, 0)
	for _, c := range []struct {
		name  string
		input []byte
		want  vfs.FileFlags
	}{
		{"no input", nil, vfs.FlagSparse},
		{"0", []byte{0}, 0},
		{"1", []byte{1}, vfs.FlagSparse},
		{"0 and more", []byte{0, 1, 1, 1}, 0},
		{"0xFF", []byte{0xFF}, vfs.FlagSparse},
	} {
		if status, out := f.control(t, setSparse, id, c.input, 0, true); status != 0 || len(out) != 0 {
			t.Errorf("%s: answered %#x with % x, want success alone", c.name, uint32(status), out)
		}
		if got, _ := f.stat(t, "f"); got.Flags != c.want|vfs.FlagHidden {
			t.Errorf("%s: the file's flags are %#x, want %#x", c.name, got.Flags, c.want|vfs.FlagHidden)
		}
		f.asksRanges(t, c.name, id, extent{0, 3 * block}, 32, 0, extent{0, block}, extent{2 * block, block})
	}
	f.make(t, "dir", vfs.CreateArgs{Kind: vfs.CreateDir})
	for _, input := range [][]byte{nil, {0}} {
		if status, _ := f.control(t, setSparse, f.open(t, "dir", readData|writeAttributes, directoryFile), input, 0, true); status != statusInvalidParameter {
			t.Errorf("a directory, input % x: answered %#x, want %#x", input, uint32(status), uint32(statusInvalidParameter))
		}
	}
}

// An open that may write data and not attributes sets the marker of its caller's
// own file, and of no other; one that may do neither sets none.
func TestWhoSetsSparse(t *testing.T) {
	f := newOpened(t, 0)
	f.make(t, "f", vfs.CreateArgs{Kind: vfs.CreateRegular})
	mine := f.make(t, "mine", vfs.CreateArgs{Kind: vfs.CreateRegular})
	f.call.Identity.Evidence.Principal = adaptertest.OtherUser(t, f.Mem).Identity.Evidence.Principal
	if _, err := f.Mem.SetAttr(t.Context(), f.Mem.Admin(), vfs.Target{H: mine}, vfs.AttrChange{Attrs: vfs.Attrs{}.WithOwner(f.call.Identity.Evidence.Principal)}); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name, file string
		access     uint32
		want       core.Status
	}{
		{"an open that may not write", "f", readData, statusAccessDenied},
		{"an open of the caller's own file that may not write", "mine", readData, statusAccessDenied},
		{"an open that writes data alone", "f", writeData, statusAccessDenied},
		{"an open of the caller's own file that writes data alone", "mine", writeData, 0},
		{"an open of the caller's own file that appends alone", "mine", appendData, 0},
	} {
		if status, _ := f.control(t, setSparse, f.open(t, c.file, c.access, 0), nil, 0, true); status != c.want {
			t.Errorf("%s is answered %#x, want %#x", c.name, uint32(status), uint32(c.want))
		}
	}
}

// Either code of an object ID answers the ID FileIdInformation does, of a file
// and of a directory, on the volume of the share, and nothing of the store's own.
func TestAnObjectID(t *testing.T) {
	f := newOpened(t, 0)
	f.make(t, "f", vfs.CreateArgs{Kind: vfs.CreateRegular})
	f.make(t, "dir", vfs.CreateArgs{Kind: vfs.CreateDir})
	for name, options := range map[string]uint32{"f": 0, "dir": directoryFile} {
		id := f.open(t, name, readAttributes, options)
		file, _ := f.stat(t, name)
		rep := smbharness.Row(t, f.Runner, f.table, smbharness.Request{Msg: ask{kind: ofFile, class: 59, room: 24}.of(id), Version: 0x0311, Call: f.call, State: f.state})
		info := rep.Msg[len(rep.Msg)-16:]
		want := slices.Concat(info, f.state.Tree.Share[:], info, make([]byte, 16))
		for _, code := range []uint32{getObjectID, createOrGetObjectID} {
			for _, room := range []uint32{0, 63} {
				if status, out := f.control(t, code, id, nil, room, false); status != statusInvalidParameter || out != nil {
					t.Errorf("%s, %#x, with room for %d bytes: answered %#x with % x, want %#x alone", name, code, room, uint32(status), out, uint32(statusInvalidParameter))
				}
			}
			status, out := f.control(t, code, id, nil, 64, false)
			if status != 0 || !bytes.Equal(out, want) {
				t.Errorf("%s, %#x: answered %#x with\n% x\nwant success with\n% x", name, code, uint32(status), out, want)
			}
			for i := range len(file.ID) - 7 {
				if bytes.Contains(out, file.ID[i:i+8]) {
					t.Errorf("%s, %#x: tells bytes %d to %d of the FileID: % x", name, code, i, i+8, out)
				}
			}
		}
	}
}

// The snapshot listing is empty, once the service admits its caller, and whole.
func TestTheSnapshotListing(t *testing.T) {
	f := newOpened(t, 0)
	f.make(t, "f", vfs.CreateArgs{Kind: vfs.CreateRegular})
	id := f.open(t, "f", readData, 0)
	for _, room := range []uint32{0, 15} {
		if status, out := f.control(t, enumerateSnapshots, id, nil, room, false); status != statusInvalidParameter || out != nil {
			t.Errorf("with room for %d bytes: answered %#x with % x, want %#x alone", room, uint32(status), out, uint32(statusInvalidParameter))
		}
	}
	want := le(uint32(0), uint32(0), uint32(2), uint32(0))
	if status, out := f.control(t, enumerateSnapshots, id, nil, 16, false); status != 0 || !bytes.Equal(out, want) {
		t.Errorf("answered %#x with % x, want success with % x", uint32(status), out, want)
	}
	f.Faults.Fail(vfs.OpSnapshots, vfs.ErrAccess)
	if status, _ := f.control(t, enumerateSnapshots, id, nil, 16, false); status != statusAccessDenied {
		t.Errorf("a caller the share refuses is answered %#x, want %#x", uint32(status), uint32(statusAccessDenied))
	}
}
