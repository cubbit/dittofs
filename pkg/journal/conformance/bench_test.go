//go:build journal_conformance && journal_bench

package conformance

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/journal/journaltest"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/benchdir"
)

// The benchmarks of the journal's write and read paths, run on a real
// filesystem in real time. Most J1 rows have a raw twin that writes the same
// bytes through os with the same block size, writers and sync pattern, since
// a row means something only as a fraction of its twin; the mixed-durability,
// over-capacity, sync-bound and idle-seal rows are judged on their own, with
// no twin and no target. Each iteration is one burst or one fixed hold, so
// -benchtime=1x -count=10 hands benchstat its samples.

// benchDirEnv names a directory on the device under test. Without it the
// benchmarks skip, and the suite's own guard fails the cell.
const benchDirEnv = "DITTOFS_BENCH_DIR"

// benchScaleEnv picks the sizes of every body: unset or "full" is the full
// sizes, "small" the few-minute ones of the nightly data run. One set of
// bodies runs at either, so the two never drift apart.
const benchScaleEnv = "DITTOFS_BENCH_SCALE"

// jbScale is the sizes one run of the bodies uses.
type jbScale struct {
	// burstStreamed and burstSynced are the bytes of a burst over all writers.
	// A burst with a sync after each write is smaller, since its cost is the
	// sync's, not the bytes'.
	burstStreamed, burstSynced int64
	// mixedStream is the streaming file of the mixed case.
	mixedStream int64
	// largeStream is the bytes of the large sequential row: over several
	// segment caps at the full sizes, so the journal rolls mid-file.
	largeStream int64
	// lookups is how many point lookups one iteration of J3 times, and
	// extents the sizes of the index it looks in: one point per decade of
	// RFC 1's 10^3 to 10^6 at the full sizes, so the growth between them is
	// measured, not just the endpoints' ratio; the small sizes keep the
	// first two decades alone.
	lookups int
	extents []int
	// warmBytes is the file J3's warm read reads, a block at a time.
	warmBytes int64
	// blocks are the block sizes of J1's rows, and scalingBlock the block of
	// J2 and its twin.
	blocks       []string
	scalingBlock int
}

var (
	jbFull = jbScale{
		// ponytail: the full streamed burst is half a segment, so a first iteration
		// on the one stream never rolls and no write waits on a spare; a run of more
		// than one iteration (-benchtime=Nx) rolls and the wait's spin shows in
		// allocs/op. Upgrade to a wait for the pool before each roll when a run needs
		// more than one iteration per journal. The streamed burst alone: the mixed
		// row's 256 MiB stream fills a whole segment, so its first iteration rolls
		// beside the small writer, as RFC 1 §9.6's J1 sizing has it.
		burstStreamed: 128 << 20, burstSynced: 16 << 20, mixedStream: 256 << 20,
		lookups: 100_000, extents: []int{1_000, 10_000, 100_000, 1_000_000}, warmBytes: 64 << 20,
		blocks: []string{"4k", "64k", "256k", "1m"}, scalingBlock: 1 << 20,
		largeStream: 30 << 30,
	}
	// jbSmall keeps every row and its twin, at blocks of 4 to 64 KiB.
	jbSmall = jbScale{
		burstStreamed: 8 << 20, burstSynced: 1 << 20, mixedStream: 8 << 20,
		lookups: 10_000, extents: []int{1_000, 10_000}, warmBytes: 8 << 20,
		blocks: []string{"4k", "64k"}, scalingBlock: 64 << 10,
		largeStream: 512 << 20,
	}
)

// jbSizes reads the knob and fails b on a value it doesn't know, so a typo
// never runs a size nobody asked for.
func jbSizes(b *testing.B) jbScale {
	b.Helper()

	switch v := os.Getenv(benchScaleEnv); v {
	case "", "full":
		return jbFull
	case "small":
		return jbSmall
	default:
		b.Fatalf("bench: %s=%q, want full or small", benchScaleEnv, v)
		return jbScale{}
	}
}

// benchLargeEnv names the bytes of the large sequential row, overriding the
// scale's own size for a bigger customer-shaped file: "30g", "100g", or a
// bare byte count. Unset is the scale's own largeStream.
const benchLargeEnv = "JOURNAL_BENCH_LARGE_BYTES"

// jbLargeStream is the bytes of the large sequential row. The value must be a
// multiple of 1 MiB, the row's largest block, so its span divides whole.
func jbLargeStream(b *testing.B) int64 {
	b.Helper()

	raw, ok := os.LookupEnv(benchLargeEnv)
	if !ok {
		return jbSizes(b).largeStream
	}
	// A one-letter binary suffix; "30g" over "32212254720".
	unit := int64(1)
	num := raw
	for _, suf := range []struct {
		s string
		u int64
	}{{"g", 1 << 30}, {"m", 1 << 20}, {"k", 1 << 10}} {
		if len(num) > 0 && strings.EqualFold(num[len(num)-1:], suf.s) {
			unit, num = suf.u, num[:len(num)-1]
			break
		}
	}
	n, err := strconv.ParseInt(num, 10, 64)
	if err != nil || n <= 0 || n > math.MaxInt64/unit || n*unit%(1<<20) != 0 {
		b.Fatalf("bench: %s=%q, want bytes in 1 MiB steps, like 30g", benchLargeEnv, raw)
		return 0
	}
	return n * unit
}

const jbWriters = 16

var jbInstall = journal.InstallationID{'j', 'b', 'e', 'n', 'c', 'h'}

