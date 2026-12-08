package carve_test

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"math/rand/v2"
	"slices"
	"testing"
	"testing/iotest"

	"github.com/cubbit/dittofs/pkg/carver"
	"github.com/cubbit/dittofs/pkg/carver/carve"
	"github.com/cubbit/dittofs/pkg/carver/internal/carvetest"
)

// failAt is a fault wrapper around a real reader: it reads through r until it
// has served n bytes, returning the read that reaches n together with err,
// and err alone after that.
type failAt struct {
	r   io.Reader
	n   int64
	err error
}

func (f *failAt) Read(p []byte) (int, error) {
	if f.n <= 0 {
		return 0, f.err
	}
	if int64(len(p)) > f.n {
		p = p[:f.n]
	}

	k, err := f.r.Read(p)
	if f.n -= int64(k); f.n == 0 {
		return k, f.err
	}

	return k, err
}

// stall is a fault wrapper around a real reader: its first n calls return no
// bytes and no error, and later ones read through r.
type stall struct {
	r io.Reader
	n int
}

func (s *stall) Read(p []byte) (int, error) {
	if s.n > 0 {
		s.n--

		return 0, nil
	}

	return s.r.Read(p)
}

// errPlanted is compared by identity, not errors.Is: Cut returns an error
// from r or emit as it came, unwrapped.
var errPlanted = errors.New("planted")

// checkPrefix fails t unless got is a prefix of the clean run ref.
func checkPrefix(t *testing.T, name string, got, ref []carver.Chunk) {
	t.Helper()

	if len(got) > len(ref) {
		t.Fatalf("%s: %d chunks, more than the clean run's %d", name, len(got), len(ref))
	}
	for i, c := range got {
		if c != ref[i] {
			t.Fatalf("%s: chunk %d is %+v, want %+v, the clean run's", name, i, c, ref[i])
		}
	}
}

// checkClean fails t unless got is the clean run ref, chunk for chunk.
func checkClean(t *testing.T, name string, got, ref []carver.Chunk) {
	t.Helper()

	checkPrefix(t, name, got, ref)
	if len(got) != len(ref) {
		t.Fatalf("%s: %d chunks, want the clean run's %d", name, len(got), len(ref))
	}
}

// emit failing at the third chunk stops Cut with that error, unwrapped, after
// two chunks; consumed counts those two and not the refused one, so a retry
// from consumed re-offers the refused chunk's bytes.
func TestCutStopsOnEmitsError(t *testing.T) {
	s := settings64K(t, [32]byte{0: 1})
	data := carvetest.Bytes(carvetest.Random, 3, 8*s.Max())
	ref := mustCut(t, bytes.NewReader(data), 0, s, s.Max())
	if len(ref) < 3 {
		t.Fatalf("the clean run cut %d chunks, want at least 3", len(ref))
	}

	var got []carver.Chunk
	consumed, err := carve.Cut(bytes.NewReader(data), 0, s, make([]byte, s.Max()), true, func(c carver.Chunk, _ []byte) error {
		got = append(got, c)
		if len(got) == 3 {
			return errPlanted
		}

		return nil
	})
	if err != errPlanted {
		t.Fatalf("Cut with emit failing at chunk 3: err %v, want the planted error itself", err)
	}
	if !slices.Equal(got, ref[:3]) {
		t.Fatalf("emit failing at chunk 3: emit saw %v, want the clean run's first 3, %v", got, ref[:3])
	}
	if want := int64(ref[0].Length) + int64(ref[1].Length); consumed != want {
		t.Fatalf("emit failing at chunk 3: consumed %d, want %d, the two chunks emit accepted", consumed, want)
	}
}

