package offload_test

import (
	"bytes"
	"context"
	crand "crypto/rand"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/carver"
	"github.com/cubbit/dittofs/pkg/carver/carve"
	"github.com/cubbit/dittofs/pkg/engine/enginetest"
	"github.com/cubbit/dittofs/pkg/engine/offload"
	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/remote/memory"
	"github.com/cubbit/dittofs/pkg/transform/keys"
	"github.com/cubbit/dittofs/pkg/workqueue"
)

const (
	// shortFile is a file's size under one block, put only once aged.
	shortFile = 600 << 10
)

// objects is every block name w holds.
func objects(t *testing.T, w *memory.Wrapper) []remote.Name {
	t.Helper()
	var out []remote.Name
	var at remote.Cursor
	for {
		got, next, done, err := w.List(t.Context(), at, 1<<10)
		if err != nil {
			t.Fatalf("list the store: %v", err)
		}
		for _, i := range got {
			out = append(out, i.Name)
		}
		if done {
			return out
		}
		at = next
	}
}

// intents is the metadata store's content view, keeping each put intent it
// passes through with what the store answered.
type intents struct {
	offload.Store
	mu  sync.Mutex
	got []intended
}

type intended struct {
	ns   entity.NamespaceID
	name entity.BlockName
	i    entity.Intent
	err  error
}

func (s *intents) Intend(ctx context.Context, ns entity.NamespaceID, name entity.BlockName, i entity.Intent) error {
	err := s.Store.Intend(ctx, ns, name, i)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.got = append(s.got, intended{ns, name, i, err})
	return err
}

func (s *intents) all() []intended {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.got)
}

// recordIntents puts c's store behind an intents recorder.
func recordIntents(c *carving) *intents {
	s := &intents{Store: c.d.Store}
	c.d.Store = s
	return s
}

// errIntentRefused is what failingIntents and faultyIntents answer a failed
// intent with.
var errIntentRefused = errors.New("an injected failure of a put intent")

// failingIntents is the metadata store's content view with every put intent
// failed before it reaches the store.
type failingIntents struct{ offload.Store }

func (failingIntents) Intend(context.Context, entity.NamespaceID, entity.BlockName, entity.Intent) error {
	return errIntentRefused
}

// agedPass is a pass over one file of n random bytes from seed, aged so its
// short last block is put, with its put ports composed with o.
func agedPass(t *testing.T, o enginetest.PutsOptions, seed uint64, n int) (*enginetest.Fixture, *carving, entity.FileID, []byte) {
	t.Helper()
	f := enginetest.New(t)
	_, id := f.File("a")
	content := random(seed, n)
	write(t, f, id, 0, content)
	c := newCarvingWith(t, f, o, 0, id)
	f.Clock.Advance(maxAge)
	return f, c, id, content
}

// stillDirty checks the pass reported nothing: every byte of file id is
// still dirty, and reads back as content.
func stillDirty(t *testing.T, f *enginetest.Fixture, id entity.FileID, content []byte) {
	t.Helper()
	if got := f.Offloaded(id); len(got) != 0 {
		t.Errorf("offloaded %v, want every extent still dirty", got)
	}
	got := make([]byte, len(content))
	if n, err := f.E.Read(t.Context(), f.Share.ID, id, 0, got); err != nil || !bytes.Equal(got[:n], content) {
		t.Errorf("read back %d bytes, %v; want the %d bytes written", n, err, len(content))
	}
}