// jbBase is a fresh directory under the device's, removed when b ends. It
// fails the benchmark on a RAM-backed filesystem and skips without the
// variable.
func jbBase(b *testing.B) string {
	b.Helper()

	root := os.Getenv(benchDirEnv)
	if root == "" {
		b.Skipf("set %s to a directory on the device under test", benchDirEnv)
	}
	if err := benchdir.Refusal(root); err != nil {
		b.Fatalf("bench: %s: %v", benchDirEnv, err)
	}
	// Runs against one bench root must be serialised (the run lock does this
	// where one is taken): the sweep would take a concurrent run's own
	// directory with the stale ones.
	if err := benchdir.SweepStaleOnce(root); err != nil {
		b.Fatalf("bench: sweep stale %s* directories under %s: %v", benchdir.StalePrefix, benchDirEnv, err)
	}
	jbPrintBox(b, root)

	dir, err := os.MkdirTemp(root, "journal-bench-")
	if err != nil {
		b.Fatalf("bench: directory under %s: %v", benchDirEnv, err)
	}
	b.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

var (
	jbBoxMu   sync.Mutex
	jbBoxDone bool
)

// jbPrintBox prints, before the first result line, what each result is
// recorded with, as key: value lines benchstat reads as configuration.
func jbPrintBox(b *testing.B, dir string) {
	b.Helper()
	jbBoxMu.Lock()
	defer jbBoxMu.Unlock()

	// A failed read leaves the box unprinted, so a later benchmark tries
	// again rather than running without its lines.
	if jbBoxDone {
		return
	}
	// Validate every knob before anything prints: a Fatalf after the box
	// lines would leave jbBoxDone false, so each later row would repeat the
	// half box and fail the same way.
	large := jbLargeStream(b)
	box, err := benchdir.Describe(dir)
	if err != nil {
		b.Fatalf("bench: %v", err)
	}
	box.Print(os.Stdout)
	fmt.Printf("bench-dir: %s\n", dir)
	fmt.Printf("sync-bound: %v\n", journal.SyncBound)
	fmt.Printf("segment-cap-bytes: %d\n", journaltest.SegmentCap)
	fmt.Printf("large-stream-bytes: %d\n", large)
	fmt.Printf("writers: %d\n", jbWriters)
	fmt.Printf("scale: %s\n", cmp.Or(os.Getenv(benchScaleEnv), "full"))
	jbBoxDone = true
}

// jbClock is the wall clock the journal runs on.
type jbClock struct{ origin time.Time }

func (jbClock) Now() time.Time           { return time.Now() }
func (c jbClock) Elapsed() time.Duration { return time.Since(c.origin) }
func (jbClock) After(d time.Duration) <-chan struct{} {
	ch := make(chan struct{})
	time.AfterFunc(d, func() { close(ch) })
	return ch
}

// jbOpen builds a journal with streams append streams in a fresh directory,
// waits for its spare pool to go idle and returns the journal, the share's
// handle and the spare pool's wait, which the large-file row's retry needs to
// tell a slow pool from one that stopped; Open hands it out through
// WithSparesReady. The journal is the caller's to close — the handle's own
// Close leaves it open, as the journal's Close does the handle — and dir is
// the journal's own directory, the name a reopen takes.
func jbOpen(b *testing.B, streams int) (string, *journal.Journal, *journal.Handle, journaltest.SparesWait) {
	b.Helper()
	return jbOpenCap(b, streams, journaltest.SegmentCap)
}

// jbOpenCap is jbOpen with a segment cap override for a row that varies
// segment or stream counts without writing whole default-sized segments.
func jbOpenCap(b *testing.B, streams int, segCap int64) (string, *journal.Journal, *journal.Handle, journaltest.SparesWait) {
	b.Helper()
	return jbOpenWith(b, streams, segCap, 0)
}

// jbOpenVersion is jbOpen under journal format version version; zero keeps
// the journal's default first version, for rows recorded before format 3.
func jbOpenVersion(b *testing.B, streams int, version uint16) (string, *journal.Journal, *journal.Handle, journaltest.SparesWait) {
	b.Helper()
	return jbOpenWith(b, streams, journaltest.SegmentCap, version)
}

// jbOpenWith is jbOpen under a segment cap override and a journal format
// version; a zero version keeps the journal's default first version. Extra
// options, such as a tracer, follow the ones every row takes.
func jbOpenWith(b *testing.B, streams int, segCap int64, version uint16, extra ...journal.Option) (string, *journal.Journal, *journal.Handle, journaltest.SparesWait) {
	b.Helper()

	settings := journal.Settings{Streams: streams}
	journaltest.SetSegmentCap(&settings, segCap)
	if version != 0 {
		extra = append([]journal.Option{journal.WithFormatVersion(version)}, extra...)
	}
	return jbOpenSettings(b, settings, extra...)
}

// jbOpenSettings opens a journal from settings in a fresh directory under
// the bench root, applies extra options after the ones every row takes, sets
// the version limit, waits for its spare pool to go idle and returns the
// directory, journal, share handle and pool wait. A journal with a capacity
// maximum settles by its own wait.
func jbOpenSettings(b *testing.B, settings journal.Settings, extra ...journal.Option) (string, *journal.Journal, *journal.Handle, journaltest.SparesWait) {
	b.Helper()

	dir := filepath.Join(jbBase(b), "journal")
	if err := os.Mkdir(dir, 0o700); err != nil {
		b.Fatalf("bench: journal directory: %v", err)
	}
	streams := settings.Streams
	segCap := journal.SegmentCapOf(settings)
	var pool journaltest.SparesWait
	opts := []journal.Option{
		journal.WithClock(jbClock{origin: time.Now()}),
		journal.WithSettings(settings),
		journaltest.WithSparesReady(&pool),
	}
	opts = append(opts, extra...)
	ctx := b.Context()
	id, err := journal.Init(ctx, dir, jbInstall, opts...)
	if err != nil {
		b.Fatalf("bench: journal init: %v", err)
	}
	j, err := journal.Open(ctx, dir, journal.Version{}, id, nil, opts...)
	if err != nil {
		b.Fatalf("bench: journal open: %v", err)
	}
	b.Cleanup(func() { _ = j.Close() })

	// The journal issues no version before its first limit.
	if err := j.SetVersionLimit(journal.Version{Counter: 1 << 62}); err != nil {
		b.Fatalf("bench: version limit: %v", err)
	}

	// Open returns while the pool is still making its spares, and a write
	// that rolls first is refused: poll the real condition, the content
	// spares and the repack reserve ready, so no pool work competes with the
	// timed region. Stats names no ready headroom spare, but the pool makes
	// the headroom's before either of the others, and a fresh journal's
	// footprint is its spares alone: the content target's one per stream and
	// the pool's one opening spare, which the first stream's first segment
	// takes, the headroom's one per stream and the reserve's one at the
	// default settings. A capped journal may never hold that footprint, so
	// there one wait of the pool to its own target is all the readiness the
	// cage rows can ask: their own refusals are part of the shape.
	if settings.MaxBytes <= 0 {
		deadline := time.Now().Add(30 * time.Minute)
		want := int64(2*streams+2) * segCap
		for {
			st := j.Stats()
			if st.Spares >= streams+1 && st.RepackReserveBytes >= segCap && st.UsedBytes >= want {
				break
			}
			if time.Now().After(deadline) {
				b.Fatalf("bench: the pool made %d of %d spares and reserve %d of %d bytes, footprint %d of %d",
					st.Spares, streams+1, st.RepackReserveBytes, segCap, st.UsedBytes, want)
			}
			time.Sleep(time.Millisecond)
		}
	} else {
		if wait := pool.WaitSpares(b.Context()); wait != nil {
			b.Logf("bench: the capped pool's wait ended: %v", wait)
		}
		// Log the starting footprint: a journal-limit refusal is judged from
		// where the pool held the journal before the row's load.
		st := j.Stats()
		b.Logf("bench: the cage holds %d of %d bytes, %d spares, reserve %d", st.UsedBytes, st.MaxBytes, st.Spares, st.RepackReserveBytes)
	}
	jbWaitPoolIdle(b, pool)

	h, err := j.Share(journaltest.Tag(0), 0, journal.Version{})
	if err != nil {
		b.Fatalf("bench: share: %v", err)
	}
	b.Cleanup(func() { _ = h.Close() })
	return dir, j, h, pool
}

// jbOpenSink opens a journal with a segment cap override and an optional
// capacity maximum (zero leaves it uncapped), returning its directory, the
// journal and the benchmark sink.
func jbOpenSink(b *testing.B, streams int, segCap, maxBytes int64) (dir string, j *journal.Journal, sink jbJournal) {
	b.Helper()

	settings := journal.Settings{Streams: streams, MaxBytes: maxBytes}
	journaltest.SetSegmentCap(&settings, segCap)
	dir, j, h, pool := jbOpenSettings(b, settings)
	return dir, j, jbJournal{b: b, h: h, pool: pool, refused: new(atomic.Int64)}
}

// jbSink is where a burst's writes go: the journal, or a file of the raw twin.
type jbSink interface {
	// write puts p at off of writer w's file and returns how long the call took.
	write(w int, off int64, p []byte) (time.Duration, error)
	// sync makes writer w's file durable.
	sync(w int) error
}

type jbJournal struct {
	b    *testing.B
	h    *journal.Handle
	pool journaltest.SparesWait
	// files names writer w's file; nil is the jbFiles table.
	files []journal.FileID
	// refused counts the writes the journal refused for want of a spare,
	// each retried; nil counts nothing.
	refused *atomic.Int64
}

// jbMaxWriters is the most writers or files any row runs on one journal at
// once: J2's widest scaling row.
const jbMaxWriters = 64

// jbFiles holds writer w's ID, computed once before any timer. A row's nil
// files must not pay journaltest.File per timed write or sync: it formats a
// string on every call, a cost the raw twin — whose files are opened once —
// never pays, so the row's journal side carried it. A row wider than the
// table fails on its index, loudly, rather than carrying the cost again.
var jbFiles = func() []journal.FileID {
	f := make([]journal.FileID, jbMaxWriters)
	for w := range f {
		f[w] = journaltest.File(w)
	}
	return f
}()

func (s jbJournal) file(w int) journal.FileID {
	if s.files != nil {
		return s.files[w]
	}
	return jbFiles[w]
}

// jbJournalOpen builds the journal sink, handle and pool wait together.
func jbJournalOpen(b *testing.B, streams int) jbJournal {
	_, _, h, pool := jbOpen(b, streams)
	return jbJournal{b: b, h: h, pool: pool, refused: new(atomic.Int64)}
}

// jbWarmFile is the file the warm-up writes: no writer's, at any row's count.
var jbWarmFile = journaltest.File(1 << 30)

// jbWaitPoolIdle waits out the spare pool's background writes — the
// conditioning behind the refill and any queued or outliving make — which
// WaitSpares can answer before and which would otherwise land in the timed
// burst. The wait is bounded because a conditioning that fails never lets the
// pool idle.
func jbWaitPoolIdle(b *testing.B, pool journaltest.SparesWait) {
	b.Helper()
	idle, cancel := context.WithTimeout(b.Context(), jbPoolIdleBackstop)
	defer cancel()
	if err := pool.WaitIdle(idle); err != nil {
		b.Fatalf("bench: the pool's background writes: %v", err)
	}
}

// jbJournalJ1 opens J1's one-stream journal for spec. The shared opener has
// waited out the journal's stock spares and conditioning. A sync row's stream
// is warmed before the timer: one write and Sync of a file no writer uses
// takes the stream's first segment, and the pool's refill and conditioning
// behind that take are waited out, so the burst times steady-state Syncs, as
// its raw twin does, rather than a fresh stream's spare refusals and pool
// writes. A streamed row keeps its first take inside the burst, as first
// recorded; the 128 MiB burst carries it.
func jbJournalJ1(b *testing.B, spec jbSpec) jbJournal {
	b.Helper()

	s := jbJournalOpen(b, 1)
	if !spec.syncEach {
		return s
	}
	warm := s
	warm.files = []journal.FileID{jbWarmFile}
	if _, err := warm.write(0, 0, make([]byte, 4<<10)); err != nil {
		b.Fatalf("bench: warm the stream: %v", err)
	}
	if err := warm.sync(0); err != nil {
		b.Fatalf("bench: sync the warm-up: %v", err)
	}
	if err := s.pool.WaitSpares(b.Context()); err != nil {
		b.Fatalf("bench: the pool's refill behind the warm-up: %v", err)
	}
	jbWaitPoolIdle(b, s.pool)
	return s
}

// jbProbeOff is where the placed rows' untimed probe record sits in each file:
// far past any burst's span, so no timed write overlaps it. Each placed file's
// size becomes 1 TiB + 4 KiB, which nothing in the burst reads.
const jbProbeOff = 1 << 40

// jbJournalOver opens a journal of streams streams whose writers' files are
// placed by journaltest.FilesOver, writer w on stream w%streams, so the
// writers land on every stream evenly rather than wherever File(w)'s hash
// puts them. Before the timer it writes one probe record per file and syncs
// that file alone: each stream takes its first segment and the pool then
// refills and conditions behind the takes, so none of that lands in the timed
// burst, and the one mark each file's sync returns names the stream the
// journal put it on, which fails the row when the placement did not hold.
func jbJournalOver(b *testing.B, streams, writers int) jbJournal {
	b.Helper()

	s := jbJournalOpen(b, streams)
	s.files = journaltest.FilesOver(writers, streams)
	p := make([]byte, 4<<10)
	for w := range writers {
		if _, err := s.write(w, jbProbeOff, p); err != nil {
			b.Fatalf("bench: probe writer %d's file: %v", w, err)
		}
		marks, err := s.h.Sync(b.Context(), s.files[w])
		if err != nil {
			b.Fatalf("bench: sync writer %d's probe: %v", w, err)
		}
		if len(marks) != 1 || int(marks[0].Stream) != w%streams {
			b.Fatalf("bench: writer %d's file landed on the streams of marks %+v, want stream %d of %d", w, marks, w%streams, streams)
		}
	}
	if err := s.pool.WaitSpares(b.Context()); err != nil {
		b.Fatalf("bench: the pool's refill behind the first takes: %v", err)
	}
	jbWaitPoolIdle(b, s.pool)
	return s
}

// jbSpareWait bounds one write's whole wait for a spare: a full-size spare
// is a 256 MiB zero-fill and a directory sync, so even a slow device answers
// well inside it, and a pool whose pass never settles — the wait parks until
// the pool stops — hits the deadline instead of outlasting the run. One
// generous backstop, per the contributor rules.
const jbSpareWait = 5 * time.Minute

// jbPoolIdleBackstop bounds the wait for the pool's background writes: a
// conditioning that fails never lets the pool idle, so one generous deadline
// fails the row instead of hanging it.
const jbPoolIdleBackstop = 30 * time.Minute

// jbSpareGrants caps the loop a nil settle could spin: WaitSpares answers
// nil when every class holds its goal, which does not promise the next roll
// lands, so a healthy sustained stream reaches nil-and-refused a few times,
// but one that is refused again a whole jbSpareGrants settles running has
// failed on its own terms.
const jbSpareGrants = 8

// jbRetrySpareSustained retries an op refused for want of a spare, blocking
// on the pool's own word between attempts instead of spinning: WaitSpares
// settles nil once the targets are made, and ends the wait — and here the
// row — with the pool's refusal once it settled short, so a slow pool is
// waited out and one that stopped says so, in its own error. A second settle
// short in a row answers the first's retry, as the fixture's own RetrySpare
// has it: the pass that settled short may have made the one spare the call
// needed. It also returns how long it parked in WaitSpares and how many
// times: the wait a refused roll costs, timed where it is spent rather than
// inferred from the whole call's latency.
func jbRetrySpareSustained(ctx context.Context, pool journaltest.SparesWait, op func() error) (parked time.Duration, waits int64, err error) {
	// The context b.Context hands in carries no deadline; the row's own
	// generous one bounds even a park without a settle.
	ctx, cancel := context.WithTimeout(ctx, jbSpareWait)
	defer cancel()

	short, granted := 0, 0
	for {
		err = op()
		var ns *journal.NoSpaceError
		if !errors.As(err, &ns) || ns.Limit != journal.LimitSpare {
			return parked, waits, err
		}
		start := time.Now()
		wait := pool.WaitSpares(ctx)
		parked += time.Since(start)
		waits++
		var refused *journal.NoSpaceError
		if wait == nil {
			short = 0
			if granted++; granted == jbSpareGrants {
				return parked, waits, fmt.Errorf("the pool settled at its targets %d times in a row and still refused: %w", jbSpareGrants, err)
			}
			continue
		}
		granted = 0
		if errors.As(wait, &refused) && refused.Limit == journal.LimitSpare {
			if short++; short == 2 {
				return parked, waits, fmt.Errorf("the pool settled short twice in a row; the spare never came: %w (pool: %v)", err, wait)
			}
			continue
		}
		return parked, waits, fmt.Errorf("the spare pool's wait ended: %w (last refusal: %v)", wait, err)
	}
}

// jbWriteWait writes p at off, waiting on the pool's settle for a spare the
// engine refuses retry-later; the row waits in the client's place.
func jbWriteWait(ctx context.Context, pool journaltest.SparesWait, h *journal.Handle, id journal.FileID, off int64, p []byte) (parked time.Duration, waits int64, err error) {
	_, err = h.WriteAt(ctx, id, off, p, 0)
	if err == nil {
		return 0, 0, nil
	}
	var ns *journal.NoSpaceError
	if !errors.As(err, &ns) || ns.Limit != journal.LimitSpare {
		return 0, 0, err
	}
	return jbRetrySpareSustained(ctx, pool, func() error {
		_, err := h.WriteAt(ctx, id, off, p, 0)
		return err
	})
}

// writeAll puts p at off of writer w's file and reports what the roll-free rows
// cannot see: the last attempt alone (took, comparable with p99-write-µs, sync
// and the pool's wait excluded), the whole call from first attempt to success
// (waited — the latency whose refusals RFC 1 §9.6's method asks timed in), and
// the time and count of the pool waits between attempts (parked, waits). Each
// attempt refused for want of a spare is counted where write counts it, in
// s.refused. Only the last attempt is timed as took: a refusal, refused at
// once, is the pool's wait, not the write's, and waited is the wait's own
// measure.
func (s jbJournal) writeAll(w int, off int64, p []byte) (took, waited, parked time.Duration, waits int64, err error) {
	start := time.Now()
	parked, waits, err = jbRetrySpareSustained(s.b.Context(), s.pool, func() error {
		attempt := time.Now()
		_, e := s.h.WriteAt(s.b.Context(), s.file(w), off, p, 0)
		took = time.Since(attempt)
		if e != nil && s.refused != nil {
			var ns *journal.NoSpaceError
			if errors.As(e, &ns) && ns.Limit == journal.LimitSpare {
				s.refused.Add(1)
			}
		}
		return e
	})
	return took, time.Since(start), parked, waits, err
}

func (s jbJournal) write(w int, off int64, p []byte) (took time.Duration, err error) {
	err = journaltest.RetrySpare(func() error {
		start := time.Now()
		_, err := s.h.WriteAt(s.b.Context(), s.file(w), off, p, 0)
		took = time.Since(start)
		// ns is declared on an error alone, so a successful write allocates
		// nothing for the count.
		if err != nil && s.refused != nil {
			var ns *journal.NoSpaceError
			if errors.As(err, &ns) && ns.Limit == journal.LimitSpare {
				s.refused.Add(1)
			}
		}
		return err
	})
	return took, err
}

// spareRefusals is how many writes the journal has refused for want of a
// spare so far.
func (s jbJournal) spareRefusals() int64 {
	if s.refused == nil {
		return 0
	}
	return s.refused.Load()
}

func (s jbJournal) waitPoolIdle() { jbWaitPoolIdle(s.b, s.pool) }

func (s jbJournal) sync(w int) error {
	_, err := s.h.Sync(s.b.Context(), s.file(w))
	return err
}

// jbRaw writes straight through os, one file per writer.
type jbRaw struct{ files []*os.File }

func jbOpenRaw(b *testing.B, writers int) jbRaw {
	b.Helper()

	dir := jbBase(b)
	r := jbRaw{}
	for w := range writers {
		f, err := os.Create(filepath.Join(dir, fmt.Sprintf("raw-%d", w)))
		if err != nil {
			b.Fatalf("bench: raw file %d: %v", w, err)
		}
		b.Cleanup(func() { _ = f.Close() })
		r.files = append(r.files, f)
	}
	return r
}

func (r jbRaw) write(w int, off int64, p []byte) (time.Duration, error) {
	start := time.Now()
	_, err := r.files[w].WriteAt(p, off)
	return time.Since(start), err
}

func (r jbRaw) sync(w int) error { return jbFlush(r.files[w]) }

// prepare gives every file its full span, zero-filled and synced, as the
// journal's segments are preallocated, so a timed write overwrites blocks the
// file already owns instead of extending it.
func (r jbRaw) prepare(span int64) error {
	zero := make([]byte, 1<<20)
	for _, f := range r.files {
		for off := int64(0); off < span; off += int64(len(zero)) {
			n := min(int64(len(zero)), span-off)
			if _, err := f.WriteAt(zero[:n], off); err != nil {
				return err
			}
		}
		if err := f.Sync(); err != nil {
			return err
		}
	}
	return nil
}

// jbSpec is one burst: writers each write span bytes in blocks of block, in
// order or at random aligned offsets within the span, syncing after every
// write, or once at the end of the writer's run. An overwrite burst rewrites
// the span a create pass has already written, so its first-write cost (the
// index insertion and extent creation) is the other rows' and its own is
// the update over live extents. Its rows hold their steady state at the
// harnesses' one iteration per count: the journal only appends, so every
// iteration puts another span on the stream, and in the nosync pattern a
// later iteration rewrites the first's extents while they are still
// unsynced — nothing in a bench ever drains them, only offload, release
// and repack do, and none of the three runs here.
type jbSpec struct {
	writers  int
	block    int
	span     int64 // bytes each writer writes
	random   bool
	syncEach bool
	syncEnd  bool
	// overwrite: the burst rewrites the span block for block, base never
	// advancing, its random draws with replacement — any block, many
	// times — where the create rows walk a permutation; a create pass
	// writes and syncs each writer's span once untimed first. The raw twins
	// of the overwrite rows take this too: their seed pass rewrites an
	// already prepared, synced file, redundant but harmless, so one burst
	// body serves journal and raw alike and the twin writes the same span
	// and the same draw pattern as the row it twins.
	overwrite bool
}

// jbParallel runs fn on n goroutines and fails b on the first error.
func jbParallel(b *testing.B, n int, fn func(w int) error) {
	b.Helper()

	errs := make([]error, n)
	var wg sync.WaitGroup
	for w := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[w] = fn(w)
		}()
	}
	wg.Wait()
	for w, err := range errs {
		if err != nil {
			b.Fatalf("bench: writer %d: %v", w, err)
		}
	}
}

