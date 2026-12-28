package engine_test

import (
	"bytes"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/engine"
	"github.com/cubbit/dittofs/pkg/engine/enginetest"
	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/remote/memory"
	"github.com/cubbit/dittofs/pkg/vfs/vfserr"
)

// The figures of the speculation budget rows.
const (
	specChunk  = 4 * kib // a chunk of the rows' files
	specHeld   = 2       // the chunks a file starts with that the journal holds: reading them opens its window
	specCarved = 2       // the chunks after them, carved, which its one hint reads ahead
	specOther  = 2       // the chunks of the carved block no file names
	specFileN  = (specHeld + specCarved) * specChunk
	// specFiles is §7.4's budget row: files read sequentially at once.
	specFiles = 1000
	// specReaders is how many of those files are read at a time.
	specReaders = 64
)

// specFile is a budget row's file: its bytes, and the block its carved chunks
// are in, with the block's encoded size.
type specFile struct {
	share entity.ShareID
	id    entity.FileID
	want  []byte
	block entity.BlockName
	size  int64
}

// specBytes is n bytes drawn from seed, so no two seeds share a chunk.
func specBytes(n int, seed uint64) []byte {
	p := make([]byte, n)
	rng := rand.New(rand.NewPCG(seed, seed))
	for i := range p {
		p[i] = byte(rng.Uint32())
	}
	return p
}

// specFileIn creates file name under root of share s, its bytes drawn from
// seed: specHeld chunks the journal holds, written through the engine, then
// specCarved chunks carved into one block after which the block carries
// specOther chunks no file names, so a hint of the carved chunks misses half
// the block and asks for it whole.
func (r *remoteRig) specFileIn(t *testing.T, s entity.ShareID, root entity.Handle, name string, seed uint64) specFile {
	t.Helper()
	_, made := r.fs.Create(t, r.fs.Admin, root, name, metadata.Regular(0o644))
	all := specBytes((specHeld+specCarved+specOther)*specChunk, seed)
	var chunks [][]byte
	var refs []cref
	for i := range specCarved + specOther {
		at := (specHeld + i) * specChunk
		chunks = append(chunks, all[at:at+specChunk])
		if i < specCarved {
			refs = append(refs, cref{off: int64(at), n: specChunk, c: i})
		}
	}
	r.exist(t, s, made.ID, 0, specFileN)
	block, at := r.carve(t, s, made.ID, chunks, refs...)
	var size int64
	for _, a := range at {
		size = max(size, a.Position+a.Length)
	}
	held := all[:specHeld*specChunk]
	if _, err := r.e.Write(t.Context(), s, made.ID, 0, held, engine.WriteOpts{Done: func() {}}); err != nil {
		t.Fatal(err)
	}
	return specFile{share: s, id: made.ID, want: all[:specFileN], block: block, size: size}
}

// specFilesIn creates n budget row files in share s, their seeds from seed up.
func (r *remoteRig) specFilesIn(t *testing.T, s entity.ShareID, n int, seed uint64) []specFile {
	t.Helper()
	root := r.rootOf(t, s)
	out := make([]specFile, n)
	for i := range out {
		out[i] = r.specFileIn(t, s, root, fmt.Sprintf("spec%d", i), seed+uint64(i))
	}
	return out
}

// openWindow reads f's held chunks in order, so its second read continues the
// first and its window plans the hint of its carved chunks. The journal
// answers both.
func (r *remoteRig) openWindow(t *testing.T, f specFile) {
	t.Helper()
	for i := range specHeld {
		r.readIn(t, f.share, f.id, int64(i*specChunk), f.want[i*specChunk:(i+1)*specChunk])
	}
}

// rebind binds the rig's share s again with its speculation budget set to
// budget, and its flow f set on it again.
func (r *remoteRig) rebind(t *testing.T, s engine.Share, budget int64, f *recFlow) {
	t.Helper()
	s.Settings.SpeculationBudget = budget
	if err := r.e.Bind(t.Context(), s); err != nil {
		t.Fatal(err)
	}
	r.e.SetFlowForTest(s.ID, f)
}

