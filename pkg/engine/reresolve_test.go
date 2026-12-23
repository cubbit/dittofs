package engine_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/pkg/engine"
	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/remote/memory"
	"github.com/cubbit/dittofs/pkg/vfs/vfserr"
)

// holdBeforeGet holds the first get of block name inside the fault wrapper,
// before it reaches the store, until release closes; held closes once it is
// held. Whatever the test does to the store meanwhile, the get meets. It ends
// at the test's end too, as its context does.
//
// ponytail: the hold waits inside a rule's When, under the wrapper's lock, so
// every other call through the wrapper waits with it, and the test may make
// none while it holds but a delete, which takes no lock; a Hold effect waits
// only once the store has opened the body, too late to meet a delete. Give
// the wrapper a hold before the store is reached once another test needs it.
func (r *remoteRig) holdBeforeGet(t *testing.T, name entity.BlockName) (held <-chan struct{}, release chan struct{}) {
	h, release := make(chan struct{}), make(chan struct{})
	first := true
	r.w.Inject(memory.Rule{Op: "get", Name: remote.Name(name), When: func(memory.Match) bool {
		if first {
			first = false
			close(h)
			select {
			case <-release:
			case <-t.Context().Done():
			}
		}
		return false
	}}, memory.Fail(errors.New("never fired")))
	return h, release
}

// answer is a read's result.
type answer struct {
	n   int
	err error
}

// readAsync reads dst from off of file f on its own goroutine, and answers
// its result once it returns. The read is cancelled and waited for at the
// test's end, so a read that never returns ends with the test.
func (r *remoteRig) readAsync(t *testing.T, f entity.FileID, off int64, dst []byte) <-chan answer {
	ctx, cancel := context.WithCancel(t.Context())
	out, done := make(chan answer, 1), make(chan struct{})
	go func() {
		defer close(done)
		n, err := r.e.Read(ctx, r.share.ID, f, off, dst)
		out <- answer{n, err}
	}()
	t.Cleanup(func() { cancel(); <-done })
	return out
}

// deleteBlock deletes block name from the store, as GC sweeps an object.
// It never gets, so a get held inside the wrapper does not hold it.
func (r *remoteRig) deleteBlock(t *testing.T, name entity.BlockName) {
	t.Helper()
	if errs := r.w.Delete(t.Context(), []remote.Name{remote.Name(name)}); errors.Join(errs...) != nil {
		t.Fatalf("delete block %v: %v", name, errors.Join(errs...))
	}
}

// A block gone from the store whose chunk record still names it reads lost
// after exactly one re-resolution, whose answer names the location that
// missed: it is not fetched again, and the loss is logged once.
func TestAnAbsentBlockReadsLostAfterOneReresolution(t *testing.T) {
	r := newRemote(t, rigOpts{})
	f, want, block, _ := r.carvedFile(t, "absent", payload(4*kib, 1))
	r.deleteBlock(t, block)

	got := within(t, "the read of an absent block did not return: its re-resolution did not end", r.readAsync(t, f, 0, fill(len(want), 0xFF)))
	if got.n != 0 || !errors.Is(got.err, vfserr.ErrLost) {
		t.Fatalf("Read = %d, %v; want 0 and ErrLost", got.n, got.err)
	}
	if got := r.e.Stats().Reresolves; got != 1 {
		t.Errorf("Reresolves = %d, want 1: the location that missed was looked up again", got)
	}
	if got := r.fetches(); got != 1 {
		t.Errorf("fetches = %d, want 1: the location that missed was fetched again", got)
	}
	if got := r.e.Stats().Reads["lost"]; got != 1 {
		t.Errorf("reads counted lost: %d, want 1", got)
	}
	if got := strings.Count(r.logs.String(), "read failed: content lost"); got != 1 {
		t.Errorf("the loss was logged %d times, want once: %q", got, r.logs.String())
	}
}

// A read after one whose re-resolution found its location missed resolves
// anew: the block back in the store, the same location is fetched and read,
// with no re-resolution, since no read keeps the locations that missed.
func TestAReadAfterAReresolutionResolvesAnew(t *testing.T) {
	r := newRemote(t, rigOpts{})
	f, want, block, _ := r.carvedFile(t, "back", payload(4*kib, 2))
	rc, _, err := r.w.Get(t.Context(), remote.Name(block), remote.Range{})
	if err != nil {
		t.Fatalf("get block %v: %v", block, err)
	}
	body, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil {
		t.Fatalf("read block %v: %v", block, err)
	}
	r.deleteBlock(t, block)
	if _, err := r.e.Read(t.Context(), r.share.ID, f, 0, make([]byte, len(want))); !errors.Is(err, vfserr.ErrLost) {
		t.Fatalf("Read with the block gone = %v, want ErrLost", err)
	}
	if err := r.w.Put(t.Context(), remote.Name(block), bytes.NewReader(body), int64(len(body)), nil); err != nil {
		t.Fatalf("put block %v back: %v", block, err)
	}

	dst := make([]byte, len(want))
	if n, err := r.e.Read(t.Context(), r.share.ID, f, 0, dst); n != len(want) || err != nil || !bytes.Equal(dst, want) {
		t.Fatalf("Read with the block back = %d, %v; want its %d bytes: a location that missed was remembered", n, err, len(want))
	}
	if got := r.e.Stats().Reresolves; got != 1 {
		t.Errorf("Reresolves = %d, want 1, the first read's alone", got)
	}
}