// jbBurst runs b.N bursts of spec through sink and reports the bytes written,
// and the p99 of one write call, sync and the timer's own work excluded: the
// durations are collected into slices made before the timer starts and
// sorted after it stops. A sync-per-write pattern also reports the p99 of the
// completion latency — the write call through the return of the Sync that
// follows it — beside the write p99, which is the submission latency; the raw
// twins report both the same way. Over the journal it also reports the writes
// refused for want of a spare inside the timed bursts, per iteration.
func jbBurst(b *testing.B, sink jbSink, spec jbSpec) {
	b.Helper()
	b.ReportAllocs()

	ops := int(spec.span) / spec.block
	if ops == 0 {
		b.Fatalf("bench: span %d is below one %d-byte block", spec.span, spec.block)
	}
	took := make([][]time.Duration, spec.writers)
	var complete [][]time.Duration
	if spec.syncEach {
		complete = make([][]time.Duration, spec.writers)
	}
	for w := range took {
		took[w] = make([]time.Duration, 0, ops*b.N)
		if spec.syncEach {
			complete[w] = make([]time.Duration, 0, ops*b.N)
		}
	}
	b.SetBytes(spec.span * int64(spec.writers))

	// Each writer's block and random source are made before the timer and
	// reseeded per iteration, so nothing is allocated in the timed loop.
	bufs := make([][]byte, spec.writers)
	pcgs := make([]*rand.PCG, spec.writers)
	rngs := make([]*rand.Rand, spec.writers)
	for w := range bufs {
		bufs[w] = make([]byte, spec.block)
		pcgs[w] = rand.NewPCG(0, uint64(w))
		rngs[w] = rand.New(pcgs[w])
	}

	// A raw file is grown to the span of every iteration — an overwrite
	// burst never leaves the first span, so one span's prepare is enough
	// for it.
	prepped := spec.span * int64(b.N)
	if spec.overwrite {
		prepped = spec.span
	}
	if p, ok := sink.(interface{ prepare(span int64) error }); ok {
		if err := p.prepare(prepped); err != nil {
			b.Fatalf("bench: prepare the raw files: %v", err)
		}
	}

	// The create rows' random offsets are a per-writer permutation, each
	// block exactly once — a create row must create, so with-replacement
	// draws are the overwrite rows' alone — shuffled before the timer and
	// reused every iteration, so nothing is allocated in the timed loop.
	perms := make([][]int, spec.writers)
	if spec.random && !spec.overwrite {
		for w := range perms {
			perm := make([]int, ops)
			for i := range perm {
				perm[i] = i
			}
			rngs[w].Shuffle(len(perm), func(i, j int) { perm[i], perm[j] = perm[j], perm[i] })
			perms[w] = perm
		}
	}
	// The create pass of an overwrite burst — the journal's rows and their raw
	// twins both, see jbSpec.overwrite: every writer's span written once and
	// synced, untimed, over the journal's fresh files — its extents live and
	// durable, its index built — or a raw twin's prepared file, which the pass
	// merely rewrites. The sync keeps the timed pass a
	// steady-state rewrite over durable extents, and in the sync pattern keeps
	// the first timed sync from also having to make the create pass's writes
	// durable.
	if spec.overwrite {
		for w := range spec.writers {
			for i := range ops {
				if _, err := sink.write(w, int64(i*spec.block), bufs[w]); err != nil {
					b.Fatalf("bench: seed writer %d's span: %v", w, err)
				}
			}
			if err := sink.sync(w); err != nil {
				b.Fatalf("bench: seed writer %d's file durable: %v", w, err)
			}
		}
	}

	counted, overJournal := sink.(interface{ spareRefusals() int64 })
	var refusedBefore int64
	if overJournal {
		refusedBefore = counted.spareRefusals()
	}
	if w, ok := sink.(interface{ waitPoolIdle() }); ok {
		w.waitPoolIdle()
	}

	b.ResetTimer()
	for iter := range b.N {
		base := int64(iter) * spec.span
		if spec.overwrite {
			// The pass rewrites what the create pass wrote.
			base = 0
		}
		jbParallel(b, spec.writers, func(w int) error {
			p, rng, perm := bufs[w], rngs[w], perms[w]
			pcgs[w].Seed(uint64(iter), uint64(w))
			for i := range ops {
				off := base + int64(i*spec.block)
				if spec.random {
					// With replacement — any block, many times — for the
					// overwrite rows; the create rows walk their permutation
					// and never hit a block twice.
					if spec.overwrite {
						off = base + int64(rng.IntN(ops)*spec.block)
					} else {
						off = base + int64(perm[i]*spec.block)
					}
				}
				d, err := sink.write(w, off, p)
				if err != nil {
					return err
				}
				took[w] = append(took[w], d)
				if spec.syncEach {
					syncStart := time.Now()
					if err := sink.sync(w); err != nil {
						return err
					}
					complete[w] = append(complete[w], d+time.Since(syncStart))
				}
			}
			if spec.syncEnd {
				return sink.sync(w)
			}
			return nil
		})
	}
	b.StopTimer()

	jbReportP99(b, took, "p99-write-µs")
	if spec.syncEach {
		jbReportP99(b, complete, "p99-complete-µs")
	}
	if overJournal {
		b.ReportMetric(float64(counted.spareRefusals()-refusedBefore)/float64(b.N), "spare-refusals/iter")
	}
}

