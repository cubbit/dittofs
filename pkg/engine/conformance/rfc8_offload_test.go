//go:build engine_offload

package conformance

import (
	"bytes"
	"encoding/hex"
	"errors"
	"math/rand/v2"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/engine"
	"github.com/cubbit/dittofs/pkg/engine/enginetest"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/sim"
	"github.com/cubbit/dittofs/pkg/vfs/vfserr"
)

// The offload path's rows, RFC 8 §15.1. Each composes the carver, the chain
// and the syncer, whose remote store is the in-memory one under its fault
// wrapper, never a sink that stores every put.

const (
	mebi = 1 << 20
	// blockTarget is the bytes the syncer option packs into one block.
	blockTarget = 4 * mebi
)

// Of three block commits of one pass, the second fails: the journal marks
// exactly the extents of the first and third blocks, never the second's.
func TestRFC8A_PerBlockReporting(t *testing.T) {
	f, _ := offloadFixture(t)
	_, id := f.File("a")
	n := int64(3 * blockTarget)
	offWrite(t, f, id, 0, pattern(n, 1))

	f.FaultStore(schedule(t, nil, sim.Rule{
		Op: "set", Key: "B *", From: 2, Count: 1,
		Action: sim.FaultAction{Err: errors.New("the second block's commit fails")},
	}))
	_ = f.RunPass(t.Context(), f.Share.ID) // its second block fails; the other two report

	carved := carvedOf(t, f, id, 0, n)
	if len(carved) != 2 || carved[0].Offset != 0 || carved[1].End() != n {
		t.Fatalf("committed refs cover %v, want two runs: the first block's from 0 and the third's to %d", carved, n)
	}
	if got := f.Offloaded(id); !slices.Equal(got, carved) {
		t.Errorf("the journal marks %v, want exactly the first and third blocks' extents %v", got, carved)
	}
}

// An offer waits for a truncate stalled between its journal step and its
// transaction, and once both finish no ref lies past the file's size.
func TestRFC8A_GuardAcrossARemoval(t *testing.T) {
	f, r := offloadFixture(t)
	_, id := f.File("a")
	const size, cut = 4 * mebi, 4096
	offWrite(t, f, id, 0, pattern(size, 2))

	stall := &hold{op: "set", key: "F * rm *", entered: make(chan string, 1), release: make(chan struct{})}
	f.FaultStore(stall)
	truncated := make(chan error, 1)
	go func() { truncated <- f.E.Truncate(t.Context(), f.Share.ID, id, cut) }()
	<-stall.entered

	passed := make(chan error, 1)
	go func() { passed <- f.RunPass(t.Context(), f.Share.ID) }()
	// No clock reaches the guard's wait, so a bounded wait is the assertion.
	select {
	case err := <-passed:
		t.Fatalf("the pass returned %v while the truncate was between its journal step and its transaction; want the offer to wait", err)
	case <-time.After(time.Second):
	}
	if puts := r.Puts(); len(puts) != 0 {
		t.Fatalf("the pass put %v while the truncate was stalled; want the offer to wait", puts)
	}

	f.Heal()
	close(stall.release)
	if err := <-truncated; err != nil {
		t.Fatalf("Truncate: %v", err)
	}
	if err := <-passed; err != nil {
		t.Fatalf("the pass after the truncate: %v", err)
	}
	if err := f.E.Truncate(t.Context(), f.Share.ID, id, size); err != nil {
		t.Fatalf("Truncate up: %v", err)
	}
	if got := carvedOf(t, f, id, cut, size-cut); len(got) != 0 {
		t.Errorf("refs %v lie past the truncated size %d", got, cut)
	}
	if got := offRead(t, f, id, cut, size-cut); !bytes.Equal(got, make([]byte, size-cut)) {
		t.Error("the extent past the truncated size reads other than zeros after a truncate up")
	}
}

