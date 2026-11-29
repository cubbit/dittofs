package memory_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/remote/memory"
	"github.com/cubbit/dittofs/pkg/sim"
)

// flipped is first with the low bit of its byte at off flipped.
func flipped(off int) []byte {
	b := bytes.Clone(first)
	b[off] ^= 1

	return b
}

// readRange gets r of n through w.
func readRange(t *testing.T, w *memory.Wrapper, n remote.Name, r remote.Range) ([]byte, error) {
	t.Helper()

	body, _, err := w.Get(t.Context(), n, r)
	if err != nil {
		return nil, err
	}

	got, err := io.ReadAll(body)
	if cerr := body.Close(); err == nil {
		err = cerr
	}

	return got, err
}

// A Flip of Count 1 flips one byte of the next get and none of the get after
// it; of Count 0, of every get. The stored block is never changed.
func TestAFlipCorruptsOneByteOfAGet(t *testing.T) {
	const off = 37

	for _, c := range []struct {
		count int
		want  [][]byte // what each of three gets reads
	}{
		{1, [][]byte{flipped(off), first, first}},
		{0, [][]byte{flipped(off), flipped(off), flipped(off)}},
	} {
		t.Run(fmt.Sprint("Count", c.count), func(t *testing.T) {
			s, w := wrapped()
			mustPut(t, s, blockA, first)
			w.Inject(memory.Rule{Op: "get", Count: c.count}, memory.Flip(off))

			for i, want := range c.want {
				got, err := readThrough(t, w, blockA)
				if err != nil || !bytes.Equal(got, want) {
					t.Errorf("get %d under Flip(%d) Count %d: %d bytes, %v, want them flipped at %v", i+1, off, c.count, len(got), err, !bytes.Equal(want, first))
				}
			}

			if got, err := read(t, s, blockA); err != nil || !bytes.Equal(got, first) {
				t.Errorf("the stored block after Flips: %d bytes, %v, want it as put", len(got), err)
			}
		})
	}
}

// A get whose range does not cover a Flip's offset is neither changed nor
// counted, so the next get covering it is flipped; a ranged get covering it
// reads the flipped byte at its place in the range.
func TestAFlipCountsOnlyAGetCoveringItsOffset(t *testing.T) {
	const off = 100

	s, w := wrapped()
	mustPut(t, s, blockA, first)
	w.Inject(memory.Rule{Op: "get", Count: 1}, memory.Flip(off))

	for _, r := range []remote.Range{{Off: 0, Len: off}, {Off: off + 1, Len: 10}} {
		if got, err := readRange(t, w, blockA, r); err != nil || !bytes.Equal(got, first[r.Off:r.Off+r.Len]) {
			t.Errorf("get of %+v, not covering %d, under Flip: %q, %v, want it clean", r, off, got, err)
		}
	}

	r := remote.Range{Off: off - 10, Len: 20}
	if got, err := readRange(t, w, blockA, r); err != nil || !bytes.Equal(got, flipped(off)[r.Off:r.Off+r.Len]) {
		t.Errorf("get of %+v, covering %d, under Flip Count 1: %q, %v, want byte %d of it flipped", r, off, got, err, off-r.Off)
	}

	if got, err := readThrough(t, w, blockA); err != nil || !bytes.Equal(got, first) {
		t.Errorf("the get after the Flip fired: %d bytes, %v, want it clean", len(got), err)
	}
}

// Under From n and Count 1, only the nth get is flipped.
func TestFromSelectsTheNthFlippedGet(t *testing.T) {
	for n := 1; n <= 5; n++ {
		s, w := wrapped()
		mustPut(t, s, blockA, first)
		w.Inject(memory.Rule{Op: "get", From: n, Count: 1}, memory.Flip(0))

		for i := 1; i <= 7; i++ {
			got, err := readThrough(t, w, blockA)
			if err != nil || bytes.Equal(got, first) == (i == n) {
				t.Errorf("Flip From %d: get %d: %d bytes, %v, want flipped %v", n, i, len(got), err, i == n)
			}
		}
	}
}