// jbReportP99 reports the 99th percentile of every duration of all as unit.
func jbReportP99(b *testing.B, all [][]time.Duration, unit string) {
	b.Helper()

	flat := slices.Concat(all...)
	if len(flat) == 0 {
		return
	}
	slices.Sort(flat)
	b.ReportMetric(float64(jbPercentile(flat, 99))/float64(time.Microsecond), unit)
}

// jbReportP50P99 reports the 50th and 99th percentiles of every duration of
// all as p50-<unit> and p99-<unit>.
func jbReportP50P99(b *testing.B, all [][]time.Duration, unit string) {
	b.Helper()

	flat := slices.Concat(all...)
	if len(flat) == 0 {
		return
	}
	slices.Sort(flat)
	b.ReportMetric(float64(jbPercentile(flat, 50))/float64(time.Microsecond), "p50-"+unit)
	b.ReportMetric(float64(jbPercentile(flat, 99))/float64(time.Microsecond), "p99-"+unit)
}

// jbPercentile returns the p-th percentile of sorted, its rank rounded up so a
// percentile of few samples never underflows below the first.
func jbPercentile(sorted []time.Duration, p int) time.Duration {
	rank := (p*len(sorted) + 99) / 100
	return sorted[max(rank, 1)-1]
}

var jbBlocks = []struct {
	name  string
	bytes int
}{{"4k", 4 << 10}, {"64k", 64 << 10}, {"256k", 256 << 10}, {"1m", 1 << 20}}

// jbForEachMode runs body once per block size and sync pattern, as a
// sub-benchmark of b, the patterns being the rows J1's setup names.
func jbForEachMode(b *testing.B, patterns []string, body func(b *testing.B, spec jbSpec)) {
	sc := jbSizes(b)
	for _, blk := range jbBlocks {
		if !slices.Contains(sc.blocks, blk.name) {
			continue
		}
		for _, pat := range patterns {
			b.Run(blk.name+"-"+pat, func(b *testing.B) {
				spec := jbSpec{writers: jbWriters, block: blk.bytes, span: sc.burstStreamed / jbWriters}
				if pat == "sync" {
					spec.syncEach = true
					spec.span = sc.burstSynced / jbWriters
				}
				body(b, spec)
			})
		}
	}
}

var jbPatterns = []string{"nosync", "sync"}

// J1: the write path, 16 writers on the one append stream; the sequential rows
// at more streams follow.
func BenchmarkJ1_WriteSequential(b *testing.B) {
	jbForEachMode(b, jbPatterns, func(b *testing.B, spec jbSpec) {
		jbBurst(b, jbJournalJ1(b, spec), spec)
	})
}

// J1's sequential rows across stream counts: the same bursts on a journal of
// 1, 4 or 16 streams, the writers placed evenly over every stream and each
// stream's first segment taken before the timer (jbJournalOver). A stream
// appends to one segment file, so the count is how many files the writers
// share: 16, 4 or 1 writers per file. WriteSequential's streamed rows above
// stay the one stream as first recorded, its first take and the refill behind
// it inside the timed burst (its sync rows warm first, jbJournalJ1); Streams1
// is that row with both moved out, so the three counts differ in the count
// alone. The twins are RawSequentialOneFile for one stream and RawSequential,
// a file per writer, for 4 and 16.
func jbWriteSequentialOver(b *testing.B, streams int) {
	jbForEachMode(b, jbPatterns, func(b *testing.B, spec jbSpec) {
		jbBurst(b, jbJournalOver(b, streams, spec.writers), spec)
	})
}

func BenchmarkJ1_WriteSequentialStreams1(b *testing.B)  { jbWriteSequentialOver(b, 1) }
func BenchmarkJ1_WriteSequentialStreams4(b *testing.B)  { jbWriteSequentialOver(b, 4) }
func BenchmarkJ1_WriteSequentialStreams16(b *testing.B) { jbWriteSequentialOver(b, 16) }

func BenchmarkJ1_WriteRandom(b *testing.B) {
	jbForEachMode(b, jbPatterns, func(b *testing.B, spec jbSpec) {
		spec.random = true
		jbBurst(b, jbJournalJ1(b, spec), spec)
	})
}

