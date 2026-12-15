package codec

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"iter"
	"log/slog"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/remote/memory"
	"github.com/cubbit/dittofs/pkg/transform"
	_ "github.com/cubbit/dittofs/pkg/transform/compress/zstd" // registers zstd
)

// zstd is the registered compressor's name: a transform that declares no
// length, so every put under it measures.
const zstd = "zstd"

// faulty wraps the in-memory store, passing every call through. It keeps
// each put's body as the codec sent it and, as faults set per put by its
// number from 0, holds a put once its body is read until a channel closes,
// flips the body's last byte on its way to the store, fails the put, or
// holds it after the store took it until a channel closes. Two faults stand
// for a service that stores a body before the put's outcome is known:
// landed stores the body with its last byte flipped and then fails the put
// with the error given, as an ETag mismatch or a put that got no answer
// does; answer stores the body and returns nil once a channel closes,
// whatever the ctx, as an answer arriving after the client gave up does.
// cut, set per put by the order the puts came in from 0, reads one byte of
// the body, keeps it as that put's body, and fails the put with the error
// given, once its hold closes when it has one: a put cut mid-body.
type faulty struct {
	*memory.Store

	mu     sync.Mutex
	bodies [][]byte
	hold   map[int]chan struct{}
	flip   map[int]bool
	fail   map[int]error
	after  map[int]chan struct{}
	landed map[int]error
	answer map[int]chan struct{}
	cut    map[int]error
	calls  int      // the puts come in so far, which cut is keyed by
	read   chan int // each put's number once its body is read, when set
	stored chan int // each put's number once the store took its body, when set
}

func (f *faulty) Put(ctx context.Context, name remote.Name, body io.Reader, size int64, sum []byte) error {
	f.mu.Lock()
	cut := f.cut[f.calls]
	f.calls++
	f.mu.Unlock()
	if cut != nil {
		return f.cutPut(ctx, body, cut)
	}
	b, err := io.ReadAll(body)
	if err != nil {
		return err
	}
	f.mu.Lock()
	n := len(f.bodies)
	f.bodies = append(f.bodies, b)
	hold, flip, fail, after, landed, answer := f.hold[n], f.flip[n], f.fail[n], f.after[n], f.landed[n], f.answer[n]
	f.mu.Unlock()
	if f.read != nil {
		f.read <- n
	}
	if hold != nil {
		select {
		case <-hold:
		case <-ctx.Done(): // a test that ends early leaves no put held
			return ctx.Err()
		}
	}
	if fail != nil {
		return fail
	}
	if flip || landed != nil {
		b = bytes.Clone(b)
		b[len(b)-1] ^= 1
	}
	if err := f.Store.Put(ctx, name, bytes.NewReader(b), size, sum); err != nil {
		return err
	}
	if f.stored != nil {
		f.stored <- n
	}
	if answer != nil {
		<-answer
		return nil
	}
	if landed != nil {
		return fmt.Errorf("faulty: put %d stored with its last byte flipped: %w", n, landed)
	}
	if after == nil {
		return nil
	}
	select {
	case <-after:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// cutPut reads one byte of body, keeps it as the put's body, and fails the
// put with err once the put's hold closes, if it has one.
func (f *faulty) cutPut(ctx context.Context, body io.Reader, err error) error {
	b := make([]byte, 1)
	if _, rerr := io.ReadFull(body, b); rerr != nil {
		return rerr
	}
	f.mu.Lock()
	n := len(f.bodies)
	f.bodies = append(f.bodies, b)
	hold := f.hold[n]
	f.mu.Unlock()
	if f.read != nil {
		f.read <- n
	}
	if hold != nil {
		select {
		case <-hold:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return err
}

// holds reports whether the store holds block name.
func (f *faulty) holds(t *testing.T, name remote.Name) bool {
	t.Helper()
	rc, _, err := f.Get(t.Context(), name, remote.Range{})
	if errors.Is(err, remote.ErrNotFound) {
		return false
	}
	if err != nil {
		t.Fatalf("Get of block %x from the store: %v", name, err)
	}
	_ = rc.Close()
	return true
}

func (f *faulty) puts() [][]byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.bodies)
}

// measureRig is a codec over a faulty in-memory store in checksum mode kind,
// under a real chain of the named transforms, with the sinks and pin of a rig
// over the same chain.
type measureRig struct {
	*rig
	s   *Store
	st  *faulty
	pin transform.Attempt
}

func newMeasureRig(t *testing.T, kind remote.Checksum, names ...string) *measureRig {
	t.Helper()
	r := &measureRig{rig: newRig(t, names, nil, nil), st: &faulty{Store: memory.New(time.Now, kind)}}
	var err error
	r.s, err = New(r.st, r.rig.s.cfg, Deps{Logger: slog.New(slog.DiscardHandler), Recorder: r.rec, CPU: tokens{r.tr}})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	r.pin = r.rig.pin(t)
	return r
}

// measured is the count of measuring passes recorded.
func (s *series) measured() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.measuring
}

// within is the next value from ch, failing the test if none comes within a
// generous backstop.
func within[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(time.Minute):
		t.Fatalf("waited a minute for %s", what)
		return *new(T)
	}
}

// counted ranges src, counting each range in n.
func counted(n *atomic.Int32, src iter.Seq2[remote.Chunk, error]) iter.Seq2[remote.Chunk, error] {
	return func(yield func(remote.Chunk, error) bool) {
		n.Add(1)
		src(yield)
	}
}

// modeName names a checksum kind in a test's output.
func modeName(k remote.Checksum) string {
	return [...]string{"None", "CRC32C", "MD5"}[k]
}

// random is a chunk of size bytes no compressor shrinks, from seed.
func random(seed uint64, size int) remote.Chunk {
	b := make([]byte, size)
	_, _ = rand.NewChaCha8([32]byte{byte(seed), byte(seed >> 8)}).Read(b)
	return remote.Chunk{Hash: testChunkID(b), Bytes: b}
}