// requested is the encoded bytes a prefetch asked for: its block's whole
// size, sizes names it, or its chunks' ranges.
func requested(c prefetchCall, sizes map[entity.BlockName]int64) int64 {
	if len(c.want) == 0 {
		return sizes[entity.BlockName(c.name)]
	}
	var n int64
	for _, w := range c.want {
		n += w.Range.Len
	}
	return n
}

// inflight is share s's speculation in-flight gauge and its limit.
func (r *remoteRig) inflight(s entity.ShareID) (int64, int64) {
	sh := r.e.Stats().Shares[s]
	return sh.SpeculationInflightBytes, sh.SpeculationInflightLimit
}

// addShare binds another share on the rig's journal, its flow open, and
// answers it, for a row that rebinds it with its own budget.
func (r *remoteRig) addShare(t *testing.T, name string) (engine.Share, *recFlow) {
	t.Helper()
	return r.addShareOn(t, name, nil)
}

// addShareOn is addShare with the share placed by place before its Bind,
// on a rig of two devices.
func (r *remoteRig) addShareOn(t *testing.T, name string, place func(engine.Share)) (engine.Share, *recFlow) {
	t.Helper()
	s := enginetest.AddShare(t, r.fs.Store, name, 1<<30)
	s.Namespace = r.ns
	if place != nil {
		place(s)
	}
	if err := r.e.Bind(t.Context(), s); err != nil {
		t.Fatal(err)
	}
	return s, r.openFlow(t, s.ID)
}

// drain waits until share s has no hint queued, no consumer running and the
// engine no fill in flight, giving each prefetch f records its own bound, as
// a row of many prefetches takes longer than one bound to drain.
func (r *remoteRig) drain(t *testing.T, s entity.ShareID, f *recFlow) {
	t.Helper()
	seen, deadline := -1, time.Time{}
	for !r.e.SpeculationIdleForTest(s) {
		if n := len(f.prefetched()); n != seen {
			seen, deadline = n, time.Now().Add(bound)
		}
		if time.Now().After(deadline) {
			t.Fatalf("after %v with no new prefetch: share %v's read-ahead or a fill still runs, %d prefetches issued", bound, s, seen)
		}
		time.Sleep(time.Millisecond) // a polling loop's pause: idleness is the condition
	}
}

// §7.4's budget row: 10³ files read sequentially at once, every prefetch
// held at the remote, keep the share's speculative bytes in flight within its
// budget. The budget fits two of their whole-block prefetches, so two are
// issued and the share's other consumers wait for room; the gauge reads the
// bytes the held prefetches asked for, and its limit the budget. Once
// released, every hint is issued in turn, and the speculation bytes are the
// bytes the prefetches carried.
func TestSpeculationStaysWithinTheShareBudget(t *testing.T) {
	const fit = 2 // the whole-block prefetches the budget fits
	r := newRemote(t, rigOpts{fills: true, heapSlack: heapCopies * specFiles * (specHeld + specCarved + specOther) * specChunk})
	files := r.specFilesIn(t, r.share.ID, specFiles, 1)
	sizes := map[entity.BlockName]int64{}
	for _, f := range files {
		sizes[f.block] = f.size
	}
	budget := fit*files[0].size + files[0].size/2
	r.rebind(t, r.share, budget, r.flow)
	release := make(chan struct{})
	r.w.Inject(memory.Rule{Op: "get"}, memory.Hold(0, release))
	var once sync.Once
	t.Cleanup(func() { once.Do(func() { close(release) }) })

	var wg sync.WaitGroup
	errs := make(chan error, specFiles)
	work := make(chan specFile)
	for range specReaders {
		wg.Go(func() {
			for f := range work {
				for i := range specHeld {
					dst := make([]byte, specChunk)
					if n, err := r.e.Read(t.Context(), f.share, f.id, int64(i*specChunk), dst); err != nil || n != specChunk || !bytes.Equal(dst, f.want[i*specChunk:(i+1)*specChunk]) {
						errs <- fmt.Errorf("read of %v [%d, %d) = %d, %v", f.id, i*specChunk, (i+1)*specChunk, n, err)
					}
				}
			}
		})
	}
	for _, f := range files {
		work <- f
	}
	close(work)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}

	eventually(t, "the share's consumers never all held a prefetch or waited for room", func() bool {
		return len(r.flow.prefetched())+r.e.SpeculationWaitingForTest(r.share.ID) == engine.HintConsumers
	})
	var held int64
	pre := r.flow.prefetched()
	for _, c := range pre {
		held += requested(c, sizes)
	}
	if len(pre) != fit || held > budget {
		t.Errorf("%d prefetches held asking %d bytes under a budget of %d, want %d within it", len(pre), held, budget, fit)
	}
	if got, limit := r.inflight(r.share.ID); got != held || limit != budget {
		t.Errorf("speculation in flight %d, limit %d; want the held prefetches' %d bytes, the budget %d", got, limit, held, budget)
	}

	once.Do(func() { close(release) })
	r.drain(t, r.share.ID, r.flow)
	var carried int64
	pre = r.flow.prefetched()
	for _, c := range pre {
		carried += requested(c, sizes)
	}
	if len(pre) != specFiles {
		t.Errorf("%d prefetches once released, want one per file, %d", len(pre), specFiles)
	}
	if got := r.e.Stats().SpeculationBytes; got != carried {
		t.Errorf("engine_speculation_bytes_total = %d, want the %d bytes the prefetches carried", got, carried)
	}
	if got, _ := r.inflight(r.share.ID); got != 0 {
		t.Errorf("speculation in flight %d once every prefetch ended, want 0", got)
	}
}