// Under Op "" a Flip lets a put through untouched and uncounted, and flips
// the next get covering its offset.
func TestAFlipOfNoOpLetsAPutThrough(t *testing.T) {
	s, w := wrapped()
	w.Inject(memory.Rule{Count: 1}, memory.Flip(0))

	if err := putThrough(t, w, blockA, first); err != nil {
		t.Fatalf("put under a Flip of no op: %v", err)
	}

	if got, err := read(t, s, blockA); err != nil || !bytes.Equal(got, first) {
		t.Errorf("the block put under a Flip of no op: %d bytes, %v, want it as put", len(got), err)
	}

	if got, err := readThrough(t, w, blockA); err != nil || !bytes.Equal(got, flipped(0)) {
		t.Errorf("the first get under a Flip of no op, Count 1: %d bytes, %v, want byte 0 flipped", len(got), err)
	}
}

// awaitLoad returns once the store's record of calls in flight shows n, polling
// the record itself; a record that never shows n fails the test.
func awaitLoad(t *testing.T, s *memory.Store, n int) {
	t.Helper()

	deadline := time.Now().Add(backstop)
	for s.Load().InFlight != n {
		if time.Now().After(deadline) {
			t.Fatalf("the store's record shows %d calls in flight, want %d", s.Load().InFlight, n)
		}

		time.Sleep(time.Millisecond)
	}
}

// quiet is how long a check that a held call stays held watches it.
//
// decision: a held call is shown not to return by watching it for a bounded
// real time, since nothing a test can wait on marks a call that did not
// return. A correct hold never fails this check; on a loaded host a hold at the
// wrong place may go unseen, never the reverse.
const quiet = 50 * time.Millisecond

// stays fails the test if done delivers within quiet.
func stays[T any](t *testing.T, what string, done <-chan T) {
	t.Helper()

	select {
	case v := <-done:
		t.Fatalf("%s returned %v while held", what, v)
	case <-time.After(quiet):
	}
}

// await returns what done delivers, failing the test after the backstop.
func await[T any](t *testing.T, what string, done <-chan T) T {
	t.Helper()

	select {
	case v := <-done:
		return v
	case <-time.After(backstop):
		t.Fatalf("%s never returned", what)
	}

	panic("unreachable")
}

// Eight calls held at their start, four puts and four gets, are each in flight
// in the store's record, and its peak is eight; released, each completes.
func TestHeldCallsAreInFlightInTheStoresRecord(t *testing.T) {
	s, w := wrapped()
	mustPut(t, s, blockA, first)

	release := make(chan struct{})
	w.Inject(memory.Rule{}, memory.Hold(0, release))

	done := make(chan error, 8)
	for i := range 4 {
		go func() { done <- putThrough(t, w, remote.Name{0xb, byte(i)}, first) }()
		go func() {
			got, err := readThrough(t, w, blockA)
			if err == nil && !bytes.Equal(got, first) {
				err = fmt.Errorf("read %d bytes, want the block whole", len(got))
			}
			done <- err
		}()
	}

	awaitLoad(t, s, 8)

	if l := s.Load(); l.Peak != 8 {
		t.Errorf("the record's peak with eight calls held: %d, want 8", l.Peak)
	}

	close(release)

	for i := range 8 {
		if err := await(t, fmt.Sprint("held call ", i+1), done); err != nil {
			t.Errorf("a held call after its release: %v", err)
		}
	}

	if l := s.Load(); l.InFlight != 0 {
		t.Errorf("the record's calls in flight once every held call returned: %d, want 0", l.InFlight)
	}
}

// countingReader counts the bytes read through it.
type countingReader struct {
	r io.Reader
	n atomic.Int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n.Add(int64(n))

	return n, err
}