// J1's random rows across stream counts: the same collision-free placement
// and per-writer permutations as the sequential stream rows, with writers
// spread evenly over 1, 4 or 16 streams. RawRandomOneFile twins the one-stream
// rows and RawRandom twins the 4- and 16-stream rows.
func jbWriteRandomOver(b *testing.B, streams int) {
	jbForEachMode(b, jbPatterns, func(b *testing.B, spec jbSpec) {
		spec.random = true
		jbBurst(b, jbJournalOver(b, streams, spec.writers), spec)
	})
}

func BenchmarkJ1_WriteRandomStreams1(b *testing.B)  { jbWriteRandomOver(b, 1) }
func BenchmarkJ1_WriteRandomStreams4(b *testing.B)  { jbWriteRandomOver(b, 4) }
func BenchmarkJ1_WriteRandomStreams16(b *testing.B) { jbWriteRandomOver(b, 16) }

// jbOverwrite is one overwrite row's spec from the create spec jbForEachMode
// hands it — the one place the halving and the rewrite flags are set, so the
// row and its raw twin can never drift apart in span: the journal only
// appends, so the create pass and the rewrite each put the span on the one
// stream, and create plus rewrite plus record headers must stay inside one
// segment — the row times an overwrite, not a roll. The synced burst is
// 16 MiB or 1 MiB, far below one segment already, and at the small sizes
// halving its span would take it below one block, so only the streamed span
// halves.
func jbOverwrite(spec jbSpec, random bool) jbSpec {
	if !spec.syncEach {
		spec.span /= 2
	}
	spec.overwrite = true
	spec.random = random
	return spec
}

// J1's overwrite rows, the "create and overwrite reported apart" of RFC 1
// §9.6's method: the same blocks and sync patterns as the sequential and
// random rows, over extents the untimed create pass has written, so the
// rewrite's cost — the index updated in place, the prior version superseded —
// is measured apart from the first write's. They twin themselves in
// RawOverwrite below, at the same halved span and, for the random rows, the
// same with-replacement draws. The sequential sync rows could twin
// RawSequential's, which write a prepared file in order — the same bytes —
// so RawOverwriteSequential below runs the streamed pattern alone, where the
// span halves and the like-for-like footing needs it; the sequential
// overwrite sync rows read against RawSequential's same-named ones.
func BenchmarkJ1_OverwriteSequential(b *testing.B) {
	jbForEachMode(b, jbPatterns, func(b *testing.B, spec jbSpec) {
		jbBurst(b, jbJournalJ1(b, spec), jbOverwrite(spec, false))
	})
}

func BenchmarkJ1_OverwriteRandom(b *testing.B) {
	jbForEachMode(b, jbPatterns, func(b *testing.B, spec jbSpec) {
		jbBurst(b, jbJournalJ1(b, spec), jbOverwrite(spec, true))
	})
}

// J1's overwrite rows at the default 16 streams: the same halved streamed
// span, rewrite flags and raw twins as the one-stream overwrite rows, with
// writers placed one per stream. The 16-file raw twins RawOverwriteSequential
// and RawOverwriteRandom match this stream count; the sequential sync rows
// read against RawSequential as the one-stream rows do.
func jbOverwriteStreams16(b *testing.B, random bool) {
	jbForEachMode(b, jbPatterns, func(b *testing.B, spec jbSpec) {
		jbBurst(b, jbJournalOver(b, jbWriters, spec.writers), jbOverwrite(spec, random))
	})
}

func BenchmarkJ1_OverwriteSequentialStreams16(b *testing.B) { jbOverwriteStreams16(b, false) }
func BenchmarkJ1_OverwriteRandomStreams16(b *testing.B)     { jbOverwriteStreams16(b, true) }

// J1's WriteAt p99 at one writer per stream: a single writer on one stream
// and the default sixteen writers on sixteen streams, over every block size
// without a sync after each write. The call is timed apart from any Sync. A
// platform file that takes a vectored write sends a content record's header,
// payload and padding with one write and copies no payload, so the figure is
// copy-excluded there; a platform without one copies the payload inside
// WriteAt. The 16-writer rows read beside RawWriteAtP99's same names; the
// one-writer rows likewise have a one-file raw twin.
func BenchmarkJ1_WriteAtP99(b *testing.B) {
	jbWriteAtP99(b, func(b *testing.B, streams, writers int) jbSink {
		return jbJournalOver(b, streams, writers)
	})
}

// jbWriteAtP99 runs the WriteAt p99 blocks and writer counts through open,
// which builds the sink of a row's streams and writers.
func jbWriteAtP99(b *testing.B, open func(b *testing.B, streams, writers int) jbSink) {
	sc := jbSizes(b)
	for _, blk := range jbBlocks {
		if !slices.Contains(sc.blocks, blk.name) {
			continue
		}
		for _, cfg := range []struct {
			name             string
			writers, streams int
		}{{"w1-s1", 1, 1}, {"w16-s16", jbWriters, jbWriters}} {
			b.Run(blk.name+"/"+cfg.name, func(b *testing.B) {
				spec := jbSpec{writers: cfg.writers, block: blk.bytes, span: sc.burstStreamed / int64(cfg.writers)}
				jbBurst(b, open(b, cfg.streams, cfg.writers), spec)
			})
		}
	}
}

// BenchmarkRawOverwriteSequential twins the sequential overwrite row's
// streamed sub-row (the synced span never halves and its offsets are in
// order, so RawSequential's sync rows are the same figure), and
// BenchmarkRawOverwriteRandom the random rows: the same halved span and
// with-replacement draws, so RFC 1 §9.6 holds — a row is read as a fraction
// of a raw run with the same block size, queue depth and sync pattern. A raw
// file is prepared zero-filled and synced, so the seed pass is a redundant
// rewrite, kept so one burst body serves the row and its twin.
func BenchmarkRawOverwriteSequential(b *testing.B) {
	jbForEachMode(b, []string{"nosync"}, func(b *testing.B, spec jbSpec) {
		jbBurst(b, jbOpenRaw(b, spec.writers), jbOverwrite(spec, false))
	})
}

func BenchmarkRawOverwriteRandom(b *testing.B) {
	jbForEachMode(b, jbPatterns, func(b *testing.B, spec jbSpec) {
		jbBurst(b, jbOpenRaw(b, spec.writers), jbOverwrite(spec, true))
	})
}

// J1's mixed case: one writer syncing every 4 KiB beside one stream writing a
// file in 1 MiB blocks (256 MiB at the full sizes, as RFC 1 §9.6's J1 sets
// it), synced at its end, on the one stream. The stream's payload alone fills
// one segment, so at the full sizes the stream rolls mid-run beside the small
// writer and the roll's seal sync lands inside the small writer's window —
// the RFC's own sizing, reported as it happens. The
// metric is the p50 and p99 of the small writer's write and sync together.
// BenchmarkJ1_MixedDurabilityRates is the same mix with the stream paced at set
// rates.
func BenchmarkJ1_MixedDurability(b *testing.B) {
	b.ReportAllocs()

	sink := jbJournalOpen(b, 1)
	stream := jbSizes(b).mixedStream
	b.SetBytes(stream)

	var small []time.Duration
	b.ResetTimer()
	for iter := range b.N {
		var done atomic.Bool
		var mine []time.Duration
		jbParallel(b, 2, func(w int) error {
			if w == 0 {
				defer done.Store(true)
				p := make([]byte, jbMixedStreamBlock)
				for off := int64(0); off < stream; off += int64(len(p)) {
					if _, err := sink.write(0, int64(iter)*stream+off, p); err != nil {
						return err
					}
				}
				return sink.sync(0)
			}
			var err error
			mine, err = jbMixedSmall(sink, int64(iter)*jbMixedIterBase, &done)
			return err
		})
		small = append(small, mine...)
	}
	b.StopTimer()

	jbReportP50P99(b, [][]time.Duration{small}, "sync-write-µs")
}

const (
	jbMixedStreamBlock = 1 << 20
	jbMixedSmallBlock  = 4 << 10
	// jbMixedIterBase moves each iteration's file offsets a tibibyte apart so
	// iterations never share extents.
	jbMixedIterBase = int64(1) << 40
	// jbMixedRateHold is how long each paced mixed row holds its background
	// rate: long enough for several hundred small commits at 192 MB/s, short
	// enough for four rates in a few minutes.
	jbMixedRateHold = 6 * time.Second
)

// BenchmarkJ1_MixedDurabilityRates is J1's mixed case at set background rates:
// one small writer syncing every 4 KiB write beside one stream writing a file
// in 1 MiB blocks, on one stream, the stream paced at 0, 16, 64 and 192 MB/s.
// Each sub-benchmark holds jbMixedRateHold; a rate of 0 runs the small writer
// alone. Blocks start one rate interval apart; a write that overruns its slot
// moves the next block to the write's end, so a slow write delays the blocks
// after it rather than catching up in a burst, and a device slower than the
// rate writes fewer bytes. The MB/s column is the background rate the row
// reached. It reports the p50 and p99 of the small writer's write and sync
// together, `small-commits/iter` for the commits those cover, and
// `spare-refusals/iter` as the burst rows do; at 64 and 192 MB/s the stream
// rolls inside the hold. It has no raw twin and no target, and is judged on
// its own against the same box's earlier runs.
func BenchmarkJ1_MixedDurabilityRates(b *testing.B) {
	for _, mbps := range []int{0, 16, 64, 192} {
		b.Run(fmt.Sprintf("rate=%dMBps", mbps), func(b *testing.B) {
			jbMixedRate(b, mbps)
		})
	}
}

