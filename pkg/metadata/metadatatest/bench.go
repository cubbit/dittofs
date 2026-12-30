package metadatatest

import (
	"context"
	"encoding/binary"
	"fmt"
	"github.com/google/uuid"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv"
)

// Bench runs the store's benchmarks against KVs from open: the namespace
// targets of RFC 7 §12.4, the offload commit of RFC 6 §11.3, and
// Existence.Versions over a whole file as its refs grow. Each reports
// p50 and p99 latency, since the targets are percentiles, and the records an
// operation writes or reads, since the shape that matters is a cost that does
// not grow with the directory or the file, except Versions', which reads the
// whole file and so must grow only linearly.
//
// Directory and file sizes default to 10² and 10⁴. KVSTORE_BENCH_SIZES takes
// a comma-separated list instead, such as 100,10000,1000000; the larger ones
// take minutes to fill, one create per entry.
func Bench(b *testing.B, open Opener) {
	sizes := benchSizes()
	for _, n := range sizes {
		b.Run(fmt.Sprintf("Lookup/entries=%d", n), func(b *testing.B) { benchLookup(b, open, n) })
	}
	for _, n := range sizes {
		b.Run(fmt.Sprintf("Create/entries=%d", n), func(b *testing.B) { benchCreate(b, open, n) })
	}
	b.Run("CreateOneDirectory/clients=64", func(b *testing.B) { benchParallelCreate(b, open, 1) })
	b.Run("CreateManyDirectories/clients=64", func(b *testing.B) { benchParallelCreate(b, open, 64) })
	for _, n := range sizes {
		b.Run(fmt.Sprintf("ListPage/entries=%d", n), func(b *testing.B) { benchList(b, open, n) })
		b.Run(fmt.Sprintf("ListPagePlus/entries=%d", n), func(b *testing.B) { benchListPlus(b, open, n) })
	}
	b.Run("Getattr", func(b *testing.B) { benchGetattr(b, open) })
	for _, depth := range []int{1, 64} {
		b.Run(fmt.Sprintf("Resolve/depth=%d", depth), func(b *testing.B) { benchResolve(b, open, depth) })
	}
	for _, n := range sizes {
		b.Run(fmt.Sprintf("Rename/entries=%d", n), func(b *testing.B) { benchRename(b, open, n) })
	}
	for _, n := range sizes {
		b.Run(fmt.Sprintf("OffloadCommit/refs=%d", n), func(b *testing.B) { benchOffload(b, open, n) })
	}
	for _, n := range sizes {
		b.Run(fmt.Sprintf("Versions/refs=%d", n), func(b *testing.B) { benchVersions(b, open, n) })
	}
}

func benchSizes() []int {
	env := os.Getenv("KVSTORE_BENCH_SIZES")
	if env == "" {
		return []int{100, 10_000}
	}
	var out []int
	for _, f := range strings.Split(env, ",") {
		if n, err := strconv.Atoi(strings.TrimSpace(f)); err == nil && n > 0 {
			out = append(out, n)
		}
	}
	return out
}

// bfs is one share with an administrator, for benchmarks.
type bfs struct {
	s     *metadata.Store
	c     *kv.Counting
	share entity.Share
	admin entity.Identity
	root  entity.Handle
	per   int // the chunks of each block a benchmark commits
}

func newBenchFS(b *testing.B, open Opener) *bfs {
	b.Helper()
	c := &kv.Counting{KV: open(b)}
	ctx := context.Background()
	if err := metadata.Init(ctx, c, uuid.New()); err != nil {
		b.Fatal(err)
	}
	s, err := metadata.Open(ctx, c)
	if err != nil {
		b.Fatal(err)
	}
	cp := s.ControlPlane()
	sh := entity.Share{ID: entity.NewShareID(), Name: "bench", Path: "/bench", Root: entity.NewFileID()}
	admin := entity.User{Principal: entity.NewUser(), Name: "admin"}
	for _, err := range []error{
		errOf(CreateShare(ctx, cp, sh)), errOf(cp.PutUser(ctx, admin, 0, entity.Alloc{})),
		errOf(cp.SetGrant(ctx, entity.ShareGrant{Share: sh.ID, Principal: admin.Principal, Access: entity.AccessAdmin}, 0)),
	} {
		if err != nil {
			b.Fatal(err)
		}
	}
	id := entity.Identity{Principal: admin.Principal, Privileged: true}
	root, _, err := s.Files().Root(ctx, id, sh.ID)
	if err != nil {
		b.Fatal(err)
	}
	// A block's chunks, each a new ref replacing at most one existing ref,
	// fit the commit's K with the block and the file's own keys.
	bud := s.Content().Budget()
	per := min(benchMaxPer, (bud.K-bud.Block-bud.File)/(bud.NewRef+bud.Replaced))
	return &bfs{s: s, c: c, share: sh, admin: id, root: root, per: per}
}