// A whole block larger than the budget is asked for as its chunks, which do
// fit, and they fill; a hint whose chunks do not fit the budget either is
// dropped, and the demand reads fetch its bytes.
func TestAWholeBlockLargerThanTheBudgetIsAskedAsChunks(t *testing.T) {
	t.Run("chunks fit", func(t *testing.T) {
		r := newRemote(t, rigOpts{fills: true})
		f := r.specFilesIn(t, r.share.ID, 1, 1)[0]
		r.rebind(t, r.share, f.size*3/4, r.flow) // above the carved chunks', below the block's
		r.openWindow(t, f)
		r.settle(t)
		pre := r.flow.prefetched()
		if len(pre) != 1 || len(pre[0].want) != specCarved {
			t.Fatalf("prefetches %v, want one asking the %d carved chunks", pre, specCarved)
		}
		fetched := r.fetches()
		r.read(t, f.id, specHeld*specChunk, f.want[specHeld*specChunk:])
		if got := r.fetches() - fetched; got != 0 {
			t.Errorf("demand fetches reading the prefetched chunks = %d, want 0: they filled", got)
		}
	})
	t.Run("chunks do not fit", func(t *testing.T) {
		r := newRemote(t, rigOpts{fills: true})
		f := r.specFilesIn(t, r.share.ID, 1, 1)[0]
		r.rebind(t, r.share, specChunk, r.flow) // below the carved chunks' plaintext
		r.openWindow(t, f)
		r.settle(t)
		if w, _ := r.e.ReadWindowForTest(f.id); w == 0 {
			t.Fatal("the window never opened: no hint was planned")
		}
		if pre, n := r.flow.prefetched(), r.e.Stats().SpeculationBytes; len(pre) != 0 || n != 0 {
			t.Errorf("prefetches %v, speculation bytes %d of a hint larger than the budget; want none", pre, n)
		}
		r.read(t, f.id, specHeld*specChunk, f.want[specHeld*specChunk:])
		if got := r.fetches(); got == 0 {
			t.Error("no demand fetch read the dropped hint's bytes, want them fetched")
		}
	})
}