// Two engines each believe they are primary for one file, each with its own
// guard: the store refuses the stale primary's offload commit and its
// existence commit, and the file reads what the current primary wrote.
func TestRFC8A_GuardIsNotAFence(t *testing.T) {
	f, _ := offloadFixture(t)
	_, id := f.File("a")
	offWrite(t, f, id, 0, pattern(mebi, 3))

	g := f.PrimaryPair()
	current := pattern(mebi, 4)
	offWrite(t, g, id, 0, current)
	if err := g.RunPass(t.Context(), g.Share.ID); err != nil {
		t.Fatalf("the current primary's pass: %v", err)
	}

	offWrite(t, f, id, 0, pattern(mebi, 5))
	if err := f.RunPass(t.Context(), f.Share.ID); err == nil {
		t.Error("the stale primary's offload commit was accepted; want the store to refuse it")
	}
	if err := f.E.CommitExistence(t.Context(), f.Share.ID, id); err == nil {
		t.Error("the stale primary's existence commit was accepted; want the store to refuse it")
	}
	if got := offRead(t, g, id, 0, len(current)); !bytes.Equal(got, current) {
		t.Error("the file reads other than what the current primary wrote")
	}
}

// A put retried after an unknown outcome keeps its name and bytes; the same
// content offered by a new pass gets a new name; a commit whose intent was
// removed fails and its content is offered again; and a delete landing late,
// after the object's record and intent are gone, touches no committed block.
func TestRFC8A_MintedNamesAndIntents(t *testing.T) {
	f, r := offloadFixture(t)
	p := pattern(mebi, 6)

	_, a := f.File("a")
	offWrite(t, f, a, 0, p)
	r.FailPuts(1)
	offPass(t, f)
	puts := r.Puts()
	if len(puts) != 2 || puts[0] != puts[1] {
		t.Fatalf("puts %v, want one name put twice: a retried put keeps its name", puts)
	}
	if err := f.Evict(a); err != nil {
		t.Fatalf("Evict a: %v", err)
	}
	if got := offRead(t, f, a, 0, len(p)); !bytes.Equal(got, p) {
		t.Error("the retried put's object reads other than the bytes offered")
	}

	_, b := f.File("b")
	offWrite(t, f, b, 0, p)
	offPass(t, f)
	if puts := r.Puts(); len(puts) != 3 || puts[2] == puts[0] {
		t.Errorf("puts %v, want the same content in a new pass under a new name", puts)
	}

	_, c := f.File("c")
	q := pattern(mebi, 7)
	offWrite(t, f, c, 0, q)
	release := r.HoldPuts()
	passed := make(chan error, 1)
	go func() { passed <- f.RunPass(t.Context(), f.Share.ID) }()
	abandoned := <-r.Entered()
	if err := f.FS.Store.Blocks(f.Share.Namespace).Abandon(t.Context(), []entity.BlockName{blockName(t, abandoned)}); err != nil {
		t.Fatalf("remove the intent of %s: %v", abandoned, err)
	}
	release()
	if err := <-passed; err == nil {
		t.Error("the commit of a block whose intent was removed succeeded; want it to fail")
	}
	offPass(t, f)
	if puts := r.Puts(); puts[len(puts)-1] == abandoned {
		t.Errorf("the content re-offered was put as %s again; want a new name", abandoned)
	}
	if got, want := f.Offloaded(c), []entity.Extent{{Length: int64(len(q))}}; !slices.Equal(got, want) {
		t.Errorf("after the re-offer the journal marks %v, want %v", got, want)
	}

	// The object goes once record and intent are gone, and a delayed delete
	// of the same name lands after it.
	for range 2 {
		if err := f.DeleteRemote(abandoned); err != nil {
			t.Fatalf("delete %s: %v", abandoned, err)
		}
	}
	for _, x := range []struct {
		id entity.FileID
		p  []byte
	}{{a, p}, {b, p}, {c, q}} {
		if err := f.Evict(x.id); err != nil {
			t.Fatalf("Evict: %v", err)
		}
		if got := offRead(t, f, x.id, 0, len(x.p)); !bytes.Equal(got, x.p) {
			t.Error("a committed block reads other than its bytes after the delayed delete landed")
		}
	}
}

// A run widened over an offloaded neighbour freezes it: the neighbour's
// release waits for the pass, and the re-tiled refs read correctly.
func TestRFC8A_Widening(t *testing.T) {
	f, r := offloadFixture(t)
	_, id := f.File("a")
	const n = 4 * mebi
	want := pattern(n, 8)
	offWrite(t, f, id, 0, want)
	offPass(t, f)

	// An overwrite inside one ref, so the next run re-tiles it, widened over
	// its offloaded neighbours.
	over := pattern(64<<10, 9)
	offWrite(t, f, id, n/2, over)
	copy(want[n/2:], over)

	release := r.HoldPuts()
	passed := make(chan error, 1)
	go func() { passed <- f.RunPass(t.Context(), f.Share.ID) }()
	<-r.Entered()
	evicted := make(chan error, 1)
	go func() { evicted <- f.Evict(id) }()
	// No clock reaches the journal's wait, so a bounded wait is the assertion.
	select {
	case err := <-evicted:
		t.Fatalf("the release of the offloaded neighbours returned %v while the pass widened over them uploaded; want it to wait", err)
	case <-time.After(time.Second):
	}

	release()
	if err := <-passed; err != nil {
		t.Fatalf("the widened pass: %v", err)
	}
	if err := <-evicted; err != nil {
		t.Fatalf("the release after the pass: %v", err)
	}
	if got := offRead(t, f, id, 0, n); !bytes.Equal(got, want) {
		t.Error("the re-tiled refs read other than the file's bytes")
	}
}