// jbMixedRate runs one paced mixed row on the warmed stream for jbMixedRateHold
// per iteration.
func jbMixedRate(b *testing.B, mbps int) {
	b.Helper()
	b.ReportAllocs()

	// The small writer syncs continuously, so warm the stream as the sync rows do.
	sink := jbJournalJ1(b, jbSpec{syncEach: true})
	refusedBefore := sink.spareRefusals()
	var small []time.Duration
	var streamed int64
	b.ResetTimer()
	for iter := range b.N {
		base := int64(iter) * jbMixedIterBase
		deadline := time.Now().Add(jbMixedRateHold)
		var done atomic.Bool
		var mine []time.Duration
		jbParallel(b, 2, func(w int) error {
			if w == 0 {
				written, err := jbPacedStream(sink, base, mbps, deadline)
				streamed += written
				done.Store(true)
				if err != nil {
					return err
				}
				return sink.sync(0)
			}
			var err error
			mine, err = jbMixedSmall(sink, base, &done)
			return err
		})
		small = append(small, mine...)
	}
	b.StopTimer()

	if len(small) == 0 {
		b.Fatal("bench: the small writer committed no write")
	}
	if mbps > 0 && streamed == 0 {
		b.Fatalf("bench: the %d MB/s background stream wrote no bytes", mbps)
	}
	b.SetBytes(streamed / int64(b.N))
	b.ReportMetric(float64(len(small))/float64(b.N), "small-commits/iter")
	b.ReportMetric(float64(sink.spareRefusals()-refusedBefore)/float64(b.N), "spare-refusals/iter")
	jbReportP50P99(b, [][]time.Duration{small}, "sync-write-µs")
}

// jbMixedSmall runs the small writer of J1's mixed rows: a 4 KiB write and a
// Sync, timed together, at increasing offsets from base until done is set.
func jbMixedSmall(sink jbJournal, base int64, done *atomic.Bool) ([]time.Duration, error) {
	p := make([]byte, jbMixedSmallBlock)
	var mine []time.Duration
	for off := int64(0); !done.Load(); off += int64(len(p)) {
		start := time.Now()
		if _, err := sink.write(1, base+off, p); err != nil {
			return mine, err
		}
		if err := sink.sync(1); err != nil {
			return mine, err
		}
		mine = append(mine, time.Since(start))
	}
	return mine, nil
}

// jbPacedStream writes 1 MiB blocks to writer 0 at mbps MB/s until deadline
// and returns the bytes it wrote. A rate of 0 writes nothing and waits out the
// deadline. Each block starts one rate interval after the previous block's
// slot; a write that overruns its slot moves the next block to the write's
// end, so a slow write delays the blocks after it rather than catching up in a
// burst.
func jbPacedStream(sink jbJournal, base int64, mbps int, deadline time.Time) (int64, error) {
	if mbps == 0 {
		jbWaitUntil(deadline)
		return 0, nil
	}
	p := make([]byte, jbMixedStreamBlock)
	interval := time.Duration(float64(len(p)) / (float64(mbps) * 1e6) * float64(time.Second))
	next := time.Now()
	var written int64
	for {
		if !next.Before(deadline) {
			jbWaitUntil(deadline)
			break
		}
		jbWaitUntil(next)
		if !time.Now().Before(deadline) {
			break
		}
		if _, err := sink.write(0, base+written, p); err != nil {
			return written, err
		}
		written += int64(len(p))
		next = next.Add(interval)
		if now := time.Now(); now.After(next) {
			next = now
		}
	}
	return written, nil
}

func jbWaitUntil(t time.Time) {
	if d := time.Until(t); d > 0 {
		time.Sleep(d) // bounded wait is the assertion: wall-clock pacing is the measurement
	}
}

// J1's large-file row: one writer streams jbLargeStream's bytes in the scale's
// J2 block, sequentially, and syncs once at the file's end — a customer-shaped
// write: one writer, a file tens of gigabytes long. It is the only row over more
// than a couple of segment caps, so the journal rolls and eats spares under a
// stream faster than the pool refills; the waiting is the measurement, not
// noise. p99-write-µs stays the other rows' last-attempt figure (comparable),
// p99-write-waited-µs is the whole call including every spare refusal's wait,
// and spare-refusals counts them. spare-wait-ms is the time parked in the
// pool's wait between a refusal and its retry, summed, and spare-waits the
// number of those waits, each per iteration: the refusals' cost measured where
// it is spent, which no percentile of the calls can show when a few hundred
// waits sit among tens of thousands of writes. The MB/s is the average over the whole
// stream, cache-absorbed start included; MB/s-after-cache is the payload over
// the stream's second half, from its first write through the final sync, once
// the device's write cache is full. The waited figure parks on
// WaitSpares, which returns once every class of spare holds its goal, not
// only the one segment the roll needed, so it over-counts the roll's own
// wait — the ceiling the seam itself sets.
func BenchmarkJ1_LargeSequential(b *testing.B) {
	jbLarge(b, jbJournalOpen(b, 1), jbSizes(b).scalingBlock, jbLargeStream(b))
}

// jbLarge streams span bytes in block through one writer over sink, synced once
// at the file's end, reporting MB/s, MB/s-after-cache and the p99 of one write
// call. Over the journal it also reports the whole call's p99 and the spare
// refusals, through jbJournal's writeAll; the raw twin reports only MB/s,
// MB/s-after-cache and p99-write-µs.
func jbLarge(b *testing.B, sink jbSink, block int, span int64) {
	b.Helper()
	b.ReportAllocs()

	ops := int(span) / block
	cut := ops / 2
	took := make([]time.Duration, 0, ops*b.N)
	waited := make([]time.Duration, 0, ops*b.N)
	var refusedBefore, waits int64
	var parked, tailDuration time.Duration
	all, overJournal := sink.(interface {
		writeAll(w int, off int64, p []byte) (time.Duration, time.Duration, time.Duration, int64, error)
		spareRefusals() int64
	})

	if p, ok := sink.(interface{ prepare(span int64) error }); ok {
		if err := p.prepare(span * int64(b.N)); err != nil {
			b.Fatalf("bench: prepare the raw files: %v", err)
		}
	}

	p := make([]byte, block)
	b.SetBytes(span)
	if overJournal {
		refusedBefore = all.spareRefusals()
	}
	b.ResetTimer()
	for iter := range b.N {
		base := int64(iter) * span
		var tailStart time.Time
		for i := range ops {
			if i == cut {
				tailStart = time.Now()
			}
			off := base + int64(i*block)
			if overJournal {
				last, whole, park, n, err := all.writeAll(0, off, p)
				if err != nil {
					b.Fatalf("bench: write at %d: %v", off, err)
				}
				took = append(took, last)
				waited = append(waited, whole)
				parked += park
				waits += n
			} else {
				d, err := sink.write(0, off, p)
				if err != nil {
					b.Fatalf("bench: write at %d: %v", off, err)
				}
				took = append(took, d)
			}
		}
		if err := sink.sync(0); err != nil {
			b.Fatalf("bench: sync the file's end: %v", err)
		}
		tailDuration += time.Since(tailStart)
	}
	b.StopTimer()

	tailBytes := int64(b.N) * int64(ops-cut) * int64(block)
	if tailBytes == 0 {
		b.Fatalf("bench: the after-cache tail measured no bytes")
	}
	b.ReportMetric(float64(tailBytes)/tailDuration.Seconds()/1e6, "MB/s-after-cache")
	jbReportP99(b, [][]time.Duration{took}, "p99-write-µs")
	if overJournal {
		jbReportP99(b, [][]time.Duration{waited}, "p99-write-waited-µs")
		b.ReportMetric(float64(all.spareRefusals()-refusedBefore)/float64(b.N), "spare-refusals/iter")
		b.ReportMetric(float64(parked.Microseconds())/1e3/float64(b.N), "spare-wait-ms/iter")
		b.ReportMetric(float64(waits)/float64(b.N), "spare-waits/iter")
	}
}

// J2: write scaling, the same bytes spread over n files written concurrently,
// each synced at its end, on the journal's default streams.
func jbScaling(b *testing.B, n int) {
	sc := jbSizes(b)
	jbBurst(b, jbJournalOpen(b, 16), jbSpec{
		writers: n, block: sc.scalingBlock, span: sc.burstStreamed / int64(n), syncEnd: true,
	})
}

func BenchmarkJ2_WriteScaling1(b *testing.B)  { jbScaling(b, 1) }
func BenchmarkJ2_WriteScaling4(b *testing.B)  { jbScaling(b, 4) }
func BenchmarkJ2_WriteScaling16(b *testing.B) { jbScaling(b, 16) }
func BenchmarkJ2_WriteScaling64(b *testing.B) { jbScaling(b, 64) }

// jbPointExtent is the size of one extent of the point-lookup index, and the
// stride between two, so no two extents merge.
const (
	jbPointExtent = 64
	jbPointStride = 128
)