func (f *bfs) mkdir(b *testing.B, parent entity.Handle, name string) entity.Handle {
	h, _, err := f.s.Namespace().Create(context.Background(), f.admin, parent, []byte(name), metadata.NewFile{Type: entity.Directory, Mode: 0o777})
	if err != nil {
		b.Fatal(err)
	}
	return h
}

// fill creates n regular files in dir, named f0 … f(n-1).
func (f *bfs) fill(b *testing.B, dir entity.Handle, n int) []entity.Handle {
	ctx := context.Background()
	hs := make([]entity.Handle, n)
	for i := range n {
		h, _, err := f.s.Namespace().Create(ctx, f.admin, dir, []byte("f"+strconv.Itoa(i)), metadata.NewFile{Type: entity.Regular, Mode: 0o644})
		if err != nil {
			b.Fatal(err)
		}
		hs[i] = h
	}
	return hs
}

// latencies records one duration per operation and reports p50 and p99.
type latencies []time.Duration

func (l latencies) report(b *testing.B) {
	if len(l) == 0 {
		return
	}
	s := slices.Clone(l)
	slices.Sort(s)
	q := func(p float64) float64 { return float64(s[int(p*float64(len(s)-1))].Microseconds()) }
	b.ReportMetric(q(0.50), "p50-µs")
	b.ReportMetric(q(0.99), "p99-µs")
}

func timed(l *latencies, fn func()) {
	start := time.Now()
	fn()
	*l = append(*l, time.Since(start))
}

// perOp reports what the timed operations read and wrote, per operation.
func perOp(b *testing.B, c kv.Counts, n int) {
	if n == 0 {
		return
	}
	b.ReportMetric(float64(c.Gets+c.Befores+c.Scanned)/float64(n), "reads/op")
	b.ReportMetric(float64(c.Sets+c.Deletes)/float64(n), "writes/op")
}

func benchLookup(b *testing.B, open Opener, n int) {
	f := newBenchFS(b, open)
	dir := f.mkdir(b, f.root, "d")
	f.fill(b, dir, n)
	ctx := context.Background()
	var l latencies
	f.c.Take()
	b.ResetTimer()
	for i := range b.N {
		timed(&l, func() {
			if _, _, err := f.s.Namespace().Lookup(ctx, f.admin, dir, []byte("f"+strconv.Itoa(i%n))); err != nil {
				b.Fatal(err)
			}
		})
	}
	b.StopTimer()
	l.report(b)
	perOp(b, f.c.Take(), b.N)
}

func benchCreate(b *testing.B, open Opener, n int) {
	f := newBenchFS(b, open)
	dir := f.mkdir(b, f.root, "d")
	f.fill(b, dir, n)
	ctx := context.Background()
	var l latencies
	f.c.Take()
	b.ResetTimer()
	for i := range b.N {
		timed(&l, func() {
			if _, _, err := f.s.Namespace().Create(ctx, f.admin, dir, []byte("new"+strconv.Itoa(i)), metadata.NewFile{Type: entity.Regular, Mode: 0o644}); err != nil {
				b.Fatal(err)
			}
		})
	}
	b.StopTimer()
	l.report(b)
	perOp(b, f.c.Take(), b.N)
}