// A reader returning bytes with an error stops Cut before those bytes are cut,
// and the error comes back unwrapped: at the first byte, the first fill's last
// byte, the second fill's first and middle bytes, and the stretch's last byte.
// Every other offset is the fault sweep's. One-byte reads make the byte that
// comes with the error the last one served, so no chunk may reach it. Whole
// reads that fill the buffer, the first fill and the refill after the first
// chunk, bring Max bytes into view with the error, so a Cut that cut them
// before returning it would end a chunk past where that read began.
func TestCutStopsBeforeBytesThatCameWithAnError(t *testing.T) {
	s := settings64K(t, [32]byte{0: 1})
	data := carvetest.Bytes(carvetest.Random, 5, 4*s.Max())
	ref := mustCut(t, bytes.NewReader(data), 0, s, s.Max())

	for _, n := range []int64{1, int64(s.Max()), int64(s.Max()) + 1, int64(s.Max()) + int64(ref[0].Length)/2, int64(len(data))} {
		r := iotest.OneByteReader(&failAt{r: bytes.NewReader(data), n: n, err: errPlanted})
		got, err := cut(t, r, 0, s, s.Max())
		if err != errPlanted {
			t.Fatalf("a reader failing with byte %d: err %v, want the planted error itself", n-1, err)
		}
		checkPrefix(t, fmt.Sprintf("a reader failing with byte %d", n-1), got, ref)
		if len(got) > 0 {
			if last := got[len(got)-1]; last.Offset+int64(last.Length) > n-1 {
				t.Fatalf("a reader failing with byte %d: a chunk ends at %d, past the bytes served before the error", n-1, last.Offset+int64(last.Length))
			}
		}
	}
	for _, tc := range []struct {
		name     string
		n, begin int64
	}{
		{"the first fill", int64(s.Max()), 0},
		{"the refill after the first chunk", int64(s.Max()) + int64(ref[0].Length), int64(s.Max())},
	} {
		got, err := cut(t, &failAt{r: bytes.NewReader(data), n: tc.n, err: errPlanted}, 0, s, s.Max())
		if err != errPlanted {
			t.Fatalf("a reader failing on %s: err %v, want the planted error itself", tc.name, err)
		}
		checkPrefix(t, "a reader failing on "+tc.name, got, ref)
		if len(got) > 0 {
			if last := got[len(got)-1]; last.Offset+int64(last.Length) > tc.begin {
				t.Fatalf("a reader failing on %s: a chunk ends at %d, past %d, where the failing read began", tc.name, last.Offset+int64(last.Length), tc.begin)
			}
		}
	}
}

// Readers that are legal but awkward cut as a whole read does: one byte per
// call, half the room per call, and the last bytes handed over with io.EOF,
// which must be cut, not dropped.
func TestCutAwkwardReadersGiveTheCleanRun(t *testing.T) {
	s := settings64K(t, [32]byte{0: 1})
	data := carvetest.Bytes(carvetest.Random, 9, 4*s.Max()+12345)
	ref := mustCut(t, bytes.NewReader(data), 0, s, s.Max())

	for _, tc := range []struct {
		name string
		r    func(io.Reader) io.Reader
	}{
		{"OneByteReader", iotest.OneByteReader},
		{"HalfReader", iotest.HalfReader},
		{"DataErrReader", iotest.DataErrReader},
	} {
		checkClean(t, tc.name, mustCut(t, tc.r(bytes.NewReader(data)), 0, s, s.Max()), ref)
	}
}

// A reader that fails after its data, or at its second read, has its error
// returned as it came, never wrapped or taken for the end.
func TestCutReturnsTheReadersError(t *testing.T) {
	s := settings64K(t, [32]byte{0: 1})
	data := carvetest.Bytes(carvetest.Random, 11, 3*s.Max())
	ref := mustCut(t, bytes.NewReader(data), 0, s, s.Max())

	for _, tc := range []struct {
		name string
		r    io.Reader
		want error
	}{
		{"MultiReader then ErrReader", io.MultiReader(bytes.NewReader(data), iotest.ErrReader(errPlanted)), errPlanted},
		{"TimeoutReader", iotest.TimeoutReader(bytes.NewReader(data)), iotest.ErrTimeout},
	} {
		got, err := cut(t, tc.r, 0, s, s.Max())
		if err != tc.want {
			t.Errorf("%s: err %v, want %v itself", tc.name, err, tc.want)
		}
		checkPrefix(t, tc.name, got, ref)
	}
}