// A put held at 0 has handed the store no body byte, one held at k exactly k,
// and one held at End every byte, and none has returned or stored its block;
// released, each stores it.
func TestAHeldPutHasHandedTheStoreItsBytesUpToTheHold(t *testing.T) {
	for _, c := range []struct {
		at   int64
		read int64
	}{{0, 0}, {37, 37}, {memory.End, int64(len(first))}} {
		t.Run(fmt.Sprint(c.at), func(t *testing.T) {
			s, w := wrapped()
			release := make(chan struct{})
			w.Inject(memory.Rule{Op: "put"}, memory.Hold(c.at, release))

			body := &countingReader{r: bytes.NewReader(first)}
			done := make(chan error, 1)

			go func() { done <- w.Put(t.Context(), blockA, body, int64(len(first)), nil) }()

			awaitLoad(t, s, 1)
			stays(t, fmt.Sprint("a put held at ", c.at), done)

			if got := body.n.Load(); got != c.read {
				t.Errorf("a put held at %d: the store read %d body bytes, want %d", c.at, got, c.read)
			}

			if _, err := read(t, s, blockA); !errors.Is(err, remote.ErrNotFound) {
				t.Errorf("a put held at %d: get of its block %v, want ErrNotFound", c.at, err)
			}

			close(release)

			if err := await(t, "the released put", done); err != nil {
				t.Errorf("a put held at %d, released: %v, want stored", c.at, err)
			}

			if got, err := read(t, s, blockA); err != nil || !bytes.Equal(got, first) {
				t.Errorf("a put held at %d, released: the block %d bytes, %v, want it whole", c.at, len(got), err)
			}
		})
	}
}

// A put held at End holds when its body reports its end with its last bytes,
// once the store has read them all.
func TestAPutHeldAtEndHoldsABodyThatEndsWithItsLastBytes(t *testing.T) {
	s, w := wrapped()
	release := make(chan struct{})
	w.Inject(memory.Rule{Op: "put"}, memory.Hold(memory.End, release))

	body := &countingReader{r: dataErrReader{bytes.NewReader(first)}}
	done := make(chan error, 1)

	go func() { done <- w.Put(t.Context(), blockA, body, int64(len(first)), nil) }()

	awaitLoad(t, s, 1)
	stays(t, "a put held at End", done)

	if got := body.n.Load(); got != int64(len(first)) {
		t.Errorf("a put held at End: the store read %d body bytes, want %d", got, len(first))
	}

	close(release)

	if err := await(t, "the released put", done); err != nil {
		t.Errorf("a put held at End, released: %v, want stored", err)
	}
}

// dataErrReader returns io.EOF with the last bytes it reads, as
// iotest.DataErrReader does, for a body that is not a bytes.Reader.
type dataErrReader struct{ r *bytes.Reader }

func (d dataErrReader) Read(p []byte) (int, error) {
	n, err := d.r.Read(p)
	if err == nil && d.r.Len() == 0 {
		err = io.EOF
	}

	return n, err
}

// A get held at byte k yields exactly k bytes, then nothing until released,
// and then the rest of the block.
func TestAGetHeldAtAByteYieldsExactlyThatMany(t *testing.T) {
	const k = 37

	s, w := wrapped()
	mustPut(t, s, blockA, first)

	release := make(chan struct{})
	w.Inject(memory.Rule{Op: "get"}, memory.Hold(k, release))

	body, _, err := w.Get(t.Context(), blockA, remote.Range{})
	if err != nil {
		t.Fatalf("get under Hold(%d): %v", k, err)
	}
	defer func() { _ = body.Close() }()

	head := make([]byte, len(first))
	if n, err := body.Read(head); n != k || err != nil {
		t.Fatalf("the first read of a get held at %d: %d bytes, %v, want %d", k, n, err, k)
	}

	rest := make(chan []byte, 1)
	go func() {
		b, _ := io.ReadAll(body)
		rest <- b
	}()

	stays(t, fmt.Sprint("a get held at byte ", k), rest)

	if l := s.Load(); l.InFlight != 1 {
		t.Errorf("a held get: %d calls in flight in the record, want 1", l.InFlight)
	}

	close(release)

	if got := await(t, "the released get", rest); !bytes.Equal(append(head[:k], got...), first) {
		t.Errorf("a get held at %d, released: read %d bytes in all, want the block whole", k, k+len(got))
	}
}

