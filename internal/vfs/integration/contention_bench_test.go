//go:build vfs_load

package integration

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/benchdir"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/openstate"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/test/stress"
)

// contentionNs are the numbers of concurrent callers each leg is swept over.
var contentionNs = []int{1, 4, 16, 64}

// contentionMaxN is the largest of contentionNs: the users, and the SMB
// clients, the composition makes.
const contentionMaxN = 64

// contentionWrite is what one write writes: a page, at the writer's own
// slot of the file.
const contentionWrite = 4 << 10

// contentionShared is the mode of the file written and the directory
// created in: every user writes it.
const contentionShared = 0o777

// contentionOp names one call's durations in the recorder.
const contentionOp stress.Op = "call"

// contentionPercentile is the percentile of one call each leg reports.
const contentionPercentile = 99

// contentionFixture is the composition BenchmarkContention runs over: a
// call per user, NFSv3-shaped, and the same users as SMB clients, which open.
type contentionFixture struct {
	nc     *nodeComposition
	svc    vfs.Service
	calls  []vfs.Call
	opens  []vfs.Call
	root   vfs.Handle
	spares int
	runs   atomic.Int64 // names each run's own file or directory
}

// composeContention builds the composition under the bench directory, at
// the scale loadScaleEnv names, with contentionMaxN users, each also
// connected as an SMB client.
func composeContention(b *testing.B) *contentionFixture {
	b.Helper()
	// Registered first, so its checks run after the composition's stop.
	prof.Watch(b, prof.Options{})
	base := loadBase(b)
	p, scale := loadScale(b)
	if scale == "full" {
		if err := benchdir.Refusal(base); err != nil {
			b.Fatalf("bench: %v", err)
		}
	}
	p.clients = contentionMaxN
	nc := composeNode(b, base, p)
	ctx := b.Context()
	f := &contentionFixture{nc: nc, svc: nc.fs, calls: nc.clients, spares: p.journal.SpareTarget}
	root, _, err := f.svc.Root(ctx, f.calls[0], vfs.ShareRef{Path: nc.store.Share.Path})
	if err != nil {
		b.Fatalf("bench: the share's root: %v", err)
	}
	f.root = root
	for i, c := range f.calls {
		cl := openstate.Client{ClientRecord: entity.ClientRecord{Protocol: entity.ProtocolSMB, Name: fmt.Appendf(nil, "contention-%d", i), Boot: [8]byte{1}, Recovery: entity.RecoverReconnect}}
		pr, err := nc.opens.Clients().Propose(ctx, cl, nodeClient)
		if err != nil {
			b.Fatalf("bench: SMB client %d: %v", i, err)
		}
		id, _, err := nc.opens.Clients().Connect(ctx, cl, &pr)
		if err != nil {
			b.Fatalf("bench: SMB client %d: %v", i, err)
		}
		c.Caps, c.Client = vfs.SMBCaps, id
		f.opens = append(f.opens, c)
	}
	printLoadBox(b, base, scale, 1)
	return f
}

// create makes a fresh object of kind in the share's root as the first
// user, open to every user, and answers its handle.
func (f *contentionFixture) create(b *testing.B, role string, kind vfs.CreateKind) vfs.Handle {
	b.Helper()
	name := fmt.Sprintf("%s-%d", role, f.runs.Add(1))
	res, err := f.svc.Create(b.Context(), f.calls[0], f.root, []byte(name), vfs.CreateArgs{Kind: kind, Attrs: vfs.Attrs{}.WithMode(contentionShared)})
	if err != nil {
		b.Fatalf("bench: create %s: %v", name, err)
	}
	return res.Handle
}