// mixed is n chunks of size bytes, every even one random and every odd one
// compressible, so zstd declines the first and compresses the second.
func mixed(n, size int) []remote.Chunk {
	cs := chunks(n, size)
	for i := 0; i < n; i += 2 {
		cs[i] = random(uint64(i), size)
	}
	return cs
}

// In each checksum mode, under the empty chain, whose lengths are declared,
// and under zstd, whose are not, a block is stored: the in-memory store checks
// the sum and refuses a wrong one, so a stored block proves it, header
// included. Under zstd the chunks are also mixed, declined and compressed, so
// the census is the union of the chunks' and the first chunk's is empty.
func TestPutStoresInEveryChecksumMode(t *testing.T) {
	warmZstd(t)
	prof.Watch(t, prof.Options{})

	for _, tc := range []struct {
		names []string
		mixed bool
	}{{nil, false}, {[]string{zstd}, false}, {[]string{zstd}, true}} {
		for _, kind := range []remote.Checksum{remote.ChecksumNone, remote.ChecksumCRC32C, remote.ChecksumMD5} {
			names := tc.names
			t.Run(fmt.Sprintf("%q mixed=%t in mode %s", names, tc.mixed, modeName(kind)), func(t *testing.T) {
				r := newMeasureRig(t, kind, names...)
				cs := chunks(5, 3000)
				if tc.mixed {
					cs = mixed(5, 3000)
				}
				name := nameOf(r.pin, cs)
				if err := r.s.NewPut(name, testNonce, r.pin, seq(cs)).Attempt(t.Context(), remote.Meter{}); err != nil {
					t.Fatalf("Attempt: %v", err)
				}
				if !r.st.holds(t, name) {
					t.Fatalf("the store holds no block %x", name)
				}
				h, err := parseHeader(bytes.NewReader(r.st.puts()[0]), makeBuf)
				if err != nil {
					t.Fatalf("parsing the stored header: %v", err)
				}
				if names != nil && h.index[1].length >= 3000 {
					t.Errorf("zstd's body 1 is %d bytes, want it compressed below the chunk's 3000", h.index[1].length)
				}
				if tc.mixed && h.index[0].length < 3000 {
					t.Errorf("zstd's body 0 is %d bytes, want the random chunk declined, not below its 3000", h.index[0].length)
				}
			})
		}
	}
}

// A Put keeps its plan: a second Attempt ranges src once, only to send. The
// first ranges it twice, planning and sending, or three times when the store
// takes an MD5, which needs a pass of its own once every length is known,
// declared or measured; a measuring pass is counted once per plan.
func TestPutRangesSrcOnceOnARetry(t *testing.T) {
	warmZstd(t)
	prof.Watch(t, prof.Options{})

	for _, tc := range []struct {
		names         []string
		kind          remote.Checksum
		first, second int32
		measuring     int
	}{
		{nil, remote.ChecksumNone, 2, 1, 0},
		{nil, remote.ChecksumCRC32C, 2, 1, 1},
		{nil, remote.ChecksumMD5, 3, 1, 1},
		{[]string{aesGCM}, remote.ChecksumMD5, 3, 1, 1}, // declared: the census encode, the MD5 pass, the send
		{[]string{zstd}, remote.ChecksumNone, 2, 1, 1},
		{[]string{zstd}, remote.ChecksumCRC32C, 2, 1, 1},
		{[]string{zstd}, remote.ChecksumMD5, 3, 1, 1},
	} {
		t.Run(fmt.Sprintf("%q in mode %s", tc.names, modeName(tc.kind)), func(t *testing.T) {
			r := newMeasureRig(t, tc.kind, tc.names...)
			cs := chunks(3, 2000)
			var n atomic.Int32
			p := r.s.NewPut(nameOf(r.pin, cs), testNonce, r.pin, counted(&n, seq(cs)))
			for i, want := range []int32{tc.first, tc.second} {
				n.Store(0)
				if err := p.Attempt(t.Context(), remote.Meter{}); err != nil {
					t.Fatalf("Attempt %d: %v", i+1, err)
				}
				if got := n.Load(); got != want {
					t.Errorf("Attempt %d ranged src %d times, want %d", i+1, got, want)
				}
			}
			if got := r.rec.measured(); got != tc.measuring {
				t.Errorf("%d measuring passes recorded over two Attempts, want %d", got, tc.measuring)
			}
		})
	}
}

// An Attempt the store fails with remote.ErrCorrupt drops the plan, so the
// next measures again and stores.
func TestPutMeasuresAgainAfterCorruption(t *testing.T) {
	warmZstd(t)
	prof.Watch(t, prof.Options{})

	r := newMeasureRig(t, remote.ChecksumCRC32C, zstd)
	r.st.flip = map[int]bool{0: true}
	cs := chunks(3, 2000)
	name := nameOf(r.pin, cs)
	var n atomic.Int32
	p := r.s.NewPut(name, testNonce, r.pin, counted(&n, seq(cs)))
	if err := p.Attempt(t.Context(), remote.Meter{}); !errors.Is(err, remote.ErrCorrupt) {
		t.Fatalf("Attempt with a byte flipped in transit = %v, want remote.ErrCorrupt", err)
	}
	n.Store(0)
	if err := p.Attempt(t.Context(), remote.Meter{}); err != nil {
		t.Fatalf("Attempt after the corruption: %v", err)
	}
	if got := r.rec.measured(); got != 2 {
		t.Errorf("%d measuring passes recorded, want 2: one per plan", got)
	}
	if got := n.Load(); got != 2 {
		t.Errorf("the Attempt after the corruption ranged src %d times, want 2: measure and send", got)
	}
	if !r.st.holds(t, name) {
		t.Errorf("block %x not stored after the second Attempt", name)
	}
}