// refused checks one result per file, each Retry with an error that is want
// or holds its text, and nothing put: no Upload, nothing at either store.
func refused(t *testing.T, c *carving, rs []workqueue.Result, want error, text string) {
	t.Helper()
	if len(rs) != len(c.p.Files) {
		t.Fatalf("%d results, want one per file, %d", len(rs), len(c.p.Files))
	}
	for i, r := range rs {
		if r.Outcome != workqueue.Retry || r.Err == nil || want != nil && !errors.Is(r.Err, want) || !strings.Contains(r.Err.Error(), text) {
			t.Errorf("file %d: %v, %v; want Retry with %v, %q", i, r.Outcome, r.Err, want, text)
		}
	}
	if got := c.puts.Flow.Names(); len(got) != 0 {
		t.Errorf("Upload called for %d names, want none", len(got))
	}
	if got := objects(t, c.puts.Remote); len(got) != 0 {
		t.Errorf("the namespace's store holds %d blocks, want none", len(got))
	}
	if got := objects(t, c.puts.OtherSide); len(got) != 0 {
		t.Errorf("the other configuration's store holds %d blocks, want none", len(got))
	}
}

// RFC 8 §6.3 O3, §6.6: a put whose response is lost is retried by the
// syncer under the same name and from the same plan and bytes, within one
// Upload, and the store holds one object, under that name. A pass that put
// again under a new name would leave two.
func TestPutRetriesALostResponseUnderItsName(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, c, _, _ := agedPass(t, enginetest.PutsOptions{}, 60, shortFile)
		c.puts.Remote.Inject(memory.Rule{Op: "put", Count: 1}, memory.Lose())
		rs := offload.Run(t.Context(), c.d, c.p)

		if len(rs) != 1 || rs[0].Outcome != workqueue.Done || rs[0].Err != nil {
			t.Fatalf("results %v, want the file Done: the put succeeded", rs)
		}
		names := c.puts.Flow.Names()
		if len(names) != 1 {
			t.Fatalf("Upload called for names %x, want one call", names)
		}
		if got := objects(t, c.puts.Remote); len(got) != 1 || got[0] != names[0] {
			t.Errorf("the store holds %x, want the one block %x", got, names[0])
		}
		if n := c.puts.Remote.Load().Puts[names[0]]; n < 2 {
			t.Errorf("%d puts reached the store under %x, want the lost one and the syncer's retry", n, names[0])
		}
	})
}

// RFC 8 §6.3 O3, §6.6, E8: a put failing on every try fails its Upload once
// the syncer's own bound is spent, and the pass puts that name no more: the
// store's puts under it are the one Upload's tries alone. The next pass mints
// a new name over the same chunks and stores the block under it. A retry
// layer around Upload would call it again for the name and add puts to it.
func TestPutFailingPastTheSyncersBoundIsNotRetried(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, c, _, _ := agedPass(t, enginetest.PutsOptions{}, 61, shortFile)
		undo := c.puts.Remote.Inject(memory.Rule{Op: "put"}, memory.Cut(0))
		rs := offload.Run(t.Context(), c.d, c.p)

		if len(rs) != 1 || rs[0].Outcome != workqueue.Retry || !errors.Is(rs[0].Err, remote.ErrTransient) {
			t.Fatalf("results %v, want the file Retry with the store's transient failure", rs)
		}
		first := c.puts.Flow.Names()
		if len(first) != 1 {
			t.Fatalf("Upload called for names %x, want one call for the one block", first)
		}
		// The syncer's retry budget, not only its bound, decides how many tries
		// the one Upload makes, so the row asks only that it retried.
		tries := c.puts.Remote.Load().Puts[first[0]]
		if tries < 2 {
			t.Fatalf("%d puts reached the store under %x, want the syncer's retries within its one Upload", tries, first[0])
		}

		undo()
		if rs := offload.Run(t.Context(), c.d, c.p); len(rs) != 1 || rs[0].Outcome != workqueue.Done || rs[0].Err != nil {
			t.Fatalf("second pass: results %v, want the file Done", rs)
		}
		names := c.puts.Flow.Names()
		if len(names) != 2 || names[1] == names[0] {
			t.Fatalf("Upload called for names %x, want a second call under a new name", names)
		}
		if n := c.puts.Remote.Load().Puts[names[0]]; n != tries {
			t.Errorf("%d puts under the failed name after the second pass, want its Upload's %d alone", n, tries)
		}
		if got := objects(t, c.puts.Remote); len(got) != 1 || got[0] != names[1] {
			t.Errorf("the store holds %x, want the second attempt's block %x alone", got, names[1])
		}
	})
}