// A held put, get and probe each return with the context's error once their
// context ends, and leave no goroutine parked on the hold.
func TestAHeldCallReturnsWhenItsContextEnds(t *testing.T) {
	prof.Watch(t, prof.Options{})

	release := make(chan struct{}) // never closed
	calls := map[string]func(ctx context.Context, w *memory.Wrapper) error{
		"put": func(ctx context.Context, w *memory.Wrapper) error {
			return w.Put(ctx, blockA, bytes.NewReader(first), int64(len(first)), nil)
		},
		"put at End": func(ctx context.Context, w *memory.Wrapper) error {
			return w.Put(ctx, blockA, bytes.NewReader(first), int64(len(first)), nil)
		},
		"get": func(ctx context.Context, w *memory.Wrapper) error {
			body, _, err := w.Get(ctx, blockA, remote.Range{})
			if err != nil {
				return err
			}
			defer func() { _ = body.Close() }()

			_, err = io.ReadAll(body)

			return err
		},
		"health": func(ctx context.Context, w *memory.Wrapper) error { return w.Health(ctx, remote.DirGet) },
	}

	for name, call := range calls {
		s, w := wrapped()
		mustPut(t, s, blockA, first)

		at, op := int64(0), name
		if name == "put at End" {
			at, op = memory.End, "put"
		}

		w.Inject(memory.Rule{Op: op}, memory.Hold(at, release))

		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)

		go func() { done <- call(ctx, w) }()

		stays(t, "a held "+name, done)
		cancel()

		if err := await(t, "a held "+name+" whose context ended", done); !errors.Is(err, context.Canceled) {
			t.Errorf("a held %s whose context ended: %v, want context.Canceled", name, err)
		}

		if l := s.Load(); l.InFlight != 0 {
			t.Errorf("a held %s whose context ended: %d calls in flight, want 0", name, l.InFlight)
		}
	}
}

// A probe held at 0 returns only once released, and is not in the store's
// record while held. A probe's Holds and Fails act in injection order: a Hold
// injected before a Fail holds the probe and then fails it, and a Fail
// injected first fails it at once.
func TestAProbeHoldActsInInjectionOrderWithAFail(t *testing.T) {
	errA := errors.New("rule A")

	for _, c := range []struct {
		order []string
		want  error
		held  bool
	}{
		{[]string{"Hold"}, nil, true},
		{[]string{"Hold", "Fail"}, errA, true},
		{[]string{"Fail", "Hold"}, errA, false},
	} {
		t.Run(fmt.Sprint(c.order), func(t *testing.T) {
			s, w := wrapped()
			release := make(chan struct{})

			for _, e := range c.order {
				eff := memory.Fail(errA)
				if e == "Hold" {
					eff = memory.Hold(0, release)
				}

				w.Inject(memory.Rule{Op: "health"}, eff)
			}

			done := make(chan error, 1)
			go func() { done <- w.Health(t.Context(), remote.DirPut) }()

			if c.held {
				stays(t, "a held probe", done)

				if l := s.Load(); l.InFlight != 0 {
					t.Errorf("a probe held before the store: %d calls in flight, want 0", l.InFlight)
				}

				close(release)
			}

			if err := await(t, "the probe", done); err != c.want {
				t.Errorf("probe under %v: %v, want %v", c.order, err, c.want)
			}
		})
	}
}