// A hint whose two refs read one chunk is charged the plaintext its fills
// copy, two chunks, not the one chunk it transfers: under a budget between
// the two it is dropped, never issued, and the demand reads fetch its bytes;
// under a budget of its plaintext it is issued.
func TestAHintIsChargedItsPlaintext(t *testing.T) {
	for _, c := range []struct {
		name   string
		budget func(size int64) int64 // given the block's encoded size
		issued int
	}{
		{"budget below the plaintext", func(size int64) int64 { return size + specChunk/2 }, 0},
		{"budget of the plaintext", func(int64) int64 { return specCarved * specChunk }, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRemote(t, rigOpts{fills: true})
			_, made := r.fs.Create(t, r.fs.Admin, r.rootOf(t, r.share.ID), "twice", metadata.Regular(0o644))
			all := specBytes((specHeld+1)*specChunk, 1)
			held, chunk := all[:specHeld*specChunk], all[specHeld*specChunk:]
			first := int64(specHeld * specChunk)
			r.exist(t, r.share.ID, made.ID, 0, specFileN)
			_, at := r.carve(t, r.share.ID, made.ID, [][]byte{chunk}, cref{off: first, n: specChunk}, cref{off: first + specChunk, n: specChunk})
			r.write(t, made.ID, 0, held)
			f := specFile{share: r.share.ID, id: made.ID, want: slices.Concat(held, chunk, chunk)}
			r.rebind(t, r.share, c.budget(at[0].Position+at[0].Length), r.flow)
			r.openWindow(t, f)
			r.settle(t)
			if w, _ := r.e.ReadWindowForTest(f.id); w == 0 {
				t.Fatal("the window never opened: no hint was planned")
			}
			if pre := r.flow.prefetched(); len(pre) != c.issued {
				t.Errorf("prefetches %v, want %d", pre, c.issued)
			}
			r.read(t, f.id, first, f.want[first:])
		})
	}
}

// A prefetch whose stream has ended stays charged while its fills are held,
// and gives its charge back once they return.
func TestAPrefetchIsChargedUntilItsLastFillReturns(t *testing.T) {
	r := newRemote(t, rigOpts{fills: true})
	f := r.specFilesIn(t, r.share.ID, 1, 1)[0]
	arrived, release := r.fillFaults[0].Hold()
	t.Cleanup(release)
	r.openWindow(t, f)
	within(t, "the prefetch's fill never reached the journal's hold", arrived)
	if got, _ := r.inflight(r.share.ID); got != f.size {
		t.Errorf("speculation in flight %d with the prefetch's fill held, want its charge %d", got, f.size)
	}
	release()
	r.settle(t)
	if got, _ := r.inflight(r.share.ID); got != 0 {
		t.Errorf("speculation in flight %d once its fills returned, want 0", got)
	}
	if got, _ := r.fills(); got["done"] != specCarved {
		t.Errorf("fills %v, want the %d carved chunks done", got, specCarved)
	}
}