// A file streamed across passes: no pass reports a byte past what it
// consumed, each next pass starts at a content boundary, so the chunking is
// that of one pass over the whole file, and once writing stops the tail is
// cut and offloaded within the age ceiling.
func TestRFC8A_StretchEnds(t *testing.T) {
	const n, step = 8 * mebi, mebi
	want := pattern(n, 10)

	f, _ := offloadFixture(t)
	_, id := f.File("a")
	for off := int64(0); off < n; off += step {
		offWrite(t, f, id, off, want[off:off+step])
		offPass(t, f)
		carved := carvedOf(t, f, id, 0, n)
		for _, x := range f.Offloaded(id) {
			if !covered(carved, x) {
				t.Fatalf("after the pass over [0, %d) the journal marks %v, which no committed ref covers: a pass reported bytes past what it consumed", off+step, x)
			}
		}
	}
	f.Clock.Advance(enginetest.ShareSettings.MaxAge)
	offSoon(t, "the tail is cut and offloaded within the age ceiling", func() bool {
		return slices.Equal(f.Offloaded(id), []entity.Extent{{Length: n}})
	})

	one, _ := offloadFixture(t)
	_, whole := one.File("a")
	offWrite(t, one, whole, 0, want)
	one.Clock.Advance(enginetest.ShareSettings.MaxAge)
	offPass(t, one)
	if got, w := chunksOf(t, f, id, n), chunksOf(t, one, whole, n); !slices.Equal(got, w) {
		t.Errorf("the chunking across passes is %v, want one pass's over the whole file %v", got, w)
	}
}

