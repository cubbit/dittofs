//go:build integration

package s3

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"runtime"
	"slices"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"golang.org/x/sync/errgroup"

	"github.com/cubbit/dittofs/pkg/journal/journaltest/benchdir"
	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/remote/s3/s3fault"
)

// benchBlock is one full block: the carver's 4 MiB target.
const benchBlock = 4 << 20

// benchLimit is the client's connection limit in the data-path benchmarks:
// the put curve's largest step, so no step waits on the pool.
const benchLimit = 16

// requests passes every request through to the client's transport and counts
// it, so a benchmark reads how many requests its ops sent. It keeps a count,
// not a record, so a long run holds nothing per request.
type requests struct {
	next http.RoundTripper
	n    atomic.Int64
}

func (r *requests) RoundTrip(req *http.Request) (*http.Response, error) {
	r.n.Add(1)
	return r.next.RoundTrip(req)
}

// benchRig is one store under a fresh namespace of Service's target, every
// request of its client counted, and the connections it opened kept.
type benchRig struct {
	tg  s3fault.Target
	c   *Client
	s   *store
	req *requests
	rec *sink
}

// newBenchRig opens the store on a client of limit connections, keeping idle
// of them for reuse when idle > 0 and the client's own sizing otherwise, and
// prints the run's configuration lines.
func newBenchRig(b *testing.B, limit, idle int) *benchRig {
	b.Helper()

	tg := s3fault.Service(b)
	watch(b, tg)

	r := &benchRig{tg: tg, req: &requests{}, rec: &sink{}}

	c, err := NewClient(ClientConfig{
		Endpoint:        tg.Endpoint,
		Region:          tg.Region,
		Bucket:          tg.Bucket,
		AccessKeyID:     tg.AccessKeyID.Value(),
		SecretAccessKey: tg.SecretAccessKey.Value(),
		TrustRoots:      tg.Transport.TLSClientConfig.RootCAs,
		Limit:           limit,
		MaxBlockSize:    benchBlock,
	}, Deps{
		Logger:    slog.New(slog.DiscardHandler),
		Recorder:  r.rec,
		Dial:      tg.Transport.DialContext,
		Transport: func(rt http.RoundTripper) http.RoundTripper { r.req.next = rt; return r.req },
	})
	if err != nil {
		b.Fatalf("NewClient: %v", err)
	}
	b.Cleanup(func() { _ = c.Close() })

	if idle > 0 {
		c.capIdle(idle)
	}

	st, _, err := Open(b.Context(), c, tg.Namespace(b), remote.Mutable)
	if err != nil {
		b.Fatalf("Open on %s: %v", tg, err)
	}
	b.Cleanup(func() { _ = st.Close() })

	r.c, r.s = c, st.(*store)
	printConfig(b, tg, limit)

	return r
}

// printConfig writes the service, its region, the client's connection limit
// and the box's memory as configuration lines benchstat and dt's go-bench
// reader apply to every result below them; go test prints goos, goarch and
// cpu itself.
func printConfig(b *testing.B, tg s3fault.Target, limit int) {
	b.Helper()

	box, err := benchdir.Describe(b.TempDir())
	if err != nil {
		b.Fatalf("reading the box: %v", err)
	}

	fmt.Printf("service: %s\nregion: %s\nlimit: %d\nmem: %s\n", tg.Service, tg.Region, limit, box.Memory)
}

// sizeName is n bytes as a sub-benchmark's key: 4KiB, 1MiB.
func sizeName(n int) string {
	switch {
	case n >= 1<<20 && n%(1<<20) == 0:
		return fmt.Sprintf("%dMiB", n>>20)
	case n >= 1<<10 && n%(1<<10) == 0:
		return fmt.Sprintf("%dKiB", n>>10)
	}

	return fmt.Sprintf("%dB", n)
}

// sum is body's checksum in the mechanism the store's check chose, nil when
// it compares the ETag.
func (r *benchRig) sum(body []byte) []byte {
	switch r.s.choice.sum {
	case remote.ChecksumCRC32C:
		return crc32cOf(body)
	case remote.ChecksumMD5:
		s := md5.Sum(body)
		return s[:]
	}

	return nil
}