// A write refused by the spare segments, a limit of the journal's, cancels
// every hint not yet issued of its journal's shares, the share it was
// refused in and another: those queued, and those a consumer holds waiting
// for room in its budget, while the
// prefetches already issued are held at the remote: the waiting consumers
// drop theirs at once. A share on another journal's device keeps its hints.
// Demand reads once it has cancelled them are answered, and once the
// prefetches are released the files whose hints were cancelled are read
// whole, their bytes fetched, and the other device's share issues every one.
func TestACapacityRefusalCancelsQueuedHints(t *testing.T) {
	const (
		fit    = 2 // the whole-block prefetches each share's budget fits
		queued = 2 // the hints each share leaves queued past its consumers
		files  = engine.HintConsumers + queued
		held   = 3 // the shares whose prefetches the remote holds at once
	)
	r := newRemote(t, rigOpts{fills: true, fetchWorkers: held * fit, second: true})
	sb, flowB := r.addShareOn(t, "b", func(s engine.Share) { r.placeOn(t, s, 0) })
	sc, flowC := r.addShareOn(t, "c", func(s engine.Share) { r.placeOn(t, s, 1) }) // the second device's journal
	every := []struct {
		s    engine.Share
		flow *recFlow
	}{{r.share, r.flow}, {sb, flowB}, {sc, flowC}}
	shares := every[:2] // the shares on the refused journal's device
	var all []specFile
	for _, sh := range every {
		all = append(all, r.specFilesIn(t, sh.s.ID, files, uint64(len(all)+1))...)
	}
	for _, sh := range every {
		r.rebind(t, sh.s, fit*all[0].size+all[0].size/2, sh.flow)
	}
	// Files read after the refusal, each once: no read of them plans a hint.
	plain := make([]entity.FileID, engine.HintConsumers)
	plainBytes := specBytes(specChunk, 0)
	for i := range plain {
		plain[i] = r.x.Create(t, fmt.Sprintf("plain%d", i))
		r.write(t, plain[i], 0, plainBytes)
	}
	release := make(chan struct{})
	r.w.Inject(memory.Rule{Op: "get"}, memory.Hold(0, release))
	var once sync.Once
	t.Cleanup(func() { once.Do(func() { close(release) }) })
	for _, f := range all {
		r.openWindow(t, f)
	}
	for _, sh := range every {
		id := sh.s.ID
		eventually(t, fmt.Sprintf("share %v's consumers never all held a prefetch or waited for room", id), func() bool {
			return len(sh.flow.prefetched()) == fit && r.e.SpeculationWaitingForTest(id) == engine.HintConsumers-fit && r.e.QueuedHintsForTest(id) == queued
		})
	}

	if err := r.j.Refuse(enginetest.CallWriteAt, refusalErr(journal.LimitSpare)); err != nil {
		t.Fatal(err)
	}
	if _, err := r.e.Write(t.Context(), r.share.ID, plain[0], specChunk, []byte("w"), engine.WriteOpts{Done: func() {}}); !isDelay(err, vfserr.DelayCapacity) {
		t.Fatalf("the refused write = %v, want ErrDelay(DelayCapacity)", err)
	}
	if err := r.j.Refuse(enginetest.CallWriteAt, nil); err != nil {
		t.Fatal(err)
	}
	reads := make(chan error, len(plain))
	for _, p := range plain {
		go func() {
			dst := make([]byte, specChunk)
			n, err := r.e.Read(t.Context(), r.share.ID, p, 0, dst)
			if err == nil && (n != specChunk || !bytes.Equal(dst, plainBytes)) {
				err = fmt.Errorf("read %d bytes, equal %t", n, bytes.Equal(dst, plainBytes))
			}
			reads <- err
		}()
	}
	for _, sh := range shares {
		if got := r.e.QueuedHintsForTest(sh.s.ID); got != 0 {
			t.Errorf("share %v has %d hints queued after the refusal, want 0", sh.s.ID, got)
		}
		eventually(t, fmt.Sprintf("share %v's consumers waiting for room kept their hints after the refusal", sh.s.ID), func() bool {
			return r.e.SpeculationWaitingForTest(sh.s.ID) == 0
		})
	}
	if got, waiting := r.e.QueuedHintsForTest(sc.ID), r.e.SpeculationWaitingForTest(sc.ID); got != queued || waiting != engine.HintConsumers-fit {
		t.Errorf("share %v on another device has %d hints queued and %d consumers waiting after the refusal, want %d and %d", sc.ID, got, waiting, queued, engine.HintConsumers-fit)
	}
	for range plain {
		if err := within(t, "a demand read after the refusal never answered", reads); err != nil {
			t.Errorf("a demand read after the refusal: %v", err)
		}
	}

	once.Do(func() { close(release) })
	for _, sh := range shares {
		r.drain(t, sh.s.ID, sh.flow)
		if pre := sh.flow.prefetched(); len(pre) != fit {
			t.Errorf("share %v issued %d prefetches, want the %d issued before the refusal alone", sh.s.ID, len(pre), fit)
		}
	}
	r.drain(t, sc.ID, flowC)
	if pre := flowC.prefetched(); len(pre) != files {
		t.Errorf("share %v on another device issued %d prefetches, want one per file, %d", sc.ID, len(pre), files)
	}
	for _, f := range all {
		r.readIn(t, f.share, f.id, specHeld*specChunk, f.want[specHeld*specChunk:])
	}
}