// RFC 8 §6.3 (Intent), §6.6, RFC 5 Appendix B.2: a plan whose captured
// namespace is no longer the share's write namespace, the share moved
// between its capture and its intent, is refused before any intent or put,
// its content left Dirty, and a pass under the namespace restored puts it. An
// intent that compared nothing, or compared after the put, would put chunk
// IDs keyed under the old namespace.
func TestIntentRefusesAPlanWhoseNamespaceMoved(t *testing.T) {
	f, c, id, content := agedPass(t, enginetest.PutsOptions{}, 62, shortFile)
	in := recordIntents(c)
	ns := c.p.Namespace
	moved := entity.NewNamespaceID()
	var now atomic.Pointer[entity.NamespaceID]
	now.Store(&ns)
	c.p.WriteNamespace = func() entity.NamespaceID { return *now.Load() }
	offload.OnPlanned(&c.p, func(carver.BlockPlan) error {
		now.Store(&moved) // after the capture, before the plan's intent
		return nil
	})
	rs := offload.Run(t.Context(), c.d, c.p)

	refused(t, c, rs, nil, "write namespace moved")
	if got := in.all(); len(got) != 0 {
		t.Errorf("%d intents recorded, want none for a plan refused for its namespace", len(got))
	}
	stillDirty(t, f, id, content)

	offload.OnPlanned(&c.p, nil)
	now.Store(&ns)
	if rs := offload.Run(t.Context(), c.d, c.p); len(rs) != 1 || rs[0].Err != nil {
		t.Fatalf("pass under the namespace restored: %v, want no error", rs)
	}
	if got := objects(t, c.puts.Remote); len(got) != 1 {
		t.Errorf("the store holds %d blocks after the namespace was restored, want the re-offered one", len(got))
	}
}

// RFC 8 §10.4, §6.3 (Intent), RFC 5 Appendix B.2: a pass whose namespace's
// current data key, or its chunk-ID key, is destroyed is refused before any
// intent with the provider's refusal, nothing put and the content Dirty. The
// pin reads only the data key, so a check of the pin alone passes the second
// leg.
func TestIntentRefusesDestroyedMaterial(t *testing.T) {
	for _, leg := range []struct {
		name    string
		destroy func(p *enginetest.Puts)
	}{
		{"data key", func(p *enginetest.Puts) { p.Keys.Destroy(p.DataKey) }},
		{"chunk-ID key", func(p *enginetest.Puts) { p.Keys.Destroy(p.ChunkID) }},
	} {
		t.Run(leg.name, func(t *testing.T) {
			f, c, id, content := agedPass(t, enginetest.PutsOptions{Encrypt: true}, 63, shortFile)
			in := recordIntents(c)
			leg.destroy(c.puts)
			rs := offload.Run(t.Context(), c.d, c.p)

			refused(t, c, rs, keys.ErrMaterialDestroyed, "")
			if got := in.all(); len(got) != 0 {
				t.Errorf("%d intents recorded, want none for destroyed material", len(got))
			}
			stillDirty(t, f, id, content)
		})
	}
}

// RFC 5 §3.2, RFC 8 §2.1: a pass whose store is another configuration's is
// refused when its put is built, before any intent, naming the namespace and
// the store, with nothing at either store and the content Dirty. A put built
// after the intent, or never checked, fails the intent or store checks.
func TestPutIntoAnotherConfigurationsStoreIsRefusedBeforeItsIntent(t *testing.T) {
	f, c, id, content := agedPass(t, enginetest.PutsOptions{}, 64, shortFile)
	in := recordIntents(c)
	c.p.Store = c.puts.Other
	rs := offload.Run(t.Context(), c.d, c.p)

	refused(t, c, rs, nil, c.p.Namespace.String())
	if got := in.all(); len(got) != 0 {
		t.Errorf("%d intents recorded, want none for a store of another configuration", len(got))
	}
	stillDirty(t, f, id, content)
}