// contend makes b.N calls of call, spread over n callers running at once,
// each taking the next call's number as it finishes one. It times every
// call, and reports the calls per second over the whole run and the p99 of
// one call. A call answers how long it took, so one that waited off the
// clock leaves the wait out; its first error fails the benchmark.
func contend(b *testing.B, n int, call func(ctx context.Context, w, i int) (time.Duration, error)) {
	ctx, cancel := context.WithCancel(b.Context())
	defer cancel()
	took := make([][]time.Duration, n)
	var (
		next     atomic.Int64
		failOnce sync.Once
		failed   error
		wg       sync.WaitGroup
	)
	b.ResetTimer()
	for w := range n {
		wg.Go(func() {
			for {
				i := int(next.Add(1)) - 1
				if i >= b.N || ctx.Err() != nil {
					return
				}
				d, err := call(ctx, w, i)
				if err != nil {
					failOnce.Do(func() { failed = fmt.Errorf("caller %d, call %d: %w", w, i, err) })
					cancel()
					return
				}
				took[w] = append(took[w], d)
			}
		})
	}
	wg.Wait()
	b.StopTimer()
	if failed != nil {
		b.Fatalf("%v", failed)
	}
	rec := stress.NewRecorder()
	for _, d := range slices.Concat(took...) {
		rec.Observe(contentionOp, d, 0)
	}
	b.ReportMetric(float64(b.N)/b.Elapsed().Seconds(), "ops/s")
	b.ReportMetric(float64(rec.Percentile(contentionOp, contentionPercentile))/float64(time.Microsecond), fmt.Sprintf("p%d-µs", contentionPercentile))
}

// timed runs fn and answers how long it took.
func timed(fn func() error) (time.Duration, error) {
	start := time.Now()
	err := fn()
	return time.Since(start), err
}

// BenchmarkContention times N callers at once on one object through the
// service, over the composition the node builds, on the device under test,
// for N of 1, 4, 16 and 64: what the lock order and fold admission
// serialise. Each run makes a fresh file or directory, and ends with a
// check of what its calls left, off the clock: a run that timed refusals,
// or creates that collided, fails rather than reporting a figure.
//
// leg=writers-one-file: the callers write the N pages of one file, call i
// page i mod N, through an anonymous reference, as an NFSv3 client does;
// the file ends at the size its N pages give, and each page reads back as
// its own.
//
// leg=openers-one-file: each caller, an SMB client of its own, opens one
// file for reading, denying nothing, then closes it; the figure is the
// open's. Every open is closed at the end: an open denying every other
// is granted.
//
// leg=creates-one-directory: the callers create files in one directory,
// each named by its call's number; the directory ends holding every create.
func BenchmarkContention(b *testing.B) {
	f := composeContention(b)
	for _, n := range contentionNs {
		b.Run(fmt.Sprintf("leg=writers-one-file/n=%d", n), func(b *testing.B) { f.writers(b, n) })
	}
	for _, n := range contentionNs {
		b.Run(fmt.Sprintf("leg=openers-one-file/n=%d", n), func(b *testing.B) { f.openers(b, n) })
	}
	for _, n := range contentionNs {
		b.Run(fmt.Sprintf("leg=creates-one-directory/n=%d", n), func(b *testing.B) { f.creates(b, n) })
	}
}

// contentionPage is page p's content: no run of zeros, and no two pages
// alike, so a page written over another's, or not at all, shows. The seed
// skips the low bit, which opsContent sets on every byte.
func contentionPage(p int) []byte {
	return opsContent(contentionWrite, byte(p<<1))
}