// A prefetch waiting for room takes the budget a Bind sets meanwhile, so
// the share's bytes in flight stay within it: a budget lowered below its
// charge drops it at once, and the demand reads fetch its bytes; a budget
// raised to fit it issues it at once, beside the prefetch the remote holds.
func TestAWaitingPrefetchTakesTheBudgetABindSets(t *testing.T) {
	for _, c := range []struct {
		name    string
		budget  func(size int64) int64 // the new budget, given a block's charge
		issued  int                    // the prefetches made before the held one is released
		waiting string                 // what the waiting consumer failed to do, for the failure message
	}{
		{"lowered", func(size int64) int64 { return size / 2 }, 1, "drop its hint"},
		{"raised", func(size int64) int64 { return 2 * size }, 2, "issue its hint"},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRemote(t, rigOpts{fills: true})
			files := r.specFilesIn(t, r.share.ID, 2, 1)
			size := files[0].size
			r.rebind(t, r.share, size, r.flow) // one prefetch at a time
			release := make(chan struct{})
			r.w.Inject(memory.Rule{Op: "get"}, memory.Hold(0, release))
			var once sync.Once
			t.Cleanup(func() { once.Do(func() { close(release) }) })
			r.openWindow(t, files[0])
			eventually(t, "the first prefetch was never issued", func() bool { return len(r.flow.prefetched()) == 1 })
			r.openWindow(t, files[1])
			eventually(t, "the second hint's consumer never waited for room", func() bool {
				return r.e.SpeculationWaitingForTest(r.share.ID) == 1
			})

			share := r.share
			share.Settings.SpeculationBudget = c.budget(size)
			if err := r.e.Bind(t.Context(), share); err != nil {
				t.Fatal(err)
			}
			eventually(t, "the waiting consumer did not "+c.waiting+" under the new budget", func() bool {
				return r.e.SpeculationWaitingForTest(r.share.ID) == 0 && len(r.flow.prefetched()) == c.issued
			})

			once.Do(func() { close(release) })
			r.drain(t, r.share.ID, r.flow)
			if got := len(r.flow.prefetched()); got != c.issued {
				t.Errorf("%d prefetches once released, want %d", got, c.issued)
			}
			before := r.fetches()
			for _, f := range files {
				r.readIn(t, f.share, f.id, specHeld*specChunk, f.want[specHeld*specChunk:])
			}
			if got, want := r.fetches()-before, int64(len(files)-c.issued); got != want {
				t.Errorf("demand fetches of the carved bytes = %d, want %d: one per file no prefetch filled", got, want)
			}
		})
	}
}

// A journal whose free capacity falls below the low-water mark while a
// hint's chunks arrive takes none of them: each is declined under the
// low_water reason, and the journal holds none of the hinted bytes.
func TestNoSpeculativeFillBelowTheLowWaterMark(t *testing.T) {
	r := newRemote(t, rigOpts{fills: true})
	r.j.SegmentCap(specChunk, 0)
	f := r.specFilesIn(t, r.share.ID, 1, 1)[0]
	held, release := r.holdGet(remote.Name(f.block))
	r.openWindow(t, f)
	within(t, "the prefetch never reached the remote", held)
	r.j.SetMaxBytes(r.j.Stats().UsedBytes) // nothing of the journal is free
	close(release)
	r.settle(t)
	if byResult, declined := r.fills(); byResult["done"]+byResult["refused"] != 0 || declined["low_water"] != specCarved {
		t.Errorf("fills %v, declines %v; want the %d carved chunks declined under low_water and none filled", byResult, declined, specCarved)
	}
	ext, err := r.h.Extents(journal.NewFileID(f.id))
	if err != nil || overlaps(ext, specHeld*specChunk, specFileN) {
		t.Errorf("the journal holds %v, %v of the file; want none of the hinted [%d, %d)", ext, err, specHeld*specChunk, specFileN)
	}
}

// overlaps reports whether any of held touches [lo, hi).
func overlaps(held []journal.Extent, lo, hi int64) bool {
	for _, x := range held {
		if x.Off < hi && x.Off+x.Len > lo {
			return true
		}
	}
	return false
}

// A demand read of a speculatively filled extent counts the bytes it reads of
// it as used, once: reading them again counts nothing more. A read that also
// fetches a part no fill placed counts the filled part alone.
func TestSpeculatedBytesReadLaterCountAsUsed(t *testing.T) {
	first := int64(specHeld * specChunk) // the carved chunks' start, which the hint fills
	t.Run("held", func(t *testing.T) {
		r := newRemote(t, rigOpts{fills: true})
		f := r.specFilesIn(t, r.share.ID, 1, 1)[0]
		r.openWindow(t, f)
		r.settle(t)
		for i, want := range []int64{specChunk, 2 * specChunk, 2 * specChunk} {
			off := first + int64(i%specCarved)*specChunk
			r.read(t, f.id, off, f.want[off:off+specChunk])
			if got := r.e.Stats().SpeculationUsedBytes; got != want {
				t.Errorf("after read %d of [%d, %d): engine_speculation_used_bytes_total = %d, want %d", i, off, off+specChunk, got, want)
			}
		}
		if got := r.fetches(); got != 0 {
			t.Errorf("demand fetches = %d, want 0: every read was the journal's", got)
		}
	})
	t.Run("partly fetched", func(t *testing.T) {
		r := newRemote(t, rigOpts{fills: true})
		f := r.specFilesIn(t, r.share.ID, 1, 1)[0]
		r.fillFaults[0].FailNext(errors.New("an injected fill failure")) // the first carved chunk's fill
		r.openWindow(t, f)
		r.settle(t)
		r.read(t, f.id, first, f.want[first:])
		if got := r.fetches(); got != 1 {
			t.Errorf("demand fetches = %d, want 1: the chunk whose fill failed", got)
		}
		if got := r.e.Stats().SpeculationUsedBytes; got != specChunk {
			t.Errorf("engine_speculation_used_bytes_total = %d, want the filled chunk's %d", got, specChunk)
		}
	})
}