// RFC 5 §3.2: a pass whose namespace names a store configuration the wiring
// was not given is refused at its pin, before any intent, naming the
// namespace, with nothing at either store and the content Dirty; the next
// pass is refused alike, never answered from the other configuration.
func TestIntentRefusesANamespaceWithNoConfiguration(t *testing.T) {
	f, c, id, content := agedPass(t, enginetest.PutsOptions{WithoutOwn: true}, 65, shortFile)
	in := recordIntents(c)
	for pass := range 2 {
		rs := offload.Run(t.Context(), c.d, c.p)
		refused(t, c, rs, nil, "which the wiring was not given")
		if got := in.all(); len(got) != 0 {
			t.Errorf("pass %d: %d intents recorded, want none for a namespace with no configuration", pass, len(got))
		}
	}
	stillDirty(t, f, id, content)
}

// probedFlow is a flow that hands at each Upload's name before it passes the
// Upload through.
type probedFlow struct {
	offload.Flow
	at func(remote.Name)
}

func (p probedFlow) Upload(ctx context.Context, name remote.Name, size int64, attempt func(ctx context.Context, m remote.Meter) error) error {
	p.at(name)
	return p.Flow.Upload(ctx, name, size, attempt)
}

// RFC 8 §6.6, E8: a block's put intent, carrying the pass's shard, primary
// epoch and node epoch, is recorded before its Upload starts, while the
// store holds nothing; and a pass whose intent fails past its tries puts
// nothing, its content Dirty. A put that ran before its intent, or an intent
// that dropped an epoch, fails a check.
func TestIntentIsRecordedBeforeThePut(t *testing.T) {
	t.Run("recorded first", func(t *testing.T) {
		f, c, _, _ := agedPass(t, enginetest.PutsOptions{}, 66, shortFile)
		in := recordIntents(c)
		c.p.Intent = entity.Intent{Domain: entity.DomainShard, ID: 7, Epoch: 41, Node: [16]byte{15: 3}, NodeEpoch: 9}
		var probed []remote.Name
		c.p.Flow = probedFlow{Flow: c.p.Flow, at: func(name remote.Name) {
			probed = append(probed, name)
			if intent, _ := f.BlockRecords(entity.BlockName(name)); !intent {
				t.Errorf("Upload of %x started with no intent recorded for it", name)
			}
			if got := objects(t, c.puts.Remote); len(got) != 0 {
				t.Errorf("Upload of %x started with %d blocks at the store, want none before it", name, len(got))
			}
		}}
		if rs := offload.Run(t.Context(), c.d, c.p); len(rs) != 1 || rs[0].Err != nil {
			t.Fatalf("results %v, want no error", rs)
		}
		got := in.all()
		if len(probed) != 1 || len(got) != 1 {
			t.Fatalf("%d Uploads and %d intents, want one of each", len(probed), len(got))
		}
		want := intended{c.p.Namespace, entity.BlockName(probed[0]), c.p.Intent, nil}
		if got[0] != want {
			t.Errorf("intent %+v, want %+v: the put's name under the pass's namespace and epochs", got[0], want)
		}
	})
	t.Run("failed past its tries", func(t *testing.T) {
		f, c, id, content := agedPass(t, enginetest.PutsOptions{}, 67, shortFile)
		c.d.Store = failingIntents{c.d.Store}
		rs := offload.Run(t.Context(), c.d, c.p)
		refused(t, c, rs, errIntentRefused, "put intent")
		stillDirty(t, f, id, content)
	})
}