// decision: a write the journal refuses for want of a spare is retried once
// the pool has refilled, and the wait is left out of the call's duration, as
// BenchmarkOps leaves it out; the calls per second span it, since the other
// callers go on meanwhile. Each wait is counted in spare-waits/op, so a run
// the pool held back shows it.
func (f *contentionFixture) writers(b *testing.B, n int) {
	ctx := b.Context()
	h := f.create(b, "writers", vfs.CreateRegular)
	ref := vfs.Anonymous(h)
	pages := make([][]byte, n)
	for p := range pages {
		pages[p] = contentionPage(p)
	}
	var waits atomic.Int64
	contend(b, n, func(ctx context.Context, w, i int) (time.Duration, error) {
		p := i % n
		for {
			var res vfs.WriteResult
			d, err := timed(func() (err error) {
				res, err = f.svc.Write(ctx, f.calls[w], ref, int64(p)*contentionWrite, pages[p], vfs.Unstable)
				return err
			})
			if delayedForSpare(err) {
				waits.Add(1)
				if err := f.nc.awaitSpares(ctx, f.spares); err != nil {
					return 0, err
				}
				continue
			}
			if err == nil && res.N != contentionWrite {
				err = fmt.Errorf("wrote %d bytes, want %d", res.N, contentionWrite)
			}
			return d, err
		}
	})
	b.ReportMetric(float64(waits.Load())/float64(b.N), "spare-waits/op")

	// Calls 0 to n-1 wrote every page; a run of fewer calls, the first b.N.
	written := min(n, b.N)
	if _, err := f.svc.Commit(ctx, f.calls[0], ref, 0, 0); err != nil {
		b.Fatalf("commit the file: %v", err)
	}
	got, err := f.svc.GetAttr(ctx, f.calls[0], h)
	if want := int64(written) * contentionWrite; err != nil || got.Size != want {
		b.Fatalf("the file of %d pages written: size %d, %v; want %d", written, got.Size, err, want)
	}
	buf := make([]byte, contentionWrite)
	for p := range written {
		rd, err := f.svc.Read(ctx, f.calls[0], ref, int64(p)*contentionWrite, buf)
		k := rd.N
		if err != nil || k != contentionWrite || !slices.Equal(buf, pages[p]) {
			b.Fatalf("page %d: %d bytes, %v; want its %d bytes", p, k, err, contentionWrite)
		}
	}
}

// delayedForSpare reports whether err is the journal asking for a retry
// once its pool has made a spare.
func delayedForSpare(err error) bool {
	var d *vfs.Delay
	return errors.As(err, &d) && d.Cause == vfs.DelayCapacity
}

func (f *contentionFixture) openers(b *testing.B, n int) {
	ctx := b.Context()
	h := f.create(b, "opened", vfs.CreateRegular)
	req := vfs.OpenRequest{H: h, Disposition: vfs.OpenExisting, Access: entity.ReadData}
	contend(b, n, func(ctx context.Context, w, _ int) (time.Duration, error) {
		var res vfs.OpenResult
		d, err := timed(func() (err error) {
			res, err = f.svc.Open(ctx, f.opens[w], req)
			return err
		})
		if err != nil {
			return 0, fmt.Errorf("open: %w", err)
		}
		if _, err := f.svc.Close(ctx, f.opens[w], res.Ref, vfs.Seqs{}); err != nil {
			return 0, fmt.Errorf("close: %w", err)
		}
		return d, nil
	})

	// An open left behind, reading, refuses an open that denies reading.
	sole := vfs.OpenRequest{H: h, Disposition: vfs.OpenExisting, Access: entity.ReadData, Deny: entity.ReadData | entity.WriteData | entity.Delete}
	res, err := f.svc.Open(ctx, f.opens[0], sole)
	if err != nil {
		b.Fatalf("an open denying every other, once every open was closed: %v, want granted", err)
	}
	if _, err := f.svc.Close(ctx, f.opens[0], res.Ref, vfs.Seqs{}); err != nil {
		b.Fatalf("close the open denying every other: %v", err)
	}
}

func (f *contentionFixture) creates(b *testing.B, n int) {
	ctx := b.Context()
	dir := f.create(b, "created", vfs.CreateDir)
	args := vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: vfs.Attrs{}.WithMode(vfsFileMode)}
	contend(b, n, func(ctx context.Context, w, i int) (time.Duration, error) {
		name := fmt.Appendf(nil, "c%d", i)
		return timed(func() error {
			_, err := f.svc.Create(ctx, f.calls[w], dir, name, args)
			return err
		})
	})

	listed := 0
	for after := vfs.Cursor(0); ; {
		page, err := f.svc.ReadDir(ctx, f.calls[0], dir, after, vfsPageEntries, vfs.EntryFile)
		if err != nil {
			b.Fatalf("list the directory after %d entries: %v", listed, err)
		}
		listed += listedFiles(page)
		if page.EOF {
			break
		}
		after = page.Next
	}
	if listed != b.N {
		b.Fatalf("the directory %d creates made: %d entries, want %d", b.N, listed, b.N)
	}
}