// holdsSent fails t unless the store holds block name as the codec sent it
// in put n, byte for byte.
func (f *faulty) holdsSent(t *testing.T, name remote.Name, n int) {
	t.Helper()
	rc, _, err := f.Get(t.Context(), name, remote.Range{})
	if err != nil {
		t.Fatalf("Get of block %x: %v", name, err)
	}
	got, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil {
		t.Fatalf("reading block %x: %v", name, err)
	}
	b := f.puts()
	if n >= len(b) {
		t.Fatalf("block %x checked against put %d, but only %d puts were sent", name, n, len(b))
	}
	if want := b[n]; !bytes.Equal(got, want) {
		i := 0
		for i < min(len(got), len(want)) && got[i] == want[i] {
			i++
		}
		t.Errorf("block %x differs from the bytes the codec sent in put %d at byte %d of %d, after an Attempt returned nil", name, n, i, len(want))
	}
}

// overlapRig is a measure rig on a store that takes no checksum, its fault
// maps and event channels ready, and a Put of three chunks.
func overlapRig(t *testing.T) (*measureRig, *Put, remote.Name) {
	r := newMeasureRig(t, remote.ChecksumNone)
	r.st.hold = map[int]chan struct{}{}
	r.st.after = map[int]chan struct{}{}
	r.st.landed = map[int]error{}
	r.st.read = make(chan int, 8)
	r.st.stored = make(chan int, 8)
	cs := chunks(3, 2000)
	name := nameOf(r.pin, cs)
	return r, r.s.NewPut(name, testNonce, r.pin, seq(cs)), name
}

// An older Attempt's corrupt put that a service stores, and that lands after
// a later Attempt stored the block, never stands under an Attempt's nil: the
// later Attempt, whose put returned nil first, waits for the older one, sees
// its remote.ErrCorrupt and puts the block again, so the store ends holding
// the bytes the codec sent. The later Attempt calls its Meter's Sent once,
// though it put the block twice, and its Moved counts both puts.
func TestALateCorruptPutDoesNotReplaceAStoredBlock(t *testing.T) {
	prof.Watch(t, prof.Options{})

	r, p, name := overlapRig(t)
	hold := make(chan struct{})
	r.st.hold[0], r.st.landed[0] = hold, remote.ErrCorrupt
	older, later := make(chan error, 1), make(chan error, 1)
	var sent atomic.Int32
	var moved atomic.Int64
	m := remote.Meter{Moved: func(n int64) { moved.Add(n) }, Sent: func() { sent.Add(1) }}
	go func() { older <- p.Attempt(t.Context(), remote.Meter{}) }()
	if n := within(t, r.st.read, "the older Attempt's body to be read"); n != 0 {
		t.Fatalf("put %d read first, want put 0", n)
	}
	go func() { later <- p.Attempt(t.Context(), m) }()
	if n := within(t, r.st.stored, "the later Attempt's put to be stored"); n != 1 {
		t.Fatalf("put %d stored first, want put 1", n)
	}
	close(hold)
	if err := within(t, older, "the older Attempt to return"); !errors.Is(err, remote.ErrCorrupt) {
		t.Errorf("older Attempt = %v, want remote.ErrCorrupt", err)
	}
	if err := within(t, later, "the later Attempt to return"); err != nil {
		t.Fatalf("later Attempt = %v, want nil", err)
	}
	r.st.holdsSent(t, name, 1)
	if got := sent.Load(); got != 1 {
		t.Errorf("Sent called %d times by an Attempt that put the block twice, want 1", got)
	}
	b := r.st.puts()
	if len(b) != 3 {
		t.Fatalf("%d puts sent, want 3: the corrupt one, the stored one, and the one that stores the block again", len(b))
	}
	if got, want := moved.Load(), int64(len(b[1])+len(b[2])); got != want {
		t.Errorf("Moved counted %d bytes for an Attempt that put the block twice, want %d: both its puts", got, want)
	}
}

// A corrupt put that the service applies, and that returns while a later
// put of the block is still under way, may have landed after it: the later
// Attempt puts the block again before it returns nil.
func TestACorruptPutReturningWhileAStoringPutRunsIsPutAgain(t *testing.T) {
	prof.Watch(t, prof.Options{})

	r, p, name := overlapRig(t)
	hold, after := make(chan struct{}), make(chan struct{})
	r.st.hold[0], r.st.landed[0], r.st.after[1] = hold, remote.ErrCorrupt, after
	older, later := make(chan error, 1), make(chan error, 1)
	go func() { older <- p.Attempt(t.Context(), remote.Meter{}) }()
	within(t, r.st.read, "the older Attempt's body to be read")
	go func() { later <- p.Attempt(t.Context(), remote.Meter{}) }()
	within(t, r.st.stored, "the later Attempt's put to be stored")
	close(hold)
	if err := within(t, older, "the older Attempt to return"); !errors.Is(err, remote.ErrCorrupt) {
		t.Errorf("older Attempt = %v, want remote.ErrCorrupt", err)
	}
	close(after)
	if err := within(t, later, "the later Attempt to return"); err != nil {
		t.Fatalf("later Attempt = %v, want nil", err)
	}
	if got := len(r.st.puts()); got != 3 {
		t.Errorf("%d puts sent, want 3: the corrupt one, the stored one, and one more", got)
	}
	r.st.holdsSent(t, name, 2)
}

// A put whose body went out and that failed with no answer, as a try the
// syncer cancelled can, may still have stored its bytes: the fault stores
// them flipped and fails the put with context.Canceled. An Attempt that
// stored the block meanwhile puts it again before it returns nil.
func TestAnUnansweredPutAfterAStoringOneIsPutAgain(t *testing.T) {
	prof.Watch(t, prof.Options{})

	r, p, name := overlapRig(t)
	hold := make(chan struct{})
	r.st.hold[0], r.st.landed[0] = hold, context.Canceled
	older, later := make(chan error, 1), make(chan error, 1)
	go func() { older <- p.Attempt(t.Context(), remote.Meter{}) }()
	within(t, r.st.read, "the older Attempt's body to be read")
	go func() { later <- p.Attempt(t.Context(), remote.Meter{}) }()
	within(t, r.st.stored, "the later Attempt's put to be stored")
	close(hold)
	if err := within(t, older, "the older Attempt to return"); !errors.Is(err, context.Canceled) {
		t.Errorf("older Attempt = %v, want context.Canceled", err)
	}
	if err := within(t, later, "the later Attempt to return"); err != nil {
		t.Fatalf("later Attempt = %v, want nil", err)
	}
	if got := len(r.st.puts()); got != 3 {
		t.Errorf("%d puts sent, want 3: the unanswered one, the stored one, and one more", got)
	}
	r.st.holdsSent(t, name, 2)
}