// A reader returning no bytes and no error is not the end: 99 such reads in a
// row and then its data give the clean run, and so do 99 before every piece
// of a stretch served in pieces that straddle the refills, since a read with
// bytes ends the run, and so do 99 right before the end, alone or behind the
// data, since io.EOF is the end however many empty reads came before it; 100
// in a row fail Cut with io.ErrNoProgress rather than spin on it, before the
// first byte or at a refill with chunks already delivered.
func TestCutBoundsEmptyReads(t *testing.T) {
	s := settings64K(t, [32]byte{0: 1})
	data := carvetest.Bytes(carvetest.Random, 13, 3*s.Max())
	ref := mustCut(t, bytes.NewReader(data), 0, s, s.Max())

	checkClean(t, "99 empty reads", mustCut(t, &stall{r: bytes.NewReader(data), n: 99}, 0, s, s.Max()), ref)

	var pieces []io.Reader
	for p := data; len(p) > 0; {
		k := min(len(p), 10007)
		pieces = append(pieces, &stall{r: bytes.NewReader(p[:k]), n: 99})
		p = p[k:]
	}
	checkClean(t, fmt.Sprintf("99 empty reads before each of %d pieces", len(pieces)), mustCut(t, io.MultiReader(pieces...), 0, s, s.Max()), ref)

	checkClean(t, "99 empty reads before the end", mustCut(t, io.MultiReader(bytes.NewReader(data), &stall{r: bytes.NewReader(nil), n: 99}), 0, s, s.Max()), ref)
	if got := mustCut(t, &stall{r: bytes.NewReader(nil), n: 99}, 0, s, s.Max()); len(got) != 0 {
		t.Errorf("99 empty reads and then the end: %d chunks, want none", len(got))
	}

	got, err := cut(t, &stall{r: bytes.NewReader(data), n: 100}, 0, s, s.Max())
	if err != io.ErrNoProgress || len(got) != 0 {
		t.Errorf("100 empty reads: %d chunks and %v, want none and io.ErrNoProgress", len(got), err)
	}

	// The first fill reads Max bytes and cuts one chunk; its refill then
	// meets the stall. cut checks consumed against the chunks emitted.
	got, err = cut(t, io.MultiReader(bytes.NewReader(data[:s.Max()]), &stall{r: bytes.NewReader(data[s.Max():]), n: 100}), 0, s, s.Max())
	if err != io.ErrNoProgress {
		t.Errorf("100 empty reads at the first refill: err %v, want io.ErrNoProgress", err)
	}
	checkPrefix(t, "100 empty reads at the first refill", got, ref)
	if len(got) != 1 {
		t.Errorf("100 empty reads at the first refill: %d chunks, want 1, the clean run's first", len(got))
	}
}

// decision: the fault sweep's size is set by this flag, never by
// testing.Short(): not every run that checks a change passes -short, so a
// sweep keyed on it would run at full size under the race detector there and
// exceed the run's timeout. Without the flag the sweep fails the reader at its
// first read, one byte before, at and after every chunk end and every refill,
// and at 256 seeded offsets; with it, at every offset of the stretch. The flag
// exists in this package's test binary alone, so a run that sets it names this
// package only, and it needs a -timeout above go test's default 10m: the full
// sweep takes close to that without the race detector on a fast machine. Key the size on testing.Short() instead if every such run passes
// -short, or if the full sweep fits their timeout under the race detector.
var sweepFull = flag.Bool("carver.sweep-full", false, "run the carver's fault sweep at every byte offset; pass -timeout 55m, since it runs close to the default 10m")

// sweepCut is one Cut over r at base 0 through buf that fails emit at chunk
// failAtChunk, counted from 1 (0: never), checking that each chunk handed to
// emit holds data's bytes at its offset.
func sweepCut(t *testing.T, name string, data []byte, r io.Reader, s carver.Settings, buf []byte, failAtChunk int) ([]carver.Chunk, int64, error) {
	t.Helper()

	var got []carver.Chunk
	consumed, err := carve.Cut(r, 0, s, buf, true, func(c carver.Chunk, p []byte) error {
		end := c.Offset + int64(c.Length)
		if c.Offset < 0 || end > int64(len(data)) {
			t.Fatalf("%s: chunk %+v lies outside the stretch's [0, %d)", name, c, len(data))
		}
		if !bytes.Equal(p, data[c.Offset:end]) {
			t.Fatalf("%s: chunk %+v: emit was handed %d bytes unequal to the stretch's [%d, %d)", name, c, len(p), c.Offset, end)
		}
		got = append(got, c)
		if len(got) == failAtChunk {
			return errPlanted
		}

		return nil
	})

	return got, consumed, err
}