// A truncate between a read's resolution and its get, whose block is then
// gone, reads past the end of file, a short read, not lost: the chunk before
// the truncate is read, and the re-resolution finds the file ending there.
func TestATruncateBetweenResolutionAndGetReadsShort(t *testing.T) {
	r := newRemote(t, rigOpts{})
	f := r.x.Create(t, "truncated")
	c0 := payload(4*kib, 3)
	r.exist(t, r.share.ID, f, 0, 8*kib)
	r.carve(t, r.share.ID, f, [][]byte{c0}, cref{off: 0, n: 4 * kib})
	b1, _ := r.carve(t, r.share.ID, f, [][]byte{payload(4*kib, 4)}, cref{off: 4 * kib, n: 4 * kib})
	held, release := r.holdBeforeGet(t, b1)

	dst := fill(8*kib, 0xFF)
	done := r.readAsync(t, f, 0, dst)
	within(t, "the read's get of the second block was never held", held)
	if err := r.e.Truncate(t.Context(), r.share.ID, f, 4*kib); err != nil {
		t.Fatalf("Truncate between resolution and get: %v", err)
	}
	r.deleteBlock(t, b1)
	close(release)

	got := within(t, "the read did not return once released", done)
	if got.n != 4*kib || got.err != nil || !bytes.Equal(dst[:got.n], c0) {
		t.Fatalf("Read = %d, %v; want the first chunk's 4 KiB and no error, a short read", got.n, got.err)
	}
	if got := r.e.Stats().Reresolves; got != 1 {
		t.Errorf("Reresolves = %d, want 1", got)
	}
	if got := r.fetches(); got != 2 {
		t.Errorf("fetches = %d, want 2, one per block; more means the absent block or the window was asked again", got)
	}
}

// A read whose block is swept after its resolution, its extent rewritten and
// carved into another block meanwhile, is fetched at the new location the
// re-resolution names.
func TestAReresolutionNamingANewLocationIsFetchedThere(t *testing.T) {
	r := newRemote(t, rigOpts{})
	f, want, b0, _ := r.carvedFile(t, "moved", payload(4*kib, 5))
	c1 := payload(4*kib, 6)
	b1, at, size, encs := r.put(t, [][]byte{c1}) // before the hold, which holds every call into the wrapper
	held, release := r.holdBeforeGet(t, b0)

	dst := fill(len(want), 0xFF)
	done := r.readAsync(t, f, 0, dst)
	within(t, "the read's get was never held", held)
	rewrite := entity.VersionOf(2)
	r.existAt(t, r.share.ID, f, 0, 4*kib, rewrite)
	r.commitBlock(t, r.share.ID, f, b1, at, size, encs, func(bc *metadata.BlockCommit) {
		for i := range bc.Files[0].Refs {
			bc.Files[0].Refs[i].Oldest, bc.Files[0].Refs[i].Newest = rewrite, rewrite
		}
	}, cref{n: 4 * kib})
	r.deleteBlock(t, b0)
	close(release)

	got := within(t, "the read did not return once released", done)
	if got.n != len(want) || got.err != nil || !bytes.Equal(dst, c1) {
		t.Fatalf("Read = %d, %v; want block %v's %d bytes", got.n, got.err, b1, len(want))
	}
	if got := r.e.Stats().Reresolves; got != 1 {
		t.Errorf("Reresolves = %d, want 1", got)
	}
	if got := r.fetches(); got != 2 {
		t.Errorf("fetches = %d, want 2, the miss and the new location", got)
	}
	if got := r.e.Stats().Reads["remote"]; got != 1 {
		t.Errorf("reads counted remote: %d, want 1", got)
	}
}

// A read whose block is swept after its resolution, its extent overwritten
// meanwhile and not carved yet, asks the journal again and reads the new bytes.
func TestAReresolutionNamingAnUncarvedRunAsksTheJournalAgain(t *testing.T) {
	r := newRemote(t, rigOpts{})
	f, want, b0, _ := r.carvedFile(t, "overwritten", payload(4*kib, 7))
	held, release := r.holdBeforeGet(t, b0)

	dst := fill(len(want), 0xFF)
	done := r.readAsync(t, f, 0, dst)
	within(t, "the read's get was never held", held)
	c1 := payload(4*kib, 8)
	if _, err := r.e.Write(t.Context(), r.share.ID, f, 0, c1, engine.WriteOpts{Done: func() {}}); err != nil {
		t.Fatalf("overwrite between resolution and get: %v", err)
	}
	if err := r.e.CommitExistence(t.Context(), r.share.ID, f); err != nil {
		t.Fatalf("CommitExistence: %v", err)
	}
	r.deleteBlock(t, b0)
	close(release)

	got := within(t, "the read did not return once released", done)
	if got.n != len(want) || got.err != nil || !bytes.Equal(dst, c1) {
		t.Fatalf("Read = %d, %v; want the overwrite's %d bytes", got.n, got.err, len(want))
	}
}