// RFC 8 §6.6, RFC 2 §4.2: each attempt's name is BlockName over the pass's
// captured namespace, a fresh nonce from the pass's source, the pin's chain
// ID and the carried chunks' IDs in block order; two attempts over the same
// chunks, the first failed at its Upload, draw two nonces and so two names. A
// reused nonce, or a name over other inputs, fails a check.
func TestEachAttemptMintsItsNameFromAFreshNonce(t *testing.T) {
	const seed = 68
	_, c, _, _ := agedPass(t, enginetest.PutsOptions{}, seed, shortFile)
	c.d.Rand = rand.NewChaCha8([32]byte{seed})
	plans := planning(c)
	failed := errors.New("an injected failed put")
	c.puts.Flow.Fail(failed)
	for pass, want := range []error{failed, nil} {
		if rs := offload.Run(t.Context(), c.d, c.p); len(rs) != 1 || !errors.Is(rs[0].Err, want) {
			t.Fatalf("pass %d: results %v, want the error %v", pass, rs, want)
		}
	}
	names := c.puts.Flow.Names()
	if len(*plans) != 2 || len(names) != 2 {
		t.Fatalf("%d plans and %d Uploads over two passes, want one of each per pass", len(*plans), len(names))
	}
	pin, err := c.puts.Chain.Pin(t.Context(), c.p.Namespace)
	if err != nil {
		t.Fatalf("Pin: %v", err)
	}
	chain := pin.ID()
	pin.Release()
	nonces := rand.NewChaCha8([32]byte{seed})
	for i, pl := range *plans {
		var nonce [16]byte
		_, _ = nonces.Read(nonce[:]) // ChaCha8's Read never fails
		ids := make([]entity.ChunkHash, len(pl.Carried))
		for k, ch := range pl.Carried {
			ids[k] = ch.Hash
		}
		if want := remote.Name(carve.BlockName(c.p.Namespace, nonce, chain, ids)); names[i] != want {
			t.Errorf("attempt %d named %x, want BlockName over the namespace, its nonce, the chain ID and its chunk IDs, %x", i, names[i], want)
		}
	}
	if names[0] == names[1] {
		t.Errorf("two attempts over the same chunks both named %x, want a new name per attempt", names[0])
	}
}

// RFC 8 §6.3, RFC 3 §3.5: the source recomputes each chunk's ID as it reads
// and fails the put when the offered bytes no longer match it, so nothing is
// stored. The flip lands after the carve, as bytes changing under an offer
// would.
func TestPutFailsOnAChunkChangedUnderIt(t *testing.T) {
	f := enginetest.New(t)
	_, id := f.File("a")
	content := random(69, 3*maxChunk)
	write(t, f, id, 0, content)
	c := newCarving(t, f, 0, id)
	faults := enginetest.NewOfferFaults(f.Handle())
	c.d.Offers = faults
	offload.OnPlanned(&c.p, func(carver.BlockPlan) error {
		faults.FlipOffered(journal.NewFileID(id))
		return nil
	})
	f.Clock.Advance(maxAge)
	rs := offload.Run(t.Context(), c.d, c.p)

	if len(rs) != 1 || rs[0].Outcome != workqueue.Retry || rs[0].Err == nil || !strings.Contains(rs[0].Err.Error(), "no longer match its ID") {
		t.Fatalf("results %v, want the file Retry with the changed chunk's mismatch", rs)
	}
	if got := objects(t, c.puts.Remote); len(got) != 0 {
		t.Errorf("the store holds %d blocks, want none put over a changed chunk", len(got))
	}
	if got := f.Offloaded(id); len(got) != 0 {
		t.Errorf("offloaded %v, want every extent still dirty", got)
	}
}