// sweepOffsets is where the reduced sweep fails the reader: at 0, its first
// read failing with no bytes, one byte before, at and after every chunk end of
// ref and every refill point, and 256 offsets from a fixed seed, within [0, n]. Through a buffer of Max bytes Cut refills
// before every chunk, reading until Max bytes past the chunk's start are held,
// so the refill points are each chunk's start plus Max.
func sweepOffsets(ref []carver.Chunk, s carver.Settings, n int64) []int64 {
	out := []int64{0}
	for _, c := range ref {
		for _, a := range []int64{c.Offset + int64(c.Length), c.Offset + int64(s.Max())} {
			for d := int64(-1); d <= 1; d++ {
				if a+d <= n {
					out = append(out, a+d)
				}
			}
		}
	}
	rng := rand.New(rand.NewPCG(19, 23))
	for range 256 {
		out = append(out, rng.Int64N(n+1))
	}
	slices.Sort(out)

	return slices.Compact(out)
}

// maxReducedOffsets caps the reduced sweep, so the raced runs without
// -carver.sweep-full never take the full sweep's every offset.
const maxReducedOffsets = 1024

// The fault sweep of RFC 2 §10.3, over 640 KiB of Random at the smallest
// Target through a buffer of Max bytes: about ten chunks and ten refills.
// The reader fails having served n bytes, the last of them handed over with
// the error, for each n of sweepOffsets, or for every n with
// -carver.sweep-full. Cut must stop before the bytes that came with the
// error, so it delivers exactly the clean chunks whose fill completed before
// them, those starting more than Max bytes before n: a part-built chunk
// handed over short, a chunk cut from the bytes the error came with, or an
// error lost at the read that fills the buffer, fails at its offset. emit
// then fails at every chunk, and Cut delivers the clean run up to that chunk.
// After each failure a retry through the same buffer gives the clean run, so
// nothing a failed call leaves in the buffer changes a later cut.
func TestFaultSweep(t *testing.T) {
	s := settings64K(t, [32]byte{0: 1})
	// The carver-fault-sweep suite counts this stretch's offsets, 640<<10 + 1, in the log
	// line below: change its 655361 with the size.
	data := carvetest.Bytes(carvetest.Random, 17, 640<<10)
	buf := make([]byte, s.Max())

	ref, _, err := sweepCut(t, "the clean run", data, bytes.NewReader(data), s, buf, 0)
	if err != nil || len(ref) < 8 {
		t.Fatalf("the clean run: %d chunks and %v, want at least 8 and no error", len(ref), err)
	}

	retry := func(name string) {
		t.Helper()
		got, _, err := sweepCut(t, name+", the retry", data, bytes.NewReader(data), s, buf, 0)
		if err != nil {
			t.Fatalf("%s, the retry: err %v, want nil", name, err)
		}
		checkClean(t, name+", the retry", got, ref)
	}

	offsets := sweepOffsets(ref, s, int64(len(data)))
	if *sweepFull {
		offsets = offsets[:0]
		for n := range int64(len(data)) + 1 {
			offsets = append(offsets, n)
		}
	} else if len(offsets) > maxReducedOffsets {
		t.Fatalf("the reduced sweep has %d offsets, want at most %d of the %d a full sweep takes", len(offsets), maxReducedOffsets, len(data)+1)
	}

	for _, n := range offsets {
		name := fmt.Sprintf("the reader failing having served %d bytes", n)
		got, consumed, err := sweepCut(t, name, data, &failAt{r: bytes.NewReader(data), n: n, err: errPlanted}, s, buf, 0)
		if err != errPlanted {
			t.Fatalf("%s: err %v, want the planted error itself", name, err)
		}
		// The byte at n-1 came with the error, so only chunks with Max bytes
		// in view before it are cut.
		want := ref[:heldAt(ref, 0, n-1, s)]
		checkClean(t, name, got, want)
		if w := sum(want); consumed != w {
			t.Fatalf("%s: consumed %d, want %d, the chunks emit accepted", name, consumed, w)
		}
		retry(name)
	}

	for i := 1; i <= len(ref); i++ {
		name := fmt.Sprintf("emit failing at chunk %d", i)
		got, consumed, err := sweepCut(t, name, data, bytes.NewReader(data), s, buf, i)
		if err != errPlanted {
			t.Fatalf("%s: err %v, want the planted error itself", name, err)
		}
		checkClean(t, name, got, ref[:i])
		if want := ref[i-1].Offset; consumed != want {
			t.Fatalf("%s: consumed %d, want %d, the chunks emit accepted", name, consumed, want)
		}
		retry(name)
	}
	t.Logf("%d reader failures and %d emit failures, each with a retry", len(offsets), len(ref))
}

// sum is how many bytes chunks covers.
func sum(chunks []carver.Chunk) int64 {
	var n int64
	for _, c := range chunks {
		n += int64(c.Length)
	}

	return n
}