// rawPut is the store's put of body under key as one SDK call on the client
// the store is built on, carrying the same integrity header and class.
func (r *benchRig) rawPut(ctx context.Context, key string, body, sum []byte) error {
	in := &s3.PutObjectInput{
		Bucket:        &r.c.cfg.Bucket,
		Key:           &key,
		Body:          bytes.NewReader(body),
		ContentLength: aws.Int64(int64(len(body))),
		StorageClass:  types.StorageClass(r.c.cfg.StorageClass),
	}

	switch r.s.choice.sum {
	case remote.ChecksumCRC32C:
		in.ChecksumCRC32C = aws.String(base64.StdEncoding.EncodeToString(sum))
	case remote.ChecksumMD5:
		in.ContentMD5 = aws.String(base64.StdEncoding.EncodeToString(sum))
	}

	_, err := r.c.api.PutObject(ctx, in)

	return err
}

// rawGet is a get of key, the range rg ("" for the whole object), as one SDK
// call on the client the store is built on, its body read to the end.
func (r *benchRig) rawGet(ctx context.Context, key, rg string) error {
	in := &s3.GetObjectInput{Bucket: &r.c.cfg.Bucket, Key: &key}
	if rg != "" {
		in.Range = &rg
	}

	out, err := r.c.api.GetObject(ctx, in)
	if err != nil {
		return err
	}

	_, err = io.Copy(io.Discard, out.Body)
	if cerr := out.Body.Close(); err == nil {
		err = cerr
	}

	return err
}

// storeGet is the store's get of name in range rg, its body read to the end
// and closed.
func (r *benchRig) storeGet(ctx context.Context, name remote.Name, rg remote.Range) error {
	rc, _, err := r.s.Get(ctx, name, rg)
	if err != nil {
		return err
	}

	_, err = io.Copy(io.Discard, rc)
	if cerr := rc.Close(); err == nil {
		err = cerr
	}

	return err
}

// run runs b.N ops across workers goroutines, each taking the next op until
// b.N are taken, and fails the benchmark on the first op that fails, naming
// the benchmark and the worker. It reports the requests each op sent, and
// returns them in all.
func (r *benchRig) run(b *testing.B, workers int, op func(ctx context.Context, worker int) error) int64 {
	b.Helper()
	b.ReportAllocs()

	before := r.req.n.Load()
	var next atomic.Int64
	g, ctx := errgroup.WithContext(b.Context())

	b.ResetTimer()

	for w := range workers {
		g.Go(func() error {
			for next.Add(1) <= int64(b.N) {
				if err := op(ctx, w); err != nil {
					return fmt.Errorf("%s, worker %d: %w", b.Name(), w, err)
				}
			}

			return nil
		})
	}

	err := g.Wait()
	b.StopTimer()

	if err != nil {
		b.Fatal(err)
	}

	sent := r.req.n.Load() - before
	b.ReportMetric(float64(sent)/float64(b.N), "requests/op")

	return sent
}

// The impls a data-path benchmark runs beside each other: the store's call,
// and the same request as one raw SDK call. benchstat -col /impl reads a
// row's gap from one run.
var impls = []string{"store", "raw"}

// A put of one full block at 1 to 16 workers, each worker putting a block of
// its own, beside the same puts as raw SDK calls: the curve the pool-sizing
// tool reads.
func BenchmarkPut(b *testing.B) {
	r := newBenchRig(b, benchLimit, 0)

	body := randomBytes(benchBlock)
	sum := r.sum(body)

	for _, workers := range []int{1, 2, 4, 8, 16} {
		for _, impl := range impls {
			b.Run(fmt.Sprintf("block=%s/workers=%d/impl=%s", sizeName(benchBlock), workers, impl), func(b *testing.B) {
				b.SetBytes(benchBlock)
				r.run(b, workers, func(ctx context.Context, w int) error {
					name := remote.Name{0: byte(w)}
					if impl == "raw" {
						return r.rawPut(ctx, r.s.blockKey(name), body, sum)
					}

					return r.s.Put(ctx, name, bytes.NewReader(body), benchBlock, sum)
				})
			})
		}
	}
}