// A pass's upload survives a removal under it, in both commit orders, with
// two passes in flight at once: the upload completes, the commit drops the
// refs inside the removal, drops a straddler whole and offers its outside
// part again, and applies the rest. For a truncate, a deallocate, a release
// and a clone onto the file.
func TestRFC8A_TransferSurvivesARemoval(t *testing.T) {
	f, r := offloadFixture(t)
	const n = 4 * mebi
	const cut = n/2 + 4096 // inside a chunk, so a ref straddles it

	_, from := f.File("source")
	src := pattern(n, 11)
	offWrite(t, f, from, 0, src)
	offPass(t, f)

	removals := []struct {
		name   string
		remove func(id entity.FileID) error
		// past checks what the removed extent [cut, n) reads; nil for a
		// release, which leaves the file nothing.
		past func(t *testing.T, id entity.FileID)
	}{
		{"truncate", func(id entity.FileID) error { return f.E.Truncate(t.Context(), f.Share.ID, id, cut) }, func(t *testing.T, id entity.FileID) {
			if got, err := f.E.Read(t.Context(), f.Share.ID, id, cut, make([]byte, n-cut)); got != 0 || err != nil {
				t.Errorf("a read of the truncated extent = %d, %v; want 0 bytes, past end of file", got, err)
			}
			if err := f.E.Truncate(t.Context(), f.Share.ID, id, n); err != nil {
				t.Fatalf("Truncate up: %v", err)
			}
			if got := carvedOf(t, f, id, cut, n-cut); len(got) != 0 {
				t.Errorf("refs %v lie inside the truncated extent", got)
			}
		}},
		{"deallocate", func(id entity.FileID) error { return f.E.Deallocate(t.Context(), f.Share.ID, id, cut, n-cut) }, func(t *testing.T, id entity.FileID) {
			if got := carvedOf(t, f, id, cut, n-cut); len(got) != 0 {
				t.Errorf("refs %v lie inside the deallocated extent", got)
			}
			if got := offRead(t, f, id, cut, n-cut); !bytes.Equal(got, make([]byte, n-cut)) {
				t.Error("the deallocated extent reads other than zeros")
			}
		}},
		{"release", func(id entity.FileID) error { _, err := f.E.Delete(t.Context(), f.Share.ID, id); return err }, nil},
		{"clone", func(id entity.FileID) error {
			return f.E.Clone(t.Context(), f.Share.ID, from, f.Share.ID, id, vfserr.Extent{SrcOff: cut, DstOff: cut, Len: n - cut})
		}, func(t *testing.T, id entity.FileID) {
			if got := offRead(t, f, id, cut, n-cut); !bytes.Equal(got, src[cut:]) {
				t.Error("the cloned extent reads other than the source's bytes")
			}
		}},
	}

	for i, rm := range removals {
		t.Run(rm.name, func(t *testing.T) {
			// a's removal runs its phase 1 before its commit, b's commit runs
			// before its removal's phase 1.
			_, a := f.File(rm.name + "-a")
			_, b := f.File(rm.name + "-b")
			pa, pb := pattern(n, uint64(20+2*i)), pattern(n, uint64(21+2*i))
			offWrite(t, f, a, 0, pa)
			offWrite(t, f, b, 0, pb)

			releasePuts := r.HoldPuts()
			passed := make(chan error, 1)
			go func() { passed <- f.RunPass(t.Context(), f.Share.ID) }()
			<-r.Entered()
			<-r.Entered() // two passes in flight, each stalled at its upload

			if err := rm.remove(a); err != nil {
				t.Fatalf("%s a under its pass: %v", rm.name, err)
			}

			commits := &hold{op: "set", key: "B *", entered: make(chan string, 2), release: make(chan struct{})}
			f.FaultStore(commits)
			releasePuts()
			<-commits.entered
			<-commits.entered // both commits inside the store, each holding its file's guard
			removed := make(chan error, 1)
			go func() { removed <- rm.remove(b) }()
			f.Heal()
			close(commits.release)

			if err := <-passed; err != nil {
				t.Fatalf("the passes under the removals: %v, want both uploads to complete", err)
			}
			if err := <-removed; err != nil {
				t.Fatalf("%s b after its commit: %v", rm.name, err)
			}

			for _, x := range []struct {
				id entity.FileID
				p  []byte
			}{{a, pa}, {b, pb}} {
				if rm.past == nil {
					if got := carvedOf(t, f, x.id, 0, n); len(got) != 0 {
						t.Errorf("refs %v survive the release", got)
					}
					if got := f.Offloaded(x.id); len(got) != 0 {
						t.Errorf("the journal marks %v of a released file", got)
					}
					continue
				}
				below := carvedOf(t, f, x.id, 0, cut)
				if len(below) == 0 || below[0].Offset != 0 {
					t.Errorf("committed refs below the removal %v, want the pass's refs from 0 applied", below)
				} else if end := below[len(below)-1].End(); end >= cut {
					t.Errorf("committed refs reach %d, at or past the removal at %d: want the straddling ref dropped whole", end, cut)
				}
				rm.past(t, x.id)
				offPass(t, f)
				if got, want := carvedOf(t, f, x.id, 0, cut), []entity.Extent{{Length: cut}}; !slices.Equal(got, want) {
					t.Errorf("after the re-offer refs cover %v below the removal, want %v: the straddler's outside part offered again", got, want)
				}
				if got := offRead(t, f, x.id, 0, cut); !bytes.Equal(got, x.p[:cut]) {
					t.Error("the extent below the removal reads other than its bytes")
				}
			}
		})
	}
}