// benchParallelCreate runs 64 clients creating at once, into one directory or
// one directory each. Creates in one directory share a guard and do not
// serialise, so the two should be within 20% of each other (RFC 7 §12.2).
func benchParallelCreate(b *testing.B, open Opener, dirs int) {
	f := newBenchFS(b, open)
	ds := make([]entity.Handle, dirs)
	for i := range ds {
		ds[i] = f.mkdir(b, f.root, "d"+strconv.Itoa(i))
	}
	ctx := context.Background()
	var next atomic.Int64
	b.ResetTimer()
	start := time.Now()
	var wg sync.WaitGroup
	for c := range 64 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			dir := ds[c%dirs]
			for {
				i := next.Add(1)
				if i > int64(b.N) {
					return
				}
				if _, _, err := f.s.Namespace().Create(ctx, f.admin, dir, []byte(fmt.Sprintf("c%d-%d", c, i)), metadata.NewFile{Type: entity.Regular, Mode: 0o644}); err != nil {
					b.Error(err)
					return
				}
			}
		}()
	}
	wg.Wait()
	b.StopTimer()
	b.ReportMetric(float64(b.N)/time.Since(start).Seconds(), "creates/s")
}

func benchList(b *testing.B, open Opener, n int) { benchListing(b, open, n, false) }

// benchListPlus lists with each child's File, as READDIRPLUS does.
func benchListPlus(b *testing.B, open Opener, n int) { benchListing(b, open, n, true) }

func benchListing(b *testing.B, open Opener, n int, plus bool) {
	f := newBenchFS(b, open)
	dir := f.mkdir(b, f.root, "d")
	f.fill(b, dir, n)
	ctx := context.Background()
	var l latencies
	b.ResetTimer()
	for range b.N {
		timed(&l, func() {
			got := 0
			list := f.s.Namespace().Entries
			if plus {
				list = f.s.Namespace().EntriesPlus
			}
			for _, err := range list(ctx, f.admin, dir, 0) {
				if err != nil {
					b.Fatal(err)
				}
				if got++; got == 1000 {
					break
				}
			}
		})
	}
	b.StopTimer()
	l.report(b)
}

func benchGetattr(b *testing.B, open Opener) {
	f := newBenchFS(b, open)
	h := f.fill(b, f.root, 1)[0]
	ctx := context.Background()
	var l latencies
	f.c.Take()
	b.ResetTimer()
	for range b.N {
		timed(&l, func() {
			if _, err := f.s.Files().Get(ctx, f.admin, h); err != nil {
				b.Fatal(err)
			}
		})
	}
	b.StopTimer()
	l.report(b)
	perOp(b, f.c.Take(), b.N)
}

// benchResolve resolves a handle at a path depth: the cost must not depend
// on it, since a handle names a file and never a path.
func benchResolve(b *testing.B, open Opener, depth int) {
	f := newBenchFS(b, open)
	dir := f.root
	for i := range depth {
		dir = f.mkdir(b, dir, "d"+strconv.Itoa(i))
	}
	h := f.fill(b, dir, 1)[0]
	ctx := context.Background()
	var l latencies
	f.c.Take()
	b.ResetTimer()
	for range b.N {
		timed(&l, func() {
			if _, err := f.s.Files().Resolve(ctx, f.share.ID, h); err != nil {
				b.Fatal(err)
			}
		})
	}
	b.StopTimer()
	l.report(b)
	perOp(b, f.c.Take(), b.N)
}

// benchRename moves one file back and forth between two directories of n
// entries each.
func benchRename(b *testing.B, open Opener, n int) {
	f := newBenchFS(b, open)
	a, c := f.mkdir(b, f.root, "a"), f.mkdir(b, f.root, "c")
	f.fill(b, a, n)
	f.fill(b, c, n)
	if _, _, err := f.s.Namespace().Create(context.Background(), f.admin, a, []byte("mover"), metadata.NewFile{Type: entity.Regular, Mode: 0o644}); err != nil {
		b.Fatal(err)
	}
	ctx := context.Background()
	var l latencies
	b.ResetTimer()
	for i := range b.N {
		from, to := a, c
		if i%2 == 1 {
			from, to = c, a
		}
		timed(&l, func() {
			if _, err := f.s.Namespace().Rename(ctx, f.admin, from, []byte("mover"), to, []byte("mover"), nil); err != nil {
				b.Fatal(err)
			}
		})
	}
	b.StopTimer()
	l.report(b)
}

const (
	benchMaxPer = 64      // the most chunks of each block a benchmark commits
	benchMiB    = 1 << 20 // each chunk's bytes
	// seqAt is where a benchmark block's name or chunk hash carries its
	// sequence: its low 8 bytes, a big-endian uint64.
	seqAt = len(entity.BlockName{}) - 8
)