// A put cut mid-body sent too little for the service to store it, so an
// Attempt that stored the block while it ran does not put it again.
func TestAPutCutMidBodyIsNotPutAgain(t *testing.T) {
	prof.Watch(t, prof.Options{})

	r, p, name := overlapRig(t)
	hold := make(chan struct{})
	r.st.hold[0], r.st.cut = hold, map[int]error{0: context.Canceled}
	r.st.fail = map[int]error{2: errors.New("faulty: a put the test expects none of")} // a put again fails the Attempt
	older, later := make(chan error, 1), make(chan error, 1)
	go func() { older <- p.Attempt(t.Context(), remote.Meter{}) }()
	within(t, r.st.read, "the older Attempt's first byte to be read")
	go func() { later <- p.Attempt(t.Context(), remote.Meter{}) }()
	within(t, r.st.stored, "the later Attempt's put to be stored")
	close(hold)
	if err := within(t, older, "the older Attempt to return"); !errors.Is(err, context.Canceled) {
		t.Errorf("older Attempt = %v, want context.Canceled", err)
	}
	if err := within(t, later, "the later Attempt to return"); err != nil {
		t.Fatalf("later Attempt = %v, want nil", err)
	}
	if got := len(r.st.puts()); got != 2 {
		t.Errorf("%d puts sent, want 2: the cut one and the stored one, no third", got)
	}
	r.st.holdsSent(t, name, 1)
}

// A corrupt put that returned before a later put of the block started was
// applied before it: the later Attempt returns nil after its one put, and
// calls its Meter's Sent once.
func TestACorruptPutBeforeTheStoringOneStartedIsNotPutAgain(t *testing.T) {
	prof.Watch(t, prof.Options{})

	r, p, name := overlapRig(t)
	r.st.landed[0] = remote.ErrCorrupt
	r.st.fail = map[int]error{2: errors.New("faulty: a put the test expects none of")} // a put again fails the Attempt
	if err := p.Attempt(t.Context(), remote.Meter{}); !errors.Is(err, remote.ErrCorrupt) {
		t.Fatalf("first Attempt = %v, want remote.ErrCorrupt", err)
	}
	var sent atomic.Int32
	if err := p.Attempt(t.Context(), remote.Meter{Sent: func() { sent.Add(1) }}); err != nil {
		t.Fatalf("second Attempt = %v, want nil", err)
	}
	if got := len(r.st.puts()); got != 2 {
		t.Errorf("%d puts sent, want 2: no put again after a corruption that came first", got)
	}
	if got := sent.Load(); got != 1 {
		t.Errorf("Sent called %d times by the second Attempt, want 1", got)
	}
	r.st.holdsSent(t, name, 1)
}

// On a store that takes a checksum the service refuses a corrupt body, so an
// Attempt whose put stored the block returns at once, while an older one is
// still held.
func TestAStoredAttemptIsNotHeldOnAStoreTakingAChecksum(t *testing.T) {
	prof.Watch(t, prof.Options{})

	for _, kind := range []remote.Checksum{remote.ChecksumCRC32C, remote.ChecksumMD5} {
		t.Run(modeName(kind), func(t *testing.T) {
			r := newMeasureRig(t, kind)
			hold := make(chan struct{})
			r.st.hold = map[int]chan struct{}{0: hold}
			r.st.read = make(chan int, 4)
			cs := chunks(3, 2000)
			p := r.s.NewPut(nameOf(r.pin, cs), testNonce, r.pin, seq(cs))
			older, later := make(chan error, 1), make(chan error, 1)
			go func() { older <- p.Attempt(t.Context(), remote.Meter{}) }()
			within(t, r.st.read, "the older Attempt's body to be read")
			go func() { later <- p.Attempt(t.Context(), remote.Meter{}) }()
			// No clock to advance: the bounded wait is the assertion.
			if err := within(t, later, "the later Attempt to return while the older one is held"); err != nil {
				t.Errorf("later Attempt = %v, want nil", err)
			}
			close(hold)
			if err := within(t, older, "the older Attempt to return"); err != nil {
				t.Errorf("older Attempt = %v, want nil", err)
			}
		})
	}
}

// An Attempt whose ctx ended before its put stored the block returns the
// ctx's error, not nil, though no other Attempt runs, so a try the syncer
// cancelled never reports the block stored before the try after it counts.
func TestAStoredAttemptWhoseCtxEndedReturnsItsError(t *testing.T) {
	prof.Watch(t, prof.Options{})

	r, p, _ := overlapRig(t)
	ctx, cancel := context.WithCancel(t.Context())
	answer := make(chan struct{})
	release := sync.OnceFunc(func() { close(answer) })
	t.Cleanup(release) // a test that fails early leaves no put waiting
	r.st.answer = map[int]chan struct{}{0: answer}
	done := make(chan error, 1)
	go func() { done <- p.Attempt(ctx, remote.Meter{}) }()
	within(t, r.st.stored, "the put to be stored")
	cancel()
	release()
	if err := within(t, done, "the Attempt to return"); !errors.Is(err, context.Canceled) {
		t.Errorf("Attempt, its ctx ended as its put returned = %v, want context.Canceled", err)
	}
}