// Under a Link on a test clock, a put of n bytes read in one Read waits
// n*perByte after it, then perCall after its last byte; it is in flight in
// the store's record throughout, and returns only once the clock has moved
// both, not a nanosecond before.
func TestALinkedPutWaitsPerByteThenPerCall(t *testing.T) {
	const perCall, perByte = 5 * time.Second, time.Millisecond

	n := time.Duration(len(first))
	clock := sim.NewTestClock(epoch)
	s, w := wrapped()
	w.Inject(memory.Rule{Op: "put"}, memory.Link(clock, perCall, perByte))

	byteWait, callWait := clock.Armed(n*perByte), clock.Armed(perCall)
	done := make(chan error, 1)

	go func() { done <- putThrough(t, w, blockA, first) }()

	await(t, "the per-byte wait", byteWait)

	if l := s.Load(); l.InFlight != 1 || l.Peak != 1 {
		t.Errorf("a slowed put: %d in flight, peak %d, want 1 and 1", l.InFlight, l.Peak)
	}

	clock.Advance(n * perByte)
	await(t, "the per-call wait", callWait)
	clock.Advance(perCall - time.Nanosecond)

	if clock.Pending() != 1 {
		t.Errorf("a linked put a nanosecond short of its waits: %d waits pending, want 1", clock.Pending())
	}

	select {
	case err := <-done:
		t.Fatalf("a linked put returned %v a nanosecond short of its waits", err)
	default:
	}

	clock.Advance(time.Nanosecond)

	if err := await(t, "the linked put", done); err != nil {
		t.Errorf("a linked put once its waits passed: %v", err)
	}

	if got, err := read(t, s, blockA); err != nil || !bytes.Equal(got, first) {
		t.Errorf("a linked put's block: %d bytes, %v, want it whole", len(got), err)
	}
}

// Under a Link on a test clock, a get waits perCall before its first body
// byte and n*perByte after reading n, in flight until its reader is closed.
func TestALinkedGetWaitsPerCallThenPerByte(t *testing.T) {
	const perCall, perByte = 5 * time.Second, time.Millisecond

	n := time.Duration(len(first))
	clock := sim.NewTestClock(epoch)
	s, w := wrapped()
	mustPut(t, s, blockA, first)
	w.Inject(memory.Rule{Op: "get"}, memory.Link(clock, perCall, perByte))

	callWait, byteWait := clock.Armed(perCall), clock.Armed(n*perByte)
	got := make(chan []byte, 1)

	// One Read of the whole block, so the body yields it in one read of n.
	go func() {
		body, _, err := w.Get(t.Context(), blockA, remote.Range{})
		if err != nil {
			got <- nil
			return
		}
		defer func() { _ = body.Close() }()

		b := make([]byte, len(first)+1)
		k, _ := body.Read(b)
		got <- b[:k]
	}()

	await(t, "the per-call wait", callWait)

	if l := s.Load(); l.InFlight != 1 {
		t.Errorf("a slowed get: %d in flight, want 1", l.InFlight)
	}

	clock.Advance(perCall)
	await(t, "the per-byte wait", byteWait)
	clock.Advance(n*perByte - time.Nanosecond)

	select {
	case b := <-got:
		t.Fatalf("a linked get returned %d bytes a nanosecond short of its per-byte wait", len(b))
	default:
	}

	clock.Advance(time.Nanosecond)

	if b := await(t, "the linked get", got); !bytes.Equal(b, first) {
		t.Errorf("a linked get read %d bytes, want the block whole", len(b))
	}

	awaitLoad(t, s, 0) // once the reader is closed
}

// Flip, Hold and Link panic on an argument no call could take.
func TestTheTimingEffectsPanicOnABadArgument(t *testing.T) {
	for _, c := range []struct {
		name string
		make func()
		want string
	}{
		{"Flip(-1)", func() { memory.Flip(-1) }, "Flip at offset -1"},
		{"Hold(-2)", func() { memory.Hold(-2, make(chan struct{})) }, "Hold at byte -2"},
		{"Hold nil", func() { memory.Hold(0, nil) }, "nil release"},
		{"Link nil", func() { memory.Link(nil, 0, 0) }, "nil Waiter"},
		{"Link -1", func() { memory.Link(sim.NewTestClock(epoch), -1, 0) }, "Link of -1ns per call"},
	} {
		func() {
			defer func() {
				if msg := fmt.Sprint(recover()); !strings.Contains(msg, c.want) {
					t.Errorf("%s: panic %q, want it to name %q", c.name, msg, c.want)
				}
			}()

			c.make()
		}()
	}
}