// An overwrite inside an offloaded extent answers Commit only once an
// existence commit wrote its overwrite record; with the journal's record of
// it then dropped as corrupt, the range reads Lost, never the offloaded bytes.
func TestRFC8A_OverwriteOfAnOffloadedExtentWaitsForExistence(t *testing.T) {
	f, _ := offloadFixture(t)
	h, id := f.File("a")
	const n, at = 4 * mebi, mebi
	offWrite(t, f, id, 0, pattern(n, 30))
	offPass(t, f)
	if got, want := f.Offloaded(id), []entity.Extent{{Length: n}}; !slices.Equal(got, want) {
		t.Fatalf("the journal marks %v, want %v offloaded", got, want)
	}

	applied := f.Committed(h).Applied
	over := pattern(64<<10, 31)
	offWrite(t, f, id, at, over)
	if _, _, err := f.E.Commit(t.Context(), f.Share.ID, id, at, int64(len(over))); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	if got := f.Committed(h).Applied; got.Compare(applied) <= 0 {
		t.Errorf("Commit answered with applied still %v: the overwrite's existence had not committed", got)
	}
	for s, err := range f.FS.Store.Content().Covering(t.Context(), f.Share.ID, id, at, int64(len(over))) {
		if err != nil {
			t.Fatalf("covering lookup: %v", err)
		}
		if s.Class != entity.Uncarved || s.Overwrite == (entity.JournalVersion{}) {
			t.Errorf("the overwritten span %+v is %v with no overwrite record; want the existence commit to record the overwrite", s.Extent, s.Class)
		}
	}

	dropAsCorrupt(t, f, over)
	f.Crash()
	if _, err := f.E.Read(t.Context(), f.Share.ID, id, at, make([]byte, len(over))); !errors.Is(err, vfserr.ErrLost) {
		t.Errorf("a read of the overwrite whose record was dropped = %v, want ErrLost, never the offloaded bytes", err)
	}
}

// A crash of the metadata store's host right after an offload commit was
// reported and marked: after the restart, every extent the journal marks is
// covered by a committed ref.
func TestRFC8A_DurableCommits(t *testing.T) {
	f, _ := offloadFixture(t)
	_, id := f.File("a")
	const n = 4 * mebi
	offWrite(t, f, id, 0, pattern(n, 40))
	offPass(t, f)
	// The file's next sync makes the report's record durable.
	if _, _, err := f.E.Commit(t.Context(), f.Share.ID, id, 0, n); err != nil {
		t.Fatalf("Commit: %v", err)
	}

	f.Crash()
	marked := f.Offloaded(id)
	if len(marked) == 0 {
		t.Fatal("the journal marks nothing after the crash, so no mark is checked")
	}
	for _, x := range marked {
		if !covered(carvedOf(t, f, id, x.Offset, x.Length), x) {
			t.Errorf("after the crash the journal marks %v, which no committed ref covers", x)
		}
	}
}

// A crash after a put and before its commit: the restart offers the extents
// again under a new name, leaves the first object to its intent, and reads
// are correct. A crash after a commit and before its report: the re-offer
// carries every chunk, its commit writes no ref, its block is born dead, and
// the extents become evictable.
func TestRFC8A_RestartReoffer(t *testing.T) {
	f, r := offloadFixture(t)
	const n = 4 * mebi

	_, a := f.File("a")
	pa := pattern(n, 50)
	offWrite(t, f, a, 0, pa)
	commit := &hold{op: "set", key: "B *", entered: make(chan string, 1), release: make(chan struct{}), err: errors.New("the process died")}
	f.FaultStore(commit)
	go func() { _ = f.RunPass(t.Context(), f.Share.ID) }() // the dead process's pass
	<-commit.entered
	puts := r.Puts()
	if len(puts) != 1 {
		t.Fatalf("puts before the commit %v, want one", puts)
	}
	f.Crash()
	f.Heal()
	close(commit.release) // the dead process's commit fails: it never lands

	offPass(t, f)
	if puts := r.Puts(); len(puts) != 2 || puts[1] == puts[0] {
		t.Errorf("puts %v, want the restart's re-offer under a new name", puts)
	}
	if slices.Contains(r.Deletes(), puts[0]) {
		t.Errorf("the first object %s was deleted; want it left unrecorded with its intent", puts[0])
	}
	if got := offRead(t, f, a, 0, n); !bytes.Equal(got, pa) {
		t.Error("the file reads other than its bytes after the re-offer")
	}

	_, b := f.File("b")
	pb := pattern(n, 51)
	offWrite(t, f, b, 0, pb)
	offPass(t, f)
	before := chunksOf(t, f, b, n)
	f.Crash() // the report's record was never synced, so the crash loses it
	if got := f.Offloaded(b); len(got) != 0 {
		t.Fatalf("the journal marks %v after the crash; the leg needs the report lost", got)
	}

	put := len(r.Puts())
	offPass(t, f)
	if got := len(r.Puts()); got == put {
		t.Error("the re-offer put nothing; want it to carry every chunk")
	}
	if got := chunksOf(t, f, b, n); !slices.Equal(got, before) {
		t.Errorf("refs after the re-offer %v, want %v: its commit finds every ref committed and writes none", got, before)
	}
	reoffered := blockName(t, r.Puts()[len(r.Puts())-1])
	var dead bool
	for name, err := range f.FS.Store.Blocks(f.Share.Namespace).Due(t.Context(), f.Clock.Now().Add(365*24*time.Hour)) {
		if err != nil {
			t.Fatalf("read the blocks due: %v", err)
		}
		dead = dead || name == reoffered
	}
	if !dead {
		t.Errorf("the re-offer's block %v is not a sweep candidate; want it born dead", reoffered)
	}
	if got, want := f.Offloaded(b), []entity.Extent{{Length: n}}; !slices.Equal(got, want) {
		t.Errorf("after the re-offer the journal marks %v, want %v evictable", got, want)
	}
	if got := offRead(t, f, b, 0, n); !bytes.Equal(got, pb) {
		t.Error("the file reads other than its bytes after the re-offer")
	}
}