// One share's prefetches held at the remote, as many as it runs consumers,
// leave another share's read-ahead free: its hint is issued, consumed and
// filled, and its bytes are read back from the journal.
func TestOneSharesHeldPrefetchesHoldNotAnothers(t *testing.T) {
	// The syncer's fetch workers serve every flow of its store: one more than
	// share A holds leaves share B's prefetch one.
	r := newRemote(t, rigOpts{fills: true, fetchWorkers: engine.HintConsumers + 1})
	sb, flowB := r.addShare(t, "b")
	b := sb.ID
	held := r.specFilesIn(t, r.share.ID, engine.HintConsumers, 1)
	free := r.specFilesIn(t, b, 1, engine.HintConsumers+1)[0]
	// Each share's budget fits share A's held prefetches exactly, so a budget
	// the shares shared would leave share B's prefetch no room.
	budget := engine.HintConsumers * held[0].size
	r.rebind(t, r.share, budget, r.flow)
	r.rebind(t, sb, budget, flowB)
	names := map[remote.Name]bool{}
	for _, f := range held {
		names[remote.Name(f.block)] = true
	}
	release := make(chan struct{})
	r.w.Inject(memory.Rule{Op: "get", When: func(m memory.Match) bool { return names[m.Name] }}, memory.Hold(0, release))
	var once sync.Once
	t.Cleanup(func() { once.Do(func() { close(release) }) })
	for _, f := range held {
		r.openWindow(t, f)
	}
	eventually(t, "share A's consumers never all held a prefetch", func() bool { return len(r.flow.prefetched()) == engine.HintConsumers })

	r.openWindow(t, free)
	eventually(t, "share B's hint never filled", func() bool { got, _ := r.fills(); return got["done"] == specCarved })
	if pre := flowB.prefetched(); len(pre) != 1 || entity.BlockName(pre[0].name) != free.block {
		t.Errorf("share B's prefetches %v, want its block %v", pre, free.block)
	}
	fetched := r.fetches()
	r.readIn(t, b, free.id, specHeld*specChunk, free.want[specHeld*specChunk:])
	if got := r.fetches() - fetched; got != 0 {
		t.Errorf("demand fetches reading share B's prefetched chunks = %d, want 0: the journal holds them", got)
	}
	if got, _ := r.inflight(r.share.ID); got != budget {
		t.Errorf("share A's speculation in flight %d while its prefetches are held, want its budget %d", got, budget)
	}
	once.Do(func() { close(release) })
	r.settle(t)
}

// A share no flow is open on, as every share of a node without offload,
// reports no speculation in flight and no limit.
func TestAShareWithNoFlowReportsNoSpeculation(t *testing.T) {
	u := newUnit(t)
	if sh := u.e.Stats().Shares[u.share.ID]; sh.SpeculationInflightBytes != 0 || sh.SpeculationInflightLimit != 0 {
		t.Errorf("a share with no flow: speculation in flight %d, limit %d; want 0 and 0", sh.SpeculationInflightBytes, sh.SpeculationInflightLimit)
	}
}