// RFC 8 §6.3 ("The put streams from the offer"), RFC 3 §3.5: a range over a
// block's source holds one chunk of Max bytes at a time, so the bytes it
// allocates are flat from a 1 MiB block to a 64 MiB one. A source that
// buffered the block, or allocated a buffer per chunk, grows with it.
func TestAllocsSourceHoldsOneChunk(t *testing.T) {
	if prof.RaceEnabled {
		t.Skip("the race detector allocates")
	}
	const small, large = carver.MinBlockTarget, carver.MaxBlockTarget
	const slack = 1 << 10 // the iterator's closures, never a chunk
	set, err := carve.NewSettings(enginetest.Target, false, [32]byte{}, [32]byte{1})
	if err != nil {
		t.Fatalf("carver settings: %v", err)
	}
	content := random(70, large)
	perPut := func(size int) int64 {
		id := entity.FileID{1}
		var carried []carver.ChunkInfo
		for off := 0; off < size; off += set.Max() {
			carried = append(carried, carver.ChunkInfo{File: id, Chunk: carver.Chunk{
				Offset: int64(off), Length: int32(set.Max()), Hash: carve.ChunkID(set, content[off:off+set.Max()]),
			}})
		}
		offers := []journal.Offer{{ID: journal.NewFileID(id), Offered: bytes.NewReader(content)}}
		d := offload.Deps{Carver: cutter{}}
		p := offload.Pass{Settings: set}
		var failed error // b.Fatal would only end the benchmark, not the test
		r := testing.Benchmark(func(b *testing.B) {
			for b.Loop() {
				for _, err := range offload.Source(d, p, offers, carried) {
					if err != nil && failed == nil {
						failed = err
					}
				}
			}
		})
		if failed != nil {
			t.Fatalf("source over a %d-byte block: %v", size, failed)
		}
		return r.AllocedBytesPerOp()
	}
	s, l := perPut(small), perPut(large)
	if s < int64(set.Max()) || l > s+slack {
		t.Errorf("a range over a %d-byte block allocates %d bytes and over a %d-byte one %d, want one Max buffer per source range, %d, within %d", small, s, large, l, set.Max(), slack)
	}
}

// faultyIntents is the metadata store's content view with the replies to
// its first fails put intents failed: before the intent reaches the store,
// or, with lost, after the store recorded it.
type faultyIntents struct {
	offload.Store
	lost  bool
	mu    sync.Mutex
	fails int
}

func (s *faultyIntents) Intend(ctx context.Context, ns entity.NamespaceID, name entity.BlockName, i entity.Intent) error {
	var err error
	if s.lost {
		err = s.Store.Intend(ctx, ns, name, i)
	}
	s.mu.Lock()
	fail := s.fails > 0
	if fail {
		s.fails--
	}
	s.mu.Unlock()
	switch {
	case fail:
		return errIntentRefused
	case s.lost:
		return err
	}
	return s.Store.Intend(ctx, ns, name, i)
}

// RFC 8 §6.3 (Intent), §6.6: an intent that fails is tried again in place,
// under the same name, up to the pipeline's tries, and the plan is put once
// one is recorded: one intent, one Upload, one block. An intent tried once
// would refuse the plan.
func TestIntentIsTriedAgainInPlace(t *testing.T) {
	_, c, _, _ := agedPass(t, enginetest.PutsOptions{}, 69, shortFile)
	in := recordIntents(c)
	c.d.Store = &faultyIntents{Store: in, fails: offload.IntendTries - 1}
	rs := offload.Run(t.Context(), c.d, c.p)

	if len(rs) != 1 || rs[0].Outcome != workqueue.Done || rs[0].Err != nil {
		t.Fatalf("results %v, want the file Done: the intent was recorded on its last try", rs)
	}
	got := in.all()
	if len(got) != 1 || got[0].err != nil {
		t.Fatalf("intents %v, want one recorded", got)
	}
	names := c.puts.Flow.Names()
	if len(names) != 1 || names[0] != remote.Name(got[0].name) {
		t.Errorf("Upload called for names %x, want one call under the intent's name %x", names, got[0].name)
	}
	if objs := objects(t, c.puts.Remote); len(objs) != 1 {
		t.Errorf("the store holds %d blocks, want one", len(objs))
	}
}