// An Attempt that stopped waiting when its ctx ended no longer counts as
// waiting: a third Attempt that stores the block still waits for the held
// older one, and puts it again after the older one's corrupt put.
func TestAnAttemptThatStoppedWaitingIsNotCountedAsWaiting(t *testing.T) {
	prof.Watch(t, prof.Options{})

	r, p, name := overlapRig(t)
	hold := make(chan struct{})
	r.st.hold[0], r.st.landed[0] = hold, remote.ErrCorrupt
	older, second, third := make(chan error, 1), make(chan error, 1), make(chan error, 1)
	go func() { older <- p.Attempt(t.Context(), remote.Meter{}) }()
	within(t, r.st.read, "the older Attempt's body to be read")
	ctx, cancel := context.WithCancel(t.Context())
	go func() { second <- p.Attempt(ctx, remote.Meter{}) }()
	within(t, r.st.stored, "the second Attempt's put to be stored")
	cancel()
	if err := within(t, second, "the second Attempt to return"); !errors.Is(err, context.Canceled) {
		t.Fatalf("second Attempt = %v, want context.Canceled", err)
	}
	go func() { third <- p.Attempt(t.Context(), remote.Meter{}) }()
	within(t, r.st.stored, "the third Attempt's put to be stored")
	close(hold)
	if err := within(t, older, "the older Attempt to return"); !errors.Is(err, remote.ErrCorrupt) {
		t.Errorf("older Attempt = %v, want remote.ErrCorrupt", err)
	}
	if err := within(t, third, "the third Attempt to return"); err != nil {
		t.Fatalf("third Attempt = %v, want nil", err)
	}
	if got := len(r.st.puts()); got != 4 {
		t.Errorf("%d puts sent, want 4: the third Attempt's second put after the older one's corruption", got)
	}
	r.st.holdsSent(t, name, 3)
}

// On a store that takes no checksum, an Attempt whose put stored the block
// waits for an overlapping one still under way, and returns its ctx's error,
// not nil, once its ctx ends while it waits; the older one then returns on its
// own.
func TestAStoredAttemptWaitingForAnOlderOneEndsWithItsCtx(t *testing.T) {
	prof.Watch(t, prof.Options{})

	r, p, _ := overlapRig(t)
	hold := make(chan struct{})
	r.st.hold[0] = hold
	older, later := make(chan error, 1), make(chan error, 1)
	go func() { older <- p.Attempt(t.Context(), remote.Meter{}) }()
	within(t, r.st.read, "the older Attempt's body to be read")
	ctx, cancel := context.WithCancel(t.Context())
	go func() { later <- p.Attempt(ctx, remote.Meter{}) }()
	within(t, r.st.stored, "the later Attempt's put to be stored")
	cancel()
	// No clock to advance: the bounded wait is the assertion.
	if err := within(t, later, "the later Attempt to return"); !errors.Is(err, context.Canceled) {
		t.Errorf("later Attempt, its ctx ended while it waited = %v, want context.Canceled", err)
	}
	close(hold)
	if err := within(t, older, "the older Attempt to return"); err != nil {
		t.Errorf("older Attempt = %v, want nil", err)
	}
}

// Two Attempts of one Put that overlap measure once: the second waits for the
// first's plan rather than measuring beside it, and both send the same bytes,
// the first put held in the store until the second's body is read, so the
// sends overlap too.
func TestOverlappingAttemptsMeasureOnceAndSendTheSameBytes(t *testing.T) {
	warmZstd(t)
	prof.Watch(t, prof.Options{})

	r := newMeasureRig(t, remote.ChecksumMD5, zstd)
	hold := make(chan struct{})
	r.st.hold = map[int]chan struct{}{0: hold}
	r.st.read = make(chan int, 2)
	cs := chunks(3, 2000)
	p := r.s.NewPut(nameOf(r.pin, cs), testNonce, r.pin, seq(cs))
	entered, release := make(chan struct{}, 2), make(chan struct{})
	p.onPlanning(func() { entered <- struct{}{}; <-release })
	waiting := make(chan struct{}, 2)

	errs := make(chan error, 2)
	go func() { errs <- p.Attempt(t.Context(), remote.Meter{}) }()
	within(t, entered, "the first Attempt to start planning")
	p.onWaiting(func() { waiting <- struct{}{} })
	go func() { errs <- p.Attempt(t.Context(), remote.Meter{}) }()
	select {
	case <-waiting:
	case <-entered:
		t.Error("a second Attempt started a plan while the first was measuring")
	case <-time.After(time.Minute):
		t.Fatal("waited a minute for the second Attempt to wait for the slot")
	}
	close(release)
	within(t, r.st.read, "the first body to be read")
	within(t, r.st.read, "the second body to be read while the first put is held")
	close(hold)
	for range 2 {
		if err := within(t, errs, "an Attempt to return"); err != nil {
			t.Errorf("Attempt: %v", err)
		}
	}

	if got := r.rec.measured(); got != 1 {
		t.Errorf("%d measuring passes recorded, want 1", got)
	}
	b := r.st.puts()
	if len(b) != 2 {
		t.Fatalf("the two Attempts sent %d bodies, want 2", len(b))
	}
	if !bytes.Equal(b[0], b[1]) {
		t.Errorf("the two Attempts' bodies differ: %d and %d bytes", len(b[0]), len(b[1]))
	}
}

// A slow Attempt failing late with remote.ErrCorrupt drops only the plan it
// sent: a plan measured since, after another Attempt dropped the first, is
// kept, so the next Attempt does not measure.
func TestALateCorruptionDropsOnlyThePlanItSent(t *testing.T) {
	prof.Watch(t, prof.Options{})

	r := newMeasureRig(t, remote.ChecksumCRC32C)
	hold := make(chan struct{})
	r.st.hold = map[int]chan struct{}{0: hold}
	r.st.flip = map[int]bool{0: true, 1: true}
	r.st.read = make(chan int, 8)
	cs := chunks(3, 2000)
	p := r.s.NewPut(nameOf(r.pin, cs), testNonce, r.pin, seq(cs))

	first := make(chan error, 1)
	go func() { first <- p.Attempt(t.Context(), remote.Meter{}) }() // plan A, held once sent
	within(t, r.st.read, "the first Attempt's body to be read")
	if err := p.Attempt(t.Context(), remote.Meter{}); !errors.Is(err, remote.ErrCorrupt) { // plan A, dropped
		t.Fatalf("second Attempt = %v, want remote.ErrCorrupt", err)
	}
	if err := p.Attempt(t.Context(), remote.Meter{}); err != nil { // plan B, stored
		t.Fatalf("third Attempt: %v", err)
	}
	close(hold)
	if err := within(t, first, "the first Attempt to return"); !errors.Is(err, remote.ErrCorrupt) {
		t.Fatalf("first Attempt = %v, want remote.ErrCorrupt", err)
	}
	if err := p.Attempt(t.Context(), remote.Meter{}); err != nil {
		t.Fatalf("fourth Attempt: %v", err)
	}
	if got := r.rec.measured(); got != 2 {
		t.Errorf("%d measuring passes recorded, want 2: plans A and B, and none for the fourth Attempt", got)
	}
}