// A ranged get of one chunk, 4 KiB to 1 MiB, from the middle of a full block,
// beside the same range as a raw SDK call, with p50 and p99 latency; and a
// whole-block get beside a raw one. Each ranged get of the store sends exactly
// one request, or the benchmark fails.
func BenchmarkGet(b *testing.B) {
	r := newBenchRig(b, benchLimit, 0)

	body := randomBytes(benchBlock)
	name := remote.Name{}
	if err := r.s.Put(b.Context(), name, bytes.NewReader(body), benchBlock, r.sum(body)); err != nil {
		b.Fatalf("putting the block the gets read: %v", err)
	}
	key := r.s.blockKey(name)

	for _, chunk := range []int{4 << 10, 64 << 10, 1 << 20} {
		rg := remote.Range{Off: benchBlock / 2, Len: int64(chunk)}

		for _, impl := range impls {
			b.Run(fmt.Sprintf("block=%s/chunk=%s/workers=1/impl=%s", sizeName(benchBlock), sizeName(chunk), impl), func(b *testing.B) {
				b.SetBytes(int64(chunk))

				lat := make([]time.Duration, b.N)
				var i atomic.Int64

				sent := r.run(b, 1, func(ctx context.Context, _ int) error {
					start := time.Now()
					defer func() { lat[i.Add(1)-1] = time.Since(start) }()

					if impl == "raw" {
						return r.rawGet(ctx, key, fmt.Sprintf("bytes=%d-%d", rg.Off, rg.Off+rg.Len-1))
					}

					return r.storeGet(ctx, name, rg)
				})

				// A get cannot return its chunk without a request, so b.N
				// requests in all is exactly one each.
				if impl == "store" && sent != int64(b.N) {
					b.Fatalf("%d ranged gets of %s sent %d requests, want %d: one per chunk", b.N, sizeName(chunk), sent, b.N)
				}

				slices.Sort(lat)
				b.ReportMetric(float64(lat[len(lat)/2].Nanoseconds()), "p50-ns")
				b.ReportMetric(float64(lat[len(lat)*99/100].Nanoseconds()), "p99-ns")
			})
		}
	}

	for _, impl := range impls {
		b.Run(fmt.Sprintf("block=%s/chunk=whole/workers=1/impl=%s", sizeName(benchBlock), impl), func(b *testing.B) {
			b.SetBytes(benchBlock)
			r.run(b, 1, func(ctx context.Context, _ int) error {
				if impl == "raw" {
					return r.rawGet(ctx, key, "")
				}

				return r.storeGet(ctx, name, remote.Range{})
			})
		})
	}
}

// The health probe of each direction, with the requests each sent;
// TestHealthProbesTheHealthObject asserts the count.
func BenchmarkHealth(b *testing.B) {
	r := newBenchRig(b, benchLimit, 0)

	for _, d := range []struct {
		name string
		dir  remote.Direction
	}{{"put", remote.DirPut}, {"get", remote.DirGet}} {
		b.Run(fmt.Sprintf("block=%s/dir=%s", sizeName(len(healthBody)), d.name), func(b *testing.B) {
			r.run(b, 1, func(ctx context.Context, _ int) error { return r.s.Health(ctx, d.dir) })
		})
	}
}

// listBlocks is how many blocks the listing benchmark lists.
const listBlocks = 100_000

// A listing of 100,000 blocks in pages of the caller's n, 1,000 and 500, one
// page an op, with the requests each page sent; TestListWalksResumably
// asserts the count. Before the timed pages, one walk of the whole listing fails the
// benchmark when the store holds more than the page it returned, and reports
// the peak it held.
func BenchmarkList(b *testing.B) {
	r := newBenchRig(b, benchLimit, 0)
	// Once a run, whatever -count: Go runs a parent's body once and repeats only its sub-benchmarks.
	r.seed(b, listBlocks)

	for _, n := range []int{1000, 500} {
		var (
			peak   uint64 // the walk's, once per page size
			walked bool
		)

		b.Run(fmt.Sprintf("block=0B/blocks=%d/n=%d", listBlocks, n), func(b *testing.B) {
			if !walked {
				peak, walked = r.heldPeak(b, n), true
			}

			cur := remote.Cursor("")
			r.run(b, 1, func(ctx context.Context, _ int) error {
				_, next, done, err := r.s.List(ctx, cur, n)
				if cur = next; done {
					cur = ""
				}

				return err
			})
			b.ReportMetric(float64(peak), "peak-B")
		})
	}
}