// A refusal cancels the hints whose fills it bears on: a share's own limit
// that share's, the journal's or a full device every share's on it, and the
// version limit, which no fill counts against, none.
func TestARefusalCancelsOnlyTheHintsItBearsOn(t *testing.T) {
	const (
		queued = 2 // the hints each share leaves queued past its consumers
		files  = engine.HintConsumers + queued
		shares = 2 // the rig's share and another
	)
	for _, c := range []struct {
		name       string
		refusal    error
		own, other int // the hints left queued of the refused share, and of another
	}{
		{"the share's own limit", refusalErr(journal.LimitShare), 0, queued},
		{"the version limit", refusalErr(journal.LimitVersion), queued, queued},
		{"the journal's limit", refusalErr(journal.LimitJournal), 0, 0},
		{"a full device", fullDevice(), 0, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRemote(t, rigOpts{fills: true, fetchWorkers: shares * engine.HintConsumers})
			sb, flowB := r.addShare(t, "b")
			release := make(chan struct{})
			r.w.Inject(memory.Rule{Op: "get"}, memory.Hold(0, release))
			var once sync.Once
			t.Cleanup(func() { once.Do(func() { close(release) }) })
			for i, s := range []engine.Share{r.share, sb} {
				for _, f := range r.specFilesIn(t, s.ID, files, uint64(1+i*files)) {
					r.openWindow(t, f)
				}
				eventually(t, fmt.Sprintf("share %v never left %d hints queued", s.ID, queued), func() bool {
					return r.e.QueuedHintsForTest(s.ID) == queued
				})
			}

			r.refuse(t, c.refusal)
			if own, other := r.e.QueuedHintsForTest(r.share.ID), r.e.QueuedHintsForTest(sb.ID); own != c.own || other != c.other {
				t.Errorf("hints queued after the refusal: %d of its share, %d of another; want %d and %d", own, other, c.own, c.other)
			}
			once.Do(func() { close(release) })
			r.drain(t, r.share.ID, r.flow)
			r.drain(t, sb.ID, flowB)
		})
	}
}

// A hint dropped once it has room, here as the journal is below its low-water
// mark, gives its charge back: a charge kept would shrink the share's budget
// for as long as it is bound.
func TestADroppedHintKeepsNoCharge(t *testing.T) {
	r := newRemote(t, rigOpts{fills: true})
	r.j.SegmentCap(specChunk, 0)
	f := r.specFilesIn(t, r.share.ID, 1, 1)[0]
	r.j.SetMaxBytes(r.j.Stats().UsedBytes) // nothing of the journal is free
	r.openWindow(t, f)
	r.settle(t)
	if w, _ := r.e.ReadWindowForTest(f.id); w == 0 {
		t.Fatal("the window never opened: no hint was planned")
	}
	if pre := r.flow.prefetched(); len(pre) != 0 {
		t.Fatalf("prefetches %v below the low-water mark, want none", pre)
	}
	if got, _ := r.inflight(r.share.ID); got != 0 {
		t.Errorf("speculation in flight %d once the hint was dropped, want 0", got)
	}
}

// Read-ahead goes on after a refusal: a file read once the write was refused
// is prefetched as before it.
func TestReadAheadGoesOnAfterARefusal(t *testing.T) {
	r := newRemote(t, rigOpts{fills: true})
	r.refuse(t, refusalErr(journal.LimitSpare))
	f := r.specFilesIn(t, r.share.ID, 1, 1)[0]
	r.openWindow(t, f)
	r.settle(t)
	if pre := r.flow.prefetched(); len(pre) != 1 {
		t.Errorf("%d prefetches of a file read after the refusal, want 1", len(pre))
	}
}

// refuse has one write of the rig's share refused with refusal.
func (r *remoteRig) refuse(t *testing.T, refusal error) {
	t.Helper()
	f := r.x.Create(t, "refused")
	if err := r.j.Refuse(enginetest.CallWriteAt, refusal); err != nil {
		t.Fatal(err)
	}
	if _, err := r.e.Write(t.Context(), r.share.ID, f, 0, []byte("w"), engine.WriteOpts{Done: func() {}}); !errors.Is(err, vfserr.ErrDelay) && !errors.Is(err, vfserr.ErrNoSpace) {
		t.Fatalf("write answered %v, want a capacity refusal's delay or no space", err)
	}
	if err := r.j.Refuse(enginetest.CallWriteAt, nil); err != nil {
		t.Fatal(err)
	}
}