// A src that yields another chunk than the plan holds on a later pass fails
// the put with remote.ErrInvalid, and the store holds no block: on the MD5
// pass, and on a retry that reuses the kept plan, as the body's read error.
func TestAPutRefusesASrcThatChanged(t *testing.T) {
	warmZstd(t)
	prof.Watch(t, prof.Options{})

	for _, tc := range []struct {
		name     string
		names    []string
		kind     remote.Checksum
		changeAt int32 // the one range in which src yields another chunk 1
		attempts int   // the last one is refused
	}{
		{"on the MD5 pass", []string{zstd}, remote.ChecksumMD5, 2, 1},
		{"on a retry's send", nil, remote.ChecksumNone, 3, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newMeasureRig(t, tc.kind, tc.names...)
			if tc.attempts > 1 {
				r.st.fail = map[int]error{0: remote.ErrTransient} // the first put, so a retry follows
			}
			cs := chunks(3, 2000)
			other := chunks(4, 2000)[3] // as long as the chunk it replaces, so only its hash tells
			var n atomic.Int32
			src := func(yield func(remote.Chunk, error) bool) {
				ranged := n.Add(1)
				for i, c := range cs {
					if ranged == tc.changeAt && i == 1 {
						c = other
					}
					if !yield(c, nil) {
						return
					}
				}
			}
			name := nameOf(r.pin, cs)
			p := r.s.NewPut(name, testNonce, r.pin, src)
			for i := 1; i < tc.attempts; i++ {
				if err := p.Attempt(t.Context(), remote.Meter{}); !errors.Is(err, remote.ErrTransient) {
					t.Fatalf("Attempt %d = %v, want the store's remote.ErrTransient", i, err)
				}
			}
			if err := p.Attempt(t.Context(), remote.Meter{}); !errors.Is(err, remote.ErrInvalid) {
				t.Errorf("Attempt over a src that changed = %v, want remote.ErrInvalid", err)
			}
			if r.st.holds(t, name) {
				t.Errorf("the store holds block %x, want none", name)
			}
		})
	}
}

// oddSum is a fault around the in-memory store: it reports a checksum kind
// the codec does not know.
type oddSum struct{ *memory.Store }

func (oddSum) Checksum() remote.Checksum { return remote.ChecksumMD5 + 1 }

// A store taking a checksum kind the codec does not know is refused before
// the put, with remote.ErrInvalid.
func TestPutRefusesAnUnknownChecksumKind(t *testing.T) {
	prof.Watch(t, prof.Options{})

	r := newRig(t, nil, nil, nil)
	st := oddSum{memory.New(time.Now, remote.ChecksumNone)}
	s, err := New(st, r.s.cfg, Deps{Logger: slog.New(slog.DiscardHandler), Recorder: r.rec, CPU: tokens{r.tr}})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	pin := r.pin(t)
	cs := chunks(2, 100)
	name := nameOf(pin, cs)
	if err := s.NewPut(name, testNonce, pin, seq(cs)).Attempt(t.Context(), remote.Meter{}); !errors.Is(err, remote.ErrInvalid) {
		t.Errorf("Attempt over a store taking checksum kind %d = %v, want remote.ErrInvalid", st.Checksum(), err)
	}
	if n := st.Load().Puts[name]; n != 0 {
		t.Errorf("%d puts reached the store, want none", n)
	}
}

// A pin whose body differs from the length it declared is refused in the
// planning pass too, where a CRC32C has every chunk encoded: the measured
// length never stands in for the declared one.
func TestAMeasuringPassRefusesALengthOtherThanDeclared(t *testing.T) {
	prof.Watch(t, prof.Options{})

	r := newMeasureRig(t, remote.ChecksumCRC32C, aesGCM)
	pin := &faultyPin{Attempt: r.pin, lengthOff: 1}
	cs := chunks(1, 100)
	name := nameOf(pin, cs)
	err := r.s.NewPut(name, testNonce, pin, seq(cs)).Attempt(t.Context(), remote.Meter{})
	if !errors.Is(err, remote.ErrInvalid) || !strings.Contains(err.Error(), "its transforms declared") {
		t.Errorf("Attempt = %v, want remote.ErrInvalid naming the declared length", err)
	}
	if r.st.holds(t, name) {
		t.Errorf("block %x was stored", name)
	}
}

// In mode None, a declared length that is wrong only for a later chunk is
// refused when that chunk is sent: the planning pass encodes chunk 0 alone,
// so only the send's length check sees chunk 1.
func TestALaterChunksWrongDeclaredLengthIsRefusedAtTheSend(t *testing.T) {
	prof.Watch(t, prof.Options{})

	r := newMeasureRig(t, remote.ChecksumNone, aesGCM)
	cs := []remote.Chunk{chunks(1, 100)[0], random(1, 200)}
	l, ok := r.pin.LengthOf(200)
	if !ok {
		t.Fatalf("aes-gcm declares no length for 200 bytes, want one")
	}
	pin := &faultyPin{Attempt: r.pin, declare: map[int]int{200: l + 1}}
	name := nameOf(pin, cs)
	err := r.s.NewPut(name, testNonce, pin, seq(cs)).Attempt(t.Context(), remote.Meter{})
	if !errors.Is(err, remote.ErrInvalid) || !strings.Contains(err.Error(), "chunk 1 encoded to") {
		t.Errorf("Attempt = %v, want remote.ErrInvalid naming chunk 1's declared length", err)
	}
	if r.st.holds(t, name) {
		t.Errorf("block %x was stored", name)
	}
}