// offloadFixture is a fixture composing the carver, the chain and the syncer,
// with the remote store's calls recorded.
func offloadFixture(t *testing.T, opts ...enginetest.Option) (*enginetest.Fixture, *remoteLog) {
	t.Helper()
	f := enginetest.New(t, append([]enginetest.Option{enginetest.WithCarver(), enginetest.WithChain(), enginetest.WithSyncer()}, opts...)...)
	r := &remoteLog{entered: make(chan string, 64)}
	f.FaultRemote(r)
	return f, r
}

// remoteLog is a fault for the remote store that only records each object
// put and deleted, fails the next puts FailPuts names, and holds every put
// while HoldPuts' release is uncalled.
type remoteLog struct {
	mu       sync.Mutex
	puts     []string
	deletes  []string
	failPuts int
	held     chan struct{}
	entered  chan string
}

var errUnknownOutcome = errors.New("the put's reply was lost")

func (r *remoteLog) At(op string, key []byte) (time.Duration, int, error) {
	name := string(key)
	r.mu.Lock()
	switch op {
	case "put":
		r.puts = append(r.puts, name)
	case "delete":
		r.deletes = append(r.deletes, name)
	}
	fail := op == "put" && r.failPuts > 0
	if fail {
		r.failPuts--
	}
	held := r.held
	r.mu.Unlock()

	if fail {
		return 0, 0, errUnknownOutcome
	}
	if op == "put" && held != nil {
		r.entered <- name
		<-held
	}
	return 0, 0, nil
}

func (r *remoteLog) FailPuts(n int) { r.mu.Lock(); r.failPuts = n; r.mu.Unlock() }

// HoldPuts holds every put from now on, each announced on Entered, until
// release is called.
func (r *remoteLog) HoldPuts() (release func()) {
	ch := make(chan struct{})
	r.mu.Lock()
	r.held = ch
	r.mu.Unlock()
	return sync.OnceFunc(func() {
		r.mu.Lock()
		r.held = nil
		r.mu.Unlock()
		close(ch)
	})
}

func (r *remoteLog) Entered() <-chan string { return r.entered }

func (r *remoteLog) Puts() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.puts)
}

func (r *remoteLog) Deletes() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.deletes)
}

// hold is a fault that holds every call of op on a key matching key until
// release closes, announcing each on entered, then fails it with err; every
// other call passes.
type hold struct {
	op, key string
	entered chan string
	release chan struct{}
	err     error
}

func (h *hold) At(op string, key []byte) (time.Duration, int, error) {
	if op != h.op || !sim.Match(h.key, string(key)) {
		return 0, 0, nil
	}
	h.entered <- string(key)
	<-h.release
	return 0, 0, h.err
}

// schedule is the seeded schedule of rules, its delays on clock.
func schedule(t *testing.T, clock sim.Waiter, rules ...sim.Rule) *sim.Schedule {
	t.Helper()
	s, err := sim.NewSchedule(1, clock, rules...)
	if err != nil {
		t.Fatalf("fault schedule: %v", err)
	}
	return s
}

// pattern is n bytes drawn from seed, so no two runs chunk alike by accident.
func pattern(n int64, seed uint64) []byte {
	p := make([]byte, n)
	rng := rand.New(rand.NewPCG(seed, seed))
	for i := range p {
		p[i] = byte(rng.Uint32())
	}
	return p
}

func offWrite(t *testing.T, f *enginetest.Fixture, id entity.FileID, off int64, p []byte) {
	t.Helper()
	if _, err := f.E.Write(t.Context(), f.Share.ID, id, off, p, engine.WriteOpts{Done: func() {}}); err != nil {
		t.Fatalf("write %d bytes at %d: %v", len(p), off, err)
	}
}