// RFC 8 §6.6: a nonce source that reads short refuses the plan before its
// intent, nothing put. A name minted from a part-filled nonce could repeat.
func TestIntentRefusesAShortNonce(t *testing.T) {
	f, c, id, content := agedPass(t, enginetest.PutsOptions{}, 70, shortFile)
	in := recordIntents(c)
	c.d.Rand = io.LimitReader(crand.Reader, 8)
	rs := offload.Run(t.Context(), c.d, c.p)

	refused(t, c, rs, io.ErrUnexpectedEOF, "nonce")
	if got := in.all(); len(got) != 0 {
		t.Errorf("%d intents recorded, want none for a plan with no nonce", len(got))
	}
	stillDirty(t, f, id, content)
}

// RFC 8 §6.3 O6, D13: a file whose put the syncer throttles is Throttled,
// its content Dirty and nothing stored; one whose plans failed both
// throttled and otherwise is Retry with the other failure. A pass that
// mapped no failure to Throttled would count a store's trouble on the file.
func TestThrottledPutIsThrottled(t *testing.T) {
	throttled := fmt.Errorf("an injected full queue: %w", remote.ErrThrottled)
	t.Run("throttled alone", func(t *testing.T) {
		f, c, id, content := agedPass(t, enginetest.PutsOptions{}, 71, shortFile)
		c.puts.Flow.Fail(throttled)
		rs := offload.Run(t.Context(), c.d, c.p)

		if len(rs) != 1 || rs[0].Outcome != workqueue.Throttled || !errors.Is(rs[0].Err, remote.ErrThrottled) {
			t.Fatalf("results %v, want the file Throttled with the syncer's refusal", rs)
		}
		stillDirty(t, f, id, content)
		if got := objects(t, c.puts.Remote); len(got) != 0 {
			t.Errorf("the store holds %d blocks, want none", len(got))
		}
	})
	t.Run("throttled and failed", func(t *testing.T) {
		_, c, _, _ := agedPass(t, enginetest.PutsOptions{}, 72, 2*carver.MinBlockTarget+shortFile)
		failed := errors.New("an injected failed put")
		c.puts.Flow.Fail(throttled, failed)
		rs := offload.Run(t.Context(), c.d, c.p)

		if n := len(c.puts.Flow.Names()); n < 2 {
			t.Fatalf("Upload called %d times, want the file's two plans or more", n)
		}
		if len(rs) != 1 || rs[0].Outcome != workqueue.Retry || !errors.Is(rs[0].Err, failed) {
			t.Fatalf("results %v, want the file Retry with its failed put", rs)
		}
	})
	t.Run("throttled, then a pass failure stopped another file", func(t *testing.T) {
		f := enginetest.New(t)
		_, a := f.File("a")
		_, b := f.File("b")
		const size = 2 * carver.MinBlockTarget
		write(t, f, a, 0, random(74, size))
		write(t, f, b, 0, random(75, size))
		c := newCarving(t, f, 0, a, b)
		const tries = 8 // more than a's plans: every put of the pass throttled
		c.puts.Flow.Fail(slices.Repeat([]error{throttled}, tries)...)
		offload.OnPlanned(&c.p, func(pl carver.BlockPlan) error {
			if !slices.ContainsFunc(pl.Refs, func(r carver.ChunkInfo) bool { return r.File == a }) {
				return errPass // the first plan past a's last
			}
			return nil
		})
		f.Clock.Advance(maxAge)
		rs := offload.Run(t.Context(), c.d, c.p)

		if len(rs) != 2 || rs[0].Outcome != workqueue.Throttled || !errors.Is(rs[0].Err, remote.ErrThrottled) {
			t.Fatalf("results %v, want file a Throttled: every plan of it was taken before the failure", rs)
		}
		if rs[1].Outcome != workqueue.Retry || !errors.Is(rs[1].Err, errPass) {
			t.Errorf("file b: %v, %v; want Retry with the pass's failure", rs[1].Outcome, rs[1].Err)
		}
	})
	t.Run("throttled, then the pass failed", func(t *testing.T) {
		_, c, _, _ := agedPass(t, enginetest.PutsOptions{}, 73, 2*carver.MinBlockTarget+shortFile)
		c.puts.Flow.Fail(throttled)
		plans := 0
		offload.OnPlanned(&c.p, func(carver.BlockPlan) error {
			if plans++; plans == 2 {
				return errPass
			}
			return nil
		})
		rs := offload.Run(t.Context(), c.d, c.p)

		if plans < 2 || len(rs) != 1 || rs[0].Outcome != workqueue.Retry || !errors.Is(rs[0].Err, errPass) {
			t.Fatalf("%d plans, results %v; want the file Retry with the pass's failure", plans, rs)
		}
	})
}