// A plan that has stored the block survives a later remote.ErrCorrupt from
// an older Attempt that sent it: the first Attempt, paused after it sent, a
// second that stores, then the first failing with a byte flipped in transit,
// and a third Attempt does not measure.
func TestAStoredPlanSurvivesALateCorruption(t *testing.T) {
	prof.Watch(t, prof.Options{})

	r := newMeasureRig(t, remote.ChecksumCRC32C)
	hold := make(chan struct{})
	r.st.hold = map[int]chan struct{}{0: hold}
	r.st.flip = map[int]bool{0: true}
	r.st.read = make(chan int, 8)
	cs := chunks(3, 2000)
	name := nameOf(r.pin, cs)
	var n atomic.Int32
	p := r.s.NewPut(name, testNonce, r.pin, counted(&n, seq(cs)))

	first := make(chan error, 1)
	go func() { first <- p.Attempt(t.Context(), remote.Meter{}) }()
	within(t, r.st.read, "the first Attempt's body to be read")
	if err := p.Attempt(t.Context(), remote.Meter{}); err != nil {
		t.Fatalf("second Attempt: %v", err)
	}
	close(hold)
	if err := within(t, first, "the first Attempt to return"); !errors.Is(err, remote.ErrCorrupt) {
		t.Fatalf("first Attempt = %v, want remote.ErrCorrupt", err)
	}
	n.Store(0)
	if err := p.Attempt(t.Context(), remote.Meter{}); err != nil {
		t.Fatalf("third Attempt: %v", err)
	}
	if got := r.rec.measured(); got != 1 {
		t.Errorf("%d measuring passes recorded, want 1: the stored plan kept", got)
	}
	if got := n.Load(); got != 1 {
		t.Errorf("the third Attempt ranged src %d times, want 1: only to send", got)
	}
}

// A plan that stored the block is kept even when an older Attempt's
// remote.ErrCorrupt drops it before the storing Attempt returns: the first
// Attempt held before its put, the second held after the store took its put,
// the first failing with a byte flipped in transit, then the second
// returning, and a third Attempt does not measure.
func TestAStoredPlanDroppedBeforeItsAttemptReturnsIsKept(t *testing.T) {
	prof.Watch(t, prof.Options{})

	r := newMeasureRig(t, remote.ChecksumCRC32C)
	hold, after := make(chan struct{}), make(chan struct{})
	r.st.hold = map[int]chan struct{}{0: hold}
	r.st.after = map[int]chan struct{}{1: after}
	r.st.flip = map[int]bool{0: true}
	r.st.read = make(chan int, 8)
	cs := chunks(3, 2000)
	name := nameOf(r.pin, cs)
	p := r.s.NewPut(name, testNonce, r.pin, seq(cs))

	first, second := make(chan error, 1), make(chan error, 1)
	go func() { first <- p.Attempt(t.Context(), remote.Meter{}) }()
	within(t, r.st.read, "the first Attempt's body to be read")
	go func() { second <- p.Attempt(t.Context(), remote.Meter{}) }()
	within(t, r.st.read, "the second Attempt's body to be read")
	close(hold)
	if err := within(t, first, "the first Attempt to return"); !errors.Is(err, remote.ErrCorrupt) {
		t.Fatalf("first Attempt = %v, want remote.ErrCorrupt", err)
	}
	close(after)
	if err := within(t, second, "the second Attempt to return"); err != nil {
		t.Fatalf("second Attempt: %v", err)
	}
	if err := p.Attempt(t.Context(), remote.Meter{}); err != nil {
		t.Fatalf("third Attempt: %v", err)
	}
	if got := r.rec.measured(); got != 1 {
		t.Errorf("%d measuring passes recorded, want 1: the stored plan kept", got)
	}
}

// A second plan that stored the block is kept too: the first Attempt's late
// corruption drops plan A before its storing Attempt, the second, returns; a
// third measures and stores plan B, returning after the second; and a fourth
// sending B, failing with a byte flipped in transit, leaves B kept, so a
// fifth does not measure.
func TestASecondStoredPlanSurvivesALateCorruption(t *testing.T) {
	prof.Watch(t, prof.Options{})

	r := newMeasureRig(t, remote.ChecksumCRC32C)
	hold, after, afterB := make(chan struct{}), make(chan struct{}), make(chan struct{})
	r.st.hold = map[int]chan struct{}{0: hold}
	r.st.after = map[int]chan struct{}{1: after, 2: afterB}
	r.st.flip = map[int]bool{0: true, 3: true}
	r.st.read = make(chan int, 8)
	cs := chunks(3, 2000)
	name := nameOf(r.pin, cs)
	p := r.s.NewPut(name, testNonce, r.pin, seq(cs))

	first, second := make(chan error, 1), make(chan error, 1)
	go func() { first <- p.Attempt(t.Context(), remote.Meter{}) }()
	within(t, r.st.read, "the first Attempt's body to be read")
	go func() { second <- p.Attempt(t.Context(), remote.Meter{}) }()
	within(t, r.st.read, "the second Attempt's body to be read")
	close(hold)
	if err := within(t, first, "the first Attempt to return"); !errors.Is(err, remote.ErrCorrupt) {
		t.Fatalf("first Attempt = %v, want remote.ErrCorrupt", err)
	}
	third := make(chan error, 1)
	go func() { third <- p.Attempt(t.Context(), remote.Meter{}) }()
	within(t, r.st.read, "the third Attempt's body to be read")
	close(after)
	if err := within(t, second, "the second Attempt to return"); err != nil {
		t.Fatalf("second Attempt: %v", err)
	}
	close(afterB)
	if err := within(t, third, "the third Attempt to return"); err != nil {
		t.Fatalf("third Attempt: %v", err)
	}
	if err := p.Attempt(t.Context(), remote.Meter{}); !errors.Is(err, remote.ErrCorrupt) {
		t.Fatalf("fourth Attempt, a byte flipped in transit = %v, want remote.ErrCorrupt", err)
	}
	if err := p.Attempt(t.Context(), remote.Meter{}); err != nil {
		t.Fatalf("fifth Attempt: %v", err)
	}
	if got := r.rec.measured(); got != 2 {
		t.Errorf("%d measuring passes recorded, want 2: plan B, stored by the third Attempt, kept", got)
	}
}