// seed puts count empty blocks under the store's namespace through the
// target's admin client, outside the client under test, so neither the
// seeding nor its connections reach what the listing measures.
func (r *benchRig) seed(b *testing.B, count int) {
	b.Helper()

	// The admin client's own transport keeps two idle connections, so 32
	// workers on it would reopen one per put; the seeding's keeps all 32, and
	// retries, since what it seeds is not under test.
	const seeders = 32
	tr := r.tg.Transport.Clone()
	tr.MaxIdleConnsPerHost = seeders
	defer tr.CloseIdleConnections()
	seeding := func(o *s3.Options) {
		o.HTTPClient = &http.Client{Transport: tr}
		o.Retryer = retry.NewStandard()
	}

	var next atomic.Int64
	g, ctx := errgroup.WithContext(b.Context())

	for w := range seeders {
		g.Go(func() error {
			for i := next.Add(1) - 1; i < int64(count); i = next.Add(1) - 1 {
				var n remote.Name
				binary.BigEndian.PutUint64(n[:], uint64(i))

				if _, err := r.tg.Admin.PutObject(ctx, &s3.PutObjectInput{
					Bucket: &r.c.cfg.Bucket, Key: aws.String(r.s.blockKey(n)), Body: bytes.NewReader(nil),
				}, seeding); err != nil {
					return fmt.Errorf("seeding put of block %d, worker %d: %w", i, w, err)
				}
			}

			return nil
		})
	}

	if err := g.Wait(); err != nil {
		b.Fatalf("seeding %d blocks: %v", count, err)
	}
}

// heldPeak walks the whole listing in pages of n and, at each page, while the
// caller still holds it, collects the heap and reads what is live past the
// walk's start. More than one page of n entries plus half a page fails the
// benchmark: the store holds no page but the one it returned, and a second
// page held exceeds the bound by half a page. It returns the peak. The heap is
// read after a collection, since a peak HeapAlloc without one counts garbage
// not yet swept and moves with the collector's timing.
func (r *benchRig) heldPeak(b *testing.B, n int) uint64 {
	b.Helper()

	ctx := b.Context()
	page := uint64(n) * uint64(unsafe.Sizeof(remote.Info{}))
	bound := page + page/2

	// One page first, as a raw SDK call on the store's client, so the
	// connection and its buffers, which the walk reuses, are in the baseline,
	// and nothing the store could keep from a page of its own is.
	blocks := r.s.prefix + "blocks/"
	if _, err := r.c.api.ListObjectsV2(ctx, &s3.ListObjectsV2Input{
		Bucket: &r.c.cfg.Bucket, Prefix: &blocks, MaxKeys: aws.Int32(int32(n)), EncodingType: types.EncodingTypeUrl,
	}); err != nil {
		b.Fatalf("raw list: %v", err)
	}
	base := liveHeap()

	var peak uint64

	cur := remote.Cursor("")
	for pages := 1; ; pages++ {
		p, next, done, err := r.s.List(ctx, cur, n)
		if err != nil {
			b.Fatalf("list of page %d: %v", pages, err)
		}

		live := liveHeap()
		held := live - min(base, live)
		runtime.KeepAlive(p)

		peak = max(peak, held)
		if held > bound {
			b.Fatalf("page %d of a listing in pages of %d: %d bytes live past the walk's start, want at most %d, one page of %d entries (%d bytes) and half a page: the store holds more than the page it returned",
				pages, n, held, bound, n, page)
		}

		if done {
			if want := (listBlocks + n - 1) / n; pages != want {
				b.Fatalf("the walk in pages of %d ended after %d pages, want %d", n, pages, want)
			}

			return peak
		}

		cur = next
	}
}

// liveHeap is the heap live after two collections. A sync.Pool keeps what it
// holds through one, so after a single collection the buffers net/http and the
// SDK pool still count, and how many there are moves from page to page. The
// connection's TLS read buffer counts either way and can grow by 22 KiB in one
// step: look there first when a walk goes over its limit.
func liveHeap() uint64 {
	runtime.GC()
	runtime.GC()

	var m runtime.MemStats
	runtime.ReadMemStats(&m)

	return m.HeapAlloc
}