// commitBlock commits block seq of f.per chunks into file, its refs from
// base at version v, and fails unless the commit applied them.
func (f *bfs) commitBlock(b *testing.B, nsID entity.NamespaceID, file entity.FileID, seq uint64, base int64, v entity.JournalVersion) {
	ctx := context.Background()
	var name entity.BlockName
	binary.BigEndian.PutUint64(name[seqAt:], seq)
	chunks := make([]metadata.ChunkAt, f.per)
	refs := make([]entity.ChunkRef, f.per)
	for i := range f.per {
		var hash entity.ChunkHash
		binary.BigEndian.PutUint64(hash[seqAt:], seq*uint64(f.per)+uint64(i))
		chunks[i] = metadata.ChunkAt{Hash: hash, Position: int64(i) * benchMiB, Length: benchMiB}
		refs[i] = entity.ChunkRef{Offset: base + int64(i)*benchMiB, Length: benchMiB, Chunk: hash, Oldest: v, Newest: v}
	}
	if err := f.s.Content().Intend(ctx, nsID, name, metadata.Intent{Domain: metadata.DomainShard}); err != nil {
		b.Fatal(err)
	}
	res, err := f.s.Content().Commit(ctx, metadata.BlockCommit{Namespace: nsID, Name: name, Size: int64(f.per) * benchMiB, Chunks: chunks,
		Files: []metadata.FileCommit{{Share: f.share.ID, File: file, Refs: refs}}})
	if err != nil {
		b.Fatal(err)
	}
	if len(res.Files[file]) == 0 {
		b.Fatalf("commit of block %d applied nothing to its file", seq)
	}
}

// benchOffload commits blocks of f.per chunks into a file that already
// holds n refs, each block replacing f.per of them: the records a commit writes
// must stay constant as the file grows (RFC 6 §11.3).
func benchOffload(b *testing.B, open Opener, n int) {
	f := newBenchFS(b, open)
	h := f.fill(b, f.root, 1)[0]
	_, file, _ := h.Parse()
	nsID := shareNamespace(b, f.s, f.share.ID)
	seq := uint64(0)
	commit := func(round uint64, base int64) {
		seq++
		f.commitBlock(b, nsID, file, seq, base, entity.VersionOf(round+1))
	}
	for i := 0; i < n; i += f.per {
		commit(0, int64(i)*benchMiB)
	}
	var l latencies
	f.c.Take()
	b.ResetTimer()
	round := uint64(0)
	for i := range b.N {
		base := int64((i*f.per)%max(n, f.per)) * benchMiB
		round++
		timed(&l, func() { commit(round, base) })
	}
	b.StopTimer()
	l.report(b)
	perOp(b, f.c.Take(), b.N)
	b.ReportMetric(float64(f.per), "chunks/block")
}

// benchVersions times Existence.Versions over the whole of a file of n
// one-MiB refs, rounded up to whole blocks. Versions reads every record over
// the range, so its cost grows with n by design; the bench is there to show
// it grows linearly, not quadratically.
func benchVersions(b *testing.B, open Opener, n int) {
	f := newBenchFS(b, open)
	h := f.fill(b, f.root, 1)[0]
	_, file, _ := h.Parse()
	ctx := context.Background()
	nsID := shareNamespace(b, f.s, f.share.ID)
	blocks := (n + f.per - 1) / f.per
	size := int64(blocks*f.per) * benchMiB
	v := entity.VersionOf(1)
	failed, err := f.s.Existence().Commit(ctx, []metadata.PendingExistence{{Share: f.share.ID, File: file,
		Ops: []metadata.PendingOp{{Kind: metadata.OpWrite, Version: v, Extent: entity.ExtentOf(0, size)}}}}, nil)
	if err == nil {
		err = failed[file]
	}
	if err != nil {
		b.Fatal(err)
	}
	for i := range blocks {
		f.commitBlock(b, nsID, file, uint64(i)+1, int64(i*f.per)*benchMiB, v)
	}
	var l latencies
	f.c.Take()
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		timed(&l, func() {
			if _, _, _, err := f.s.Existence().Versions(ctx, f.share.ID, file, 0, size); err != nil {
				b.Fatal(err)
			}
		})
	}
	b.StopTimer()
	l.report(b)
	perOp(b, f.c.Take(), b.N)
	b.ReportMetric(float64(f.per), "chunks/block")
}