func offRead[N int | int64](t *testing.T, f *enginetest.Fixture, id entity.FileID, off int64, n N) []byte {
	t.Helper()
	p := make([]byte, n)
	if got, err := f.E.Read(t.Context(), f.Share.ID, id, off, p); err != nil || got != len(p) {
		t.Fatalf("read %d bytes at %d: %d, %v", n, off, got, err)
	}
	return p
}

// offPass runs one pass over the fixture's share, failing the row on its error.
func offPass(t *testing.T, f *enginetest.Fixture) {
	t.Helper()
	if err := f.RunPass(t.Context(), f.Share.ID); err != nil {
		t.Fatalf("offload pass: %v", err)
	}
}

// offSoon waits, in real time, for cond: the engine's own goroutines act in
// real time after the test clock moves.
func offSoon(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !cond(); {
		if time.Now().After(deadline) {
			t.Fatalf("%s: not within 10s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// spansOf is the store's covering lookup of [off, off+n) of file id.
func spansOf(t *testing.T, f *enginetest.Fixture, id entity.FileID, off, n int64) []entity.Span {
	t.Helper()
	var out []entity.Span
	for s, err := range f.FS.Store.Content().Covering(t.Context(), f.Share.ID, id, off, n) {
		if err != nil {
			t.Fatalf("covering lookup of [%d, %d): %v", off, off+n, err)
		}
		out = append(out, s)
	}
	return out
}

// carvedOf is the extents of [off, off+n) a committed ref covers, adjacent
// ones joined.
func carvedOf(t *testing.T, f *enginetest.Fixture, id entity.FileID, off, n int64) []entity.Extent {
	t.Helper()
	var out []entity.Extent
	for _, s := range spansOf(t, f, id, off, n) {
		if s.Class != entity.Carved {
			continue
		}
		if k := len(out) - 1; k >= 0 && out[k].End() == s.Offset {
			out[k].Length += s.Length
			continue
		}
		out = append(out, s.Extent)
	}
	return out
}

// chunk is one carved span and the chunk its ref names.
type chunk struct {
	entity.Extent
	Chunk entity.ChunkHash
}

// chunksOf is the chunking of the first n bytes of file id, as its refs record it.
func chunksOf(t *testing.T, f *enginetest.Fixture, id entity.FileID, n int64) []chunk {
	t.Helper()
	var out []chunk
	for _, s := range spansOf(t, f, id, 0, n) {
		if s.Class == entity.Carved {
			out = append(out, chunk{s.Extent, s.Ref.Chunk})
		}
	}
	return out
}

// covered reports whether xs, sorted and joined, cover x whole.
func covered(xs []entity.Extent, x entity.Extent) bool {
	for _, c := range xs {
		if c.Offset <= x.Offset && x.End() <= c.End() {
			return true
		}
	}
	return false
}

// blockName is the block a remote object's name names.
func blockName(t *testing.T, object string) entity.BlockName {
	t.Helper()
	var n entity.BlockName
	b, err := hex.DecodeString(object)
	if err != nil || len(b) != len(n) {
		t.Fatalf("object name %q names no block: %v", object, err)
	}
	copy(n[:], b)
	return n
}

// dropAsCorrupt flips a byte of p in the durable image of the journal file
// holding it, so the next open drops that record as corrupt.
func dropAsCorrupt(t *testing.T, f *enginetest.Fixture, p []byte) {
	t.Helper()
	names, err := f.Seam.List()
	if err != nil {
		t.Fatalf("list the journal's files: %v", err)
	}
	for _, name := range names {
		image, err := f.Seam.Durable(name)
		if err != nil {
			continue
		}
		at := bytes.Index(image, p)
		if at < 0 {
			continue
		}
		file, err := f.Seam.Open(name)
		if err != nil {
			t.Fatalf("open %s: %v", name, err)
		}
		if _, err := file.WriteAt([]byte{^image[at]}, int64(at)); err != nil {
			t.Fatalf("corrupt %s: %v", name, err)
		}
		if err := file.Sync(); err != nil {
			t.Fatalf("sync %s: %v", name, err)
		}
		if err := file.Close(); err != nil {
			t.Fatalf("close %s: %v", name, err)
		}
		return
	}
	t.Fatal("no durable journal file holds the bytes to corrupt")
}