// J3: a ReadAt of one 64-byte extent over an index of n extents, timed as a
// block of lookups since one is below the timer's resolution. It is an upper
// bound of the index's own lookup: it includes the pread of the extent's
// bytes from the segment and the copy into the caller's buffer, so the index
// lookup's target is judged on BenchmarkJ3_IndexPointLookup instead.
func jbPointLookup(b *testing.B, n int) {
	b.ReportAllocs()

	lookups := jbSizes(b).lookups
	sink := jbJournalOpen(b, 16)
	h := sink.h
	id := journaltest.File(0)
	p := make([]byte, jbPointExtent)
	for i := range n {
		if _, err := sink.write(0, int64(i)*jbPointStride, p); err != nil {
			b.Fatalf("bench: build the index, extent %d: %v", i, err)
		}
	}
	jbWaitPoolIdle(b, sink.pool)
	rng := rand.New(rand.NewPCG(1, 2))

	b.ResetTimer()
	var spent time.Duration
	for range b.N {
		start := time.Now()
		for range lookups {
			off := int64(rng.IntN(n)) * jbPointStride
			if _, missing, _, _, err := h.ReadAt(b.Context(), id, off, p); err != nil || len(missing) != 0 {
				b.Fatalf("bench: lookup at %d: missing %v, err %v", off, missing, err)
			}
		}
		spent += time.Since(start)
	}
	b.StopTimer()

	b.ReportMetric(float64(spent)/float64(b.N*lookups), "ns/lookup")
}

func BenchmarkJ3_PointLookup(b *testing.B) {
	// Each size is named by its own power of ten, so a figure's key says
	// which index it looked in at either scale.
	for _, n := range jbSizes(b).extents {
		b.Run(fmt.Sprintf("extents=1e%d", int(math.Round(math.Log10(float64(n))))), func(b *testing.B) { jbPointLookup(b, n) })
	}
}

// jbParallelExtents is the placement index's size in the parallel
// point-lookup row: the row measures contention between readers, not the
// index's depth, so both layouts keep a small index and a quick setup.
const jbParallelExtents = 10_000

// jbPointLookupParallel is J3's point lookup from readers at once over the
// files whose ids are given, each holding perFile extents. Each iteration runs
// the layout's lookups in total, split across the readers, and reports the
// wall time one lookup took across them: a row that scales with readers falls
// as readers rise.
func jbPointLookupParallel(b *testing.B, h *journal.Handle, ids []journal.FileID, perFile, readers, lookups int) {
	b.ReportAllocs()

	if lookups%readers != 0 {
		b.Fatalf("bench: %d lookups do not divide over %d readers", lookups, readers)
	}
	files := len(ids)
	perReader := lookups / readers
	// Open each file's descriptor and touch its page before timing, so the
	// row measures steady-state lookups rather than cold opens.
	warm := make([]byte, jbPointExtent)
	for _, id := range ids {
		if _, missing, _, _, err := h.ReadAt(b.Context(), id, 0, warm); err != nil || len(missing) != 0 {
			b.Fatalf("bench: warm lookup of file %v: missing %v, err %v", id, missing, err)
		}
	}
	type round struct {
		start chan struct{}
		done  chan struct{}
	}
	jobs := make(chan round)
	var workers sync.WaitGroup
	errs := make([]error, readers)
	for r := range readers {
		workers.Add(1)
		go func(r int) {
			defer workers.Done()
			rng := rand.New(rand.NewPCG(uint64(r+1), 2))
			buf := make([]byte, jbPointExtent)
			for rd := range jobs {
				<-rd.start
				if errs[r] == nil {
					for range perReader {
						f := 0
						if files > 1 {
							f = rng.IntN(files)
						}
						off := int64(rng.IntN(perFile)) * jbPointStride
						if _, missing, _, _, err := h.ReadAt(b.Context(), ids[f], off, buf); err != nil || len(missing) != 0 {
							errs[r] = fmt.Errorf("lookup of file %d at %d: missing %v, err %v", ids[f], off, missing, err)
							break
						}
					}
				}
				rd.done <- struct{}{}
			}
		}(r)
	}
	defer func() {
		close(jobs)
		workers.Wait()
	}()

	b.ResetTimer()
	var spent time.Duration
	for range b.N {
		rd := round{start: make(chan struct{}), done: make(chan struct{}, readers)}
		for range readers {
			jobs <- rd
		}
		began := time.Now()
		close(rd.start)
		for range readers {
			<-rd.done
		}
		spent += time.Since(began)
	}
	b.StopTimer()

	for _, err := range errs {
		if err != nil {
			b.Fatal(err)
		}
	}
	b.ReportMetric(float64(spent)/float64(b.N*lookups), "ns/lookup")
}

func BenchmarkJ3_PointLookupParallel(b *testing.B) {
	const spreadFiles = 16
	perSpread := jbParallelExtents / spreadFiles

	// One journal holds both layouts: the first 16 files spread over its 16
	// streams, one segment each, and a seventeenth file carrying all the
	// extents of the single-file layout. Writes arrive a file at a time, so
	// the room choice places each new file on a fresh stream.
	_, j, h, pool := jbOpen(b, spreadFiles)
	sink := jbJournal{b: b, h: h, pool: pool, refused: new(atomic.Int64)}
	sink.files = make([]journal.FileID, spreadFiles+1)
	for f := range sink.files {
		sink.files[f] = journaltest.File(f)
	}
	p := make([]byte, jbPointExtent)
	for f := range spreadFiles {
		for i := range perSpread {
			if _, err := sink.write(f, int64(i)*jbPointStride, p); err != nil {
				b.Fatalf("bench: build the 16-file layout, file %d extent %d: %v", f, i, err)
			}
		}
	}
	single := spreadFiles
	for i := range jbParallelExtents {
		if _, err := sink.write(single, int64(i)*jbPointStride, p); err != nil {
			b.Fatalf("bench: build the one-file layout, extent %d: %v", i, err)
		}
	}
	jbWaitPoolIdle(b, sink.pool)
	if got := j.Stats().Segments; got != spreadFiles {
		b.Fatalf("bench: the 16-file layout spread over %d segments, want %d: one per stream", got, spreadFiles)
	}

	lookups := jbSizes(b).lookups
	for _, layout := range []struct {
		name    string
		ids     []journal.FileID
		perFile int
	}{
		{"1", sink.files[single : single+1], jbParallelExtents},
		{"16", sink.files[:spreadFiles], perSpread},
	} {
		for _, readers := range []int{1, 2, 4, 10, 16} {
			b.Run(fmt.Sprintf("files=%s/readers=%d", layout.name, readers), func(b *testing.B) {
				jbPointLookupParallel(b, sink.h, layout.ids, layout.perFile, readers, lookups)
			})
		}
	}
}

// jbIndexPointLookupFiles is the file count of the index benchmark's spread
// layout.
const jbIndexPointLookupFiles = 1_000

// J3's point lookup on the placement index alone: the placement Span and
// change version of one 64-byte extent, from one view, over an index of n
// extents with no pread or copy in the timed region.
// BenchmarkJ3_PointLookup keeps the end-to-end ReadAt upper bound; RFC 1's
// point-lookup target is judged on this row. The index holds one file, or n
// extents spread evenly over the layout's files.
func jbIndexPointLookup(b *testing.B, n, files int) {
	b.ReportAllocs()
	// The suite's guard: skips without the bench directory, refuses a
	// RAM-backed one, and prints the box lines before this row's result.
	_ = jbBase(b)

	lookups := jbSizes(b).lookups
	perFile := n / files
	if perFile*files != n {
		b.Fatalf("bench: %d extents over %d files does not divide evenly", n, files)
	}
	idx := journaltest.NewPointIndex(files, perFile, jbPointExtent, jbPointStride)
	rng := rand.New(rand.NewPCG(1, 2))

	b.ResetTimer()
	var spent time.Duration
	for range b.N {
		start := time.Now()
		for range lookups {
			f := 0
			if files > 1 {
				f = rng.IntN(files)
			}
			off := int64(rng.IntN(perFile)) * jbPointStride
			_, placed, missing := idx.Lookup(f, off, jbPointExtent)
			if placed != 1 || missing != 0 {
				b.Fatalf("bench: lookup file %d at %d: placed %d, missing %d, want one piece and no gap", f, off, placed, missing)
			}
		}
		spent += time.Since(start)
	}
	b.StopTimer()

	b.ReportMetric(float64(spent)/float64(b.N*lookups), "ns/lookup")
}

func BenchmarkJ3_IndexPointLookup(b *testing.B) {
	// Each size is named by its own power of ten, and each layout by the
	// files the index spreads over, so a figure's key names both.
	for _, n := range jbSizes(b).extents {
		for _, want := range []int{1, jbIndexPointLookupFiles} {
			files := min(want, n)
			b.Run(fmt.Sprintf("extents=1e%d/files=%d", jbDecades(n), files), func(b *testing.B) { jbIndexPointLookup(b, n, files) })
		}
	}
}

// A Sync of a file with nothing unsynced, over an index of n extents of the
// file, one Sync per op: its mark comes from the file's newest record the index
// names, so the row shows whether finding that record grows with the file.
// The sizes are fixed, not scaled: they are the decades the cost was measured
// at when it walked every extent of the file.
func BenchmarkJ3_SyncClean(b *testing.B) {
	for _, n := range []int{1_000, 10_000, 100_000} {
		b.Run(fmt.Sprintf("extents=1e%d", int(math.Round(math.Log10(float64(n))))), func(b *testing.B) {
			b.ReportAllocs()
			sink := jbJournalOpen(b, 1)
			p := make([]byte, jbPointExtent)
			for i := range n {
				if _, err := sink.write(0, int64(i)*jbPointStride, p); err != nil {
					b.Fatalf("bench: build the index, extent %d: %v", i, err)
				}
			}
			if err := sink.sync(0); err != nil {
				b.Fatalf("bench: the first sync: %v", err)
			}
			jbWaitPoolIdle(b, sink.pool)
			b.ResetTimer()
			for range b.N {
				if err := sink.sync(0); err != nil {
					b.Fatalf("bench: sync: %v", err)
				}
			}
		})
	}
}