// lateDrop starts the scenario the next two tests share: a first Attempt
// whose put 0 is held and then flipped, a second whose put 1 the store takes
// and then holds until after is closed, and the first returning
// remote.ErrCorrupt, which drops plan A before the second marks it stored.
func lateDrop(t *testing.T, r *measureRig, p *Put, after chan struct{}) (second chan error) {
	t.Helper()
	hold := make(chan struct{})
	r.st.hold[0] = hold
	r.st.after[1] = after
	r.st.flip[0] = true
	first, second := make(chan error, 1), make(chan error, 1)
	go func() { first <- p.Attempt(t.Context(), remote.Meter{}) }()
	within(t, r.st.read, "the first Attempt's body to be read")
	go func() { second <- p.Attempt(t.Context(), remote.Meter{}) }()
	within(t, r.st.read, "the second Attempt's body to be read")
	close(hold)
	if err := within(t, first, "the first Attempt to return"); !errors.Is(err, remote.ErrCorrupt) {
		t.Fatalf("first Attempt = %v, want remote.ErrCorrupt", err)
	}
	return second
}

// newLateDropRig is a measure rig, its fault maps ready for lateDrop.
func newLateDropRig(t *testing.T) (*measureRig, *Put) {
	r := newMeasureRig(t, remote.ChecksumCRC32C)
	r.st.hold = map[int]chan struct{}{}
	r.st.after = map[int]chan struct{}{}
	r.st.flip = map[int]bool{}
	r.st.read = make(chan int, 8)
	cs := chunks(3, 2000)
	return r, r.s.NewPut(nameOf(r.pin, cs), testNonce, r.pin, seq(cs))
}

// A stored plan put back while a later Attempt measured stays the kept one:
// after lateDrop, a third Attempt pauses as it starts plan B, the second
// returns and puts plan A back, then the third measures B, keeps A, and
// sends A with a byte flipped; a fourth does not measure.
func TestAPlannerKeepsAStoredPlanPutBackMeanwhile(t *testing.T) {
	prof.Watch(t, prof.Options{})

	r, p := newLateDropRig(t)
	after := make(chan struct{})
	r.st.flip[2] = true
	second := lateDrop(t, r, p, after)
	entered, release := make(chan struct{}, 1), make(chan struct{})
	p.onPlanning(func() { entered <- struct{}{}; <-release })
	third := make(chan error, 1)
	go func() { third <- p.Attempt(t.Context(), remote.Meter{}) }()
	within(t, entered, "the third Attempt to start planning")
	close(after)
	if err := within(t, second, "the second Attempt to return"); err != nil {
		t.Fatalf("second Attempt: %v", err)
	}
	close(release)
	if err := within(t, third, "the third Attempt to return"); !errors.Is(err, remote.ErrCorrupt) {
		t.Fatalf("third Attempt, a byte flipped in transit = %v, want remote.ErrCorrupt", err)
	}
	if err := p.Attempt(t.Context(), remote.Meter{}); err != nil {
		t.Fatalf("fourth Attempt: %v", err)
	}
	if got := r.rec.measured(); got != 2 {
		t.Errorf("%d measuring passes recorded, want 2: plan A, put back while B was measured, kept", got)
	}
}

// A stored plan put back replaces a later plan that never stored: after
// lateDrop, a third Attempt plans B and is held, then flipped; the second
// returns, putting A back over B; the third's ErrCorrupt drops nothing, and
// a fourth does not measure.
func TestAStoredPlanReplacesAnUnstoredOne(t *testing.T) {
	warmZstd(t)
	prof.Watch(t, prof.Options{})

	r, p := newLateDropRig(t)
	after, holdB := make(chan struct{}), make(chan struct{})
	r.st.hold[2] = holdB
	r.st.flip[2] = true
	second := lateDrop(t, r, p, after)
	third := make(chan error, 1)
	go func() { third <- p.Attempt(t.Context(), remote.Meter{}) }()
	within(t, r.st.read, "the third Attempt's body to be read")
	close(after)
	if err := within(t, second, "the second Attempt to return"); err != nil {
		t.Fatalf("second Attempt: %v", err)
	}
	close(holdB)
	if err := within(t, third, "the third Attempt to return"); !errors.Is(err, remote.ErrCorrupt) {
		t.Fatalf("third Attempt, a byte flipped in transit = %v, want remote.ErrCorrupt", err)
	}
	if err := p.Attempt(t.Context(), remote.Meter{}); err != nil {
		t.Fatalf("fourth Attempt: %v", err)
	}
	if got := r.rec.measured(); got != 2 {
		t.Errorf("%d measuring passes recorded, want 2: plan A, stored, put back over B", got)
	}
}

// A chunk whose length is declared, after one whose length is not, is
// measured too: zstd declines the random first chunk, so its census is empty,
// and compresses the second, whose length the pin declares, so the census
// must be learned from the second chunk's encode or its send is refused.
func TestADeclaredChunkAfterAnUndeclaredOneIsMeasured(t *testing.T) {
	warmZstd(t)
	prof.Watch(t, prof.Options{})

	r := newMeasureRig(t, remote.ChecksumNone, zstd)
	cs := []remote.Chunk{random(0, 3000), chunks(2, 2000)[1]}
	body, _, err := r.pin.Encode(t.Context(), nil, cs[1].Hash, cs[1].Bytes)
	if err != nil {
		t.Fatalf("Encode of chunk 1: %v", err)
	}
	// declare stands in for a chain that declares a length for some sizes
	// and not others, which no registered transform is yet.
	pin := &faultyPin{Attempt: r.pin, declare: map[int]int{2000: len(body)}}
	name := nameOf(pin, cs)
	if err := r.s.NewPut(name, testNonce, pin, seq(cs)).Attempt(t.Context(), remote.Meter{}); err != nil {
		t.Fatalf("Attempt: %v", err)
	}
	if !r.st.holds(t, name) {
		t.Errorf("the store holds no block %x", name)
	}
}