// RFC 8 §6.3 (Intent), RFC 6 §7.6: an intent whose reply was lost was
// recorded, and the next try in place records the same intent again and
// succeeds, so the plan is put under its name. A store that refused the
// intent as already recorded would abandon the attempt unput.
func TestIntentWhoseReplyWasLostIsTriedAgainInPlace(t *testing.T) {
	_, c, _, _ := agedPass(t, enginetest.PutsOptions{}, 73, shortFile)
	in := recordIntents(c)
	c.d.Store = &faultyIntents{Store: in, lost: true, fails: 1}
	rs := offload.Run(t.Context(), c.d, c.p)

	if len(rs) != 1 || rs[0].Outcome != workqueue.Done || rs[0].Err != nil {
		t.Fatalf("results %v, want the file Done: the second try found its intent recorded", rs)
	}
	got := in.all()
	if len(got) != 2 || got[0].err != nil || got[1].err != nil || got[0].name != got[1].name {
		t.Fatalf("intents %v, want two tries under one name, both recorded", got)
	}
	names := c.puts.Flow.Names()
	if len(names) != 1 || names[0] != remote.Name(got[0].name) {
		t.Errorf("Upload called for names %x, want one call under the intent's name %x", names, got[0].name)
	}
	if objs := objects(t, c.puts.Remote); len(objs) != 1 {
		t.Errorf("the store holds %d blocks, want one", len(objs))
	}
}

// RFC 3 §1.3: an Upload is charged the block's largest encoded length, the
// format's header cap and each carried chunk's largest encoding under the
// pinned chain. A charge of the header alone, or of the bodies alone, would
// let the flow take more than its share of the workers.
func TestPutChargesTheFlowTheBlocksLargestEncodedLength(t *testing.T) {
	_, c, _, _ := agedPass(t, enginetest.PutsOptions{Encrypt: true}, 74, shortFile)
	if rs := offload.Run(t.Context(), c.d, c.p); len(rs) != 1 || rs[0].Err != nil {
		t.Fatalf("results %v, want no error", rs)
	}
	pin, err := c.puts.Chain.Pin(t.Context(), c.p.Namespace)
	if err != nil {
		t.Fatalf("pin the namespace's chain: %v", err)
	}
	defer pin.Release()
	if c.p.HeaderCap <= 0 {
		t.Fatalf("the pass's header cap is %d, want the block format's", c.p.HeaderCap)
	}
	want := c.p.HeaderCap
	for _, ch := range c.chunks {
		want += int64(pin.MaxEncodedLen(int(ch.Length)))
	}
	if got := c.puts.Flow.Sizes(); len(got) != 1 || got[0] != want {
		t.Errorf("Upload sizes %v, want one of %d: the header cap %d and %d chunks' largest encodings", got, want, c.p.HeaderCap, len(c.chunks))
	}
}