// J3's warm read: one stream reading a held file 1 MiB at a time, after one
// read that warms what the operating system caches.
func BenchmarkJ3_WarmRead1m(b *testing.B) {
	b.ReportAllocs()

	warm := jbSizes(b).warmBytes

	_, _, h, pool := jbOpen(b, 16)
	id := journaltest.File(0)
	sink := jbJournal{b: b, h: h, pool: pool}
	p := make([]byte, 1<<20)
	for off := int64(0); off < warm; off += int64(len(p)) {
		if _, err := sink.write(0, off, p); err != nil {
			b.Fatalf("bench: fill the file at %d: %v", off, err)
		}
	}
	jbWaitPoolIdle(b, pool)
	readAll := func() {
		for off := int64(0); off < warm; off += int64(len(p)) {
			if _, missing, _, _, err := h.ReadAt(b.Context(), id, off, p); err != nil || len(missing) != 0 {
				b.Fatalf("bench: read at %d: missing %v, err %v", off, missing, err)
			}
		}
	}
	readAll()
	b.SetBytes(warm)

	b.ResetTimer()
	for range b.N {
		readAll()
	}
}

// BenchmarkJ3_SmallRead is J3's warm random 4 KiB read over records of one
// size: 4 KiB, 64 KiB and 1 MiB, under active journal format version 3, with
// a raw pread twin over a file of the same span on the same filesystem. Its
// target is that a 4 KiB read from 1 MiB records stays within 2× of one from
// 64 KiB records (RFC 1 §9.6).
func BenchmarkJ3_SmallRead(b *testing.B) {
	for _, c := range []struct {
		name string
		size int
	}{
		{"4k", 4 << 10},
		{"64k", 64 << 10},
		{"1m", 1 << 20},
	} {
		b.Run("record="+c.name+"/journal", func(b *testing.B) { jbSmallReadJournal(b, c.size, journal.FormatVersion) })
		b.Run("record="+c.name+"/raw", func(b *testing.B) { jbSmallReadRaw(b, c.size) })
	}
}

// jbSmallReadJournal times random 4 KiB ReadAt calls over a file whose held
// records are record bytes each, under active format version 3.
func jbSmallReadJournal(b *testing.B, record int, version uint16) {
	b.ReportAllocs()

	warm := jbSizes(b).warmBytes
	reads := jbSizes(b).lookups
	_, _, h, pool := jbOpenVersion(b, 1, version)
	id := journaltest.File(0)
	sink := jbJournal{b: b, h: h, pool: pool}
	p := make([]byte, record)
	for off := int64(0); off < warm; off += int64(record) {
		if _, err := sink.write(0, off, p); err != nil {
			b.Fatalf("bench: fill the file at %d: %v", off, err)
		}
	}
	jbWaitPoolIdle(b, pool)
	buf := make([]byte, 4<<10)
	readAt := func(off int64) {
		if _, missing, _, _, err := h.ReadAt(b.Context(), id, off, buf); err != nil || len(missing) != 0 {
			b.Fatalf("bench: read at %d: missing %v, err %v", off, missing, err)
		}
	}
	// Warm the operating system's cache over the same span before timing.
	for off := int64(0); off < warm; off += int64(len(buf)) {
		readAt(off)
	}
	blocks := warm / int64(len(buf))
	rng := rand.New(rand.NewPCG(1, 2))

	b.SetBytes(int64(reads) * int64(len(buf)))
	b.ResetTimer()
	var spent time.Duration
	for range b.N {
		start := time.Now()
		for range reads {
			readAt(int64(rng.IntN(int(blocks))) * int64(len(buf)))
		}
		spent += time.Since(start)
	}
	b.StopTimer()
	b.ReportMetric(float64(spent)/float64(b.N*reads), "ns/read")
}

// jbSmallReadRaw is the raw pread twin of jbSmallReadJournal: random 4 KiB
// reads from a warm file of the same span.
func jbSmallReadRaw(b *testing.B, record int) {
	b.ReportAllocs()

	warm := jbSizes(b).warmBytes
	reads := jbSizes(b).lookups
	dir := jbBase(b)
	f, err := os.Create(filepath.Join(dir, fmt.Sprintf("raw-%d", record)))
	if err != nil {
		b.Fatalf("bench: raw file: %v", err)
	}
	b.Cleanup(func() { _ = f.Close() })
	chunk := make([]byte, 1<<20)
	for off := int64(0); off < warm; off += int64(len(chunk)) {
		n := min(int64(len(chunk)), warm-off)
		if _, err := f.WriteAt(chunk[:n], off); err != nil {
			b.Fatalf("bench: fill raw file at %d: %v", off, err)
		}
	}
	if err := f.Sync(); err != nil {
		b.Fatalf("bench: sync raw file: %v", err)
	}
	buf := make([]byte, 4<<10)
	readAt := func(off int64) {
		if n, err := f.ReadAt(buf, off); err != nil || n != len(buf) {
			b.Fatalf("bench: raw read at %d: %d bytes, err %v", off, n, err)
		}
	}
	for off := int64(0); off < warm; off += int64(len(buf)) {
		readAt(off)
	}
	blocks := warm / int64(len(buf))
	rng := rand.New(rand.NewPCG(1, 2))

	b.SetBytes(int64(reads) * int64(len(buf)))
	b.ResetTimer()
	var spent time.Duration
	for range b.N {
		start := time.Now()
		for range reads {
			readAt(int64(rng.IntN(int(blocks))) * int64(len(buf)))
		}
		spent += time.Since(start)
	}
	b.StopTimer()
	b.ReportMetric(float64(spent)/float64(b.N*reads), "ns/read")
}

// The raw twins, on the same filesystem with J1's writers, blocks and sync
// patterns: each J1 row is a fraction of the twin of its own name.

// BenchmarkRawSequential is the twin of J1's sequential rows, with the same
// block sizes and sync patterns.
func BenchmarkRawSequential(b *testing.B) {
	jbForEachMode(b, jbPatterns, func(b *testing.B, spec jbSpec) {
		jbBurst(b, jbOpenRaw(b, spec.writers), spec)
	})
}

// BenchmarkRawSequentialOneFile is RawSequential with its writers sharing one
// file, each at its own region of it: the twin of J1's sequential rows at one
// stream, whose writers share one segment file, so the gap between a row and
// RawSequential splits into what one shared file costs and what the journal
// does.
func BenchmarkRawSequentialOneFile(b *testing.B) {
	jbForEachMode(b, jbPatterns, func(b *testing.B, spec jbSpec) {
		jbBurst(b, &jbOneFile{jbRaw: jbOpenRaw(b, 1), writers: spec.writers}, spec)
	})
}

// jbOneFile is the raw twin's writers on one file, writer w at its own region.
type jbOneFile struct {
	jbRaw
	writers int
	// region is each writer's bytes, every iteration's span, set by prepare.
	region int64
}

func (r *jbOneFile) prepare(span int64) error {
	r.region = span
	return r.jbRaw.prepare(span * int64(r.writers))
}

func (r *jbOneFile) write(w int, off int64, p []byte) (time.Duration, error) {
	return r.jbRaw.write(0, int64(w)*r.region+off, p)
}

func (r *jbOneFile) sync(int) error { return r.jbRaw.sync(0) }

// BenchmarkRawLargeSequential is the twin of J1's large-file row: the same
// single writer, span, block and one sync at the file's end, over a preallocated
// raw file.
func BenchmarkRawLargeSequential(b *testing.B) {
	jbLarge(b, jbOpenRaw(b, 1), jbSizes(b).scalingBlock, jbLargeStream(b))
}

// BenchmarkRawRandom is the twin of J1's random rows, with the same block
// sizes and sync patterns: its 4 KiB row with a sync per write is the device's
// own fsync rate.
func BenchmarkRawRandom(b *testing.B) {
	jbForEachMode(b, jbPatterns, func(b *testing.B, spec jbSpec) {
		spec.random = true
		jbBurst(b, jbOpenRaw(b, spec.writers), spec)
	})
}

// BenchmarkRawRandomOneFile is RawRandom with its writers sharing one file,
// each at its own region: the twin of J1's one-stream random rows.
func BenchmarkRawRandomOneFile(b *testing.B) {
	jbForEachMode(b, jbPatterns, func(b *testing.B, spec jbSpec) {
		spec.random = true
		jbBurst(b, &jbOneFile{jbRaw: jbOpenRaw(b, 1), writers: spec.writers}, spec)
	})
}

// BenchmarkRawWriteAtP99 twins BenchmarkJ1_WriteAtP99: the same block sizes,
// writer counts and streams' file counts, one raw file per writer.
func BenchmarkRawWriteAtP99(b *testing.B) {
	jbWriteAtP99(b, func(b *testing.B, _, writers int) jbSink {
		return jbOpenRaw(b, writers)
	})
}

// BenchmarkRawScaling is the twin of J2: the same bytes over n files of J2's
// blocks, each synced at its end, as a sub-benchmark per file count.
func BenchmarkRawScaling(b *testing.B) {
	for _, n := range []int{1, 4, 16, 64} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			sc := jbSizes(b)
			jbBurst(b, jbOpenRaw(b, n), jbSpec{
				writers: n, block: sc.scalingBlock, span: sc.burstStreamed / int64(n), syncEnd: true,
			})
		})
	}
}
