package integration

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// The workloads of the target sweep (RFC 2 Appendix C, "Input"): seeded
// operation lists over the pinned corpus, the same on every run. A workload
// names its bytes rather than holding them, so no file is ever in memory: an
// operation's bytes come from a corpus file at an offset, or from the seeded
// stream at an offset, and the stream's offsets never repeat within a run, so
// the only repetition the sweep writes is the workload's own (RFC 2 §9.1).

// The corpus files the workloads read, at their place under the corpus
// directory (kind/name).
const (
	corpusRelease = "source/linux-6.6-git.tar"
	corpusNext    = "source/linux-6.6.1-git.tar"
	corpusImage   = "vm/debian-12-genericcloud-amd64.raw"
	corpusFilm    = "media/big-buck-bunny-1080p.mp4"
)

const (
	pageSize      = 4 << 10
	pagesPerRound = 256
	insertCount   = 64
	insertLen     = 100
	appendWrite   = 64 << 10
	appendStep    = 16 << 20 // the clock steps by a quarter of offload.max_age each time this many bytes are appended
	rounds        = 16
)

// op writes Len bytes at Off in the workload's file. They are Corpus's bytes
// from From, or, with Corpus empty, the seeded stream's from From.
type op struct {
	Off, Len int64
	Corpus   string
	From     int64
	Step     bool // once written, the clock is advanced by a quarter of offload.max_age
}

// phase is what the sweep writes between two offloads: its operations, and
// the file's length once they are written, to which the file is truncated.
type phase struct {
	Ops  []op
	Size int64
}

// workload is one row of the sweep's input. Base, unless empty, is written
// whole and offloaded first (phase 0, the original); then each phase in
// turn, each offloaded before the next.
//
// ponytail: each phase's edits land as one burst before offload, so passes
// coalesce neighbouring edits that a slower writer would offer apart. Replace
// the schedule with a trace-driven one once a trace of a real workload exists.
type workload struct {
	Name   string
	Seed   uint64
	Base   string
	Phases []phase
}

// nextRelease writes the next release over the tree from offset 0, truncated
// to its length. It draws nothing, so it takes no seed.
func nextRelease(nextLen int64) workload {
	return workload{Name: workloadRelease, Base: corpusRelease, Phases: []phase{{
		Ops:  []op{{Off: 0, Len: nextLen, Corpus: corpusNext}},
		Size: nextLen,
	}}}
}

// pages overwrites 256 distinct 4 KiB-aligned pages of the VM image, chosen
// by the seed, each with fresh seeded bytes.
func pages(seed uint64, imageLen int64) workload {
	w := workload{Name: workloadPages, Seed: seed, Base: corpusImage}
	w.Phases = overwriteRounds(seed, imageLen, 1)

	return w
}

// sustained is sixteen rounds of 256 pages, each offloaded before the next.
// Each round draws its own pages, so a page may be overwritten in more than
// one round, each time with bytes no other round wrote.
func sustained(seed uint64, imageLen int64) workload {
	w := workload{Name: workloadSustained, Seed: seed, Base: corpusImage}
	w.Phases = overwriteRounds(seed, imageLen, rounds)

	return w
}

// overwriteRounds draws n rounds of distinct whole pages inside imageLen, the
// seeded stream read on from one page to the next and one round to the next.
func overwriteRounds(seed uint64, imageLen int64, n int) []phase {
	whole := imageLen / pageSize
	if whole < pagesPerRound {
		panic(fmt.Sprintf("overwriteRounds: an image of %d bytes holds %d whole pages, fewer than %d", imageLen, whole, pagesPerRound))
	}

	r := rand.New(rand.NewPCG(seed, 0))
	phases := make([]phase, n)

	var stream int64
	for i := range phases {
		drawn := make(map[int64]bool, pagesPerRound)
		ops := make([]op, 0, pagesPerRound)

		for len(ops) < pagesPerRound {
			p := r.Int64N(whole)
			if drawn[p] {
				continue
			}

			drawn[p] = true
			ops = append(ops, op{Off: p * pageSize, Len: pageSize, From: stream})
			stream += pageSize
		}

		phases[i] = phase{Ops: ops, Size: imageLen}
	}

	return phases
}

// inserts inserts 100 fresh seeded bytes at each of 64 distinct offsets inside
// the tree, chosen by the seed, and writes the edited file once, as an editor
// saves it: from the first insertion point to its end. Each insertion goes
// before the original byte at its offset.
func inserts(seed uint64, baseLen int64) workload {
	if baseLen < insertCount {
		panic(fmt.Sprintf("inserts: a file of %d bytes has fewer than %d offsets", baseLen, insertCount))
	}

	r := rand.New(rand.NewPCG(seed, 0))
	drawn := make(map[int64]bool, insertCount)
	at := make([]int64, 0, insertCount)

	for len(at) < insertCount {
		p := r.Int64N(baseLen)
		if !drawn[p] {
			drawn[p] = true
			at = append(at, p)
		}
	}

	slices.Sort(at)

	ops := make([]op, 0, 2*insertCount)
	for i, p := range at {
		end := baseLen
		if i+1 < len(at) {
			end = at[i+1]
		}

		shift := int64(i) * insertLen
		ops = append(ops,
			op{Off: p + shift, Len: insertLen, From: shift},
			op{Off: p + shift + insertLen, Len: end - p, Corpus: corpusRelease, From: p})
	}

	return workload{Name: workloadInserts, Seed: seed, Base: corpusRelease, Phases: []phase{{
		Ops:  ops,
		Size: baseLen + insertCount*insertLen,
	}}}
}

// streamingAppend appends the film to an empty file in 64 KiB writes, the
// clock stepped after every 16 MiB, so the age trigger fires mid-stream. It
// has no original, and draws nothing.
func streamingAppend(filmLen int64) workload {
	ops := make([]op, 0, (filmLen+appendWrite-1)/appendWrite)
	for off := int64(0); off < filmLen; off += appendWrite {
		n := min(appendWrite, filmLen-off)
		ops = append(ops, op{Off: off, Len: n, Corpus: corpusFilm, From: off, Step: (off+n)%appendStep == 0})
	}

	return workload{Name: workloadAppend, Phases: []phase{{Ops: ops, Size: filmLen}}}
}

// open returns a reader of o's bytes, read lazily: the corpus file's section
// under dir, or the seeded stream's.
func (w workload) open(dir string, o op) (io.ReadCloser, error) {
	if o.Corpus == "" {
		return io.NopCloser(io.LimitReader(seededAt(w.Name, w.Seed, o.From), o.Len)), nil
	}

	f, err := os.Open(filepath.Join(dir, filepath.FromSlash(o.Corpus)))
	if err != nil {
		return nil, err
	}

	return struct {
		io.Reader
		io.Closer
	}{io.NewSectionReader(f, o.From, o.Len), f}, nil
}

// seededAt is a workload's seeded stream from offset off: AES-CTR's keystream
// under a key derived from the workload's name and seed, so no two workloads
// share a stream, and any offset can be read without the bytes before it.
func seededAt(name string, seed uint64, off int64) io.Reader {
	key := sha256.Sum256(binary.BigEndian.AppendUint64([]byte(name), seed))

	block, err := aes.NewCipher(key[:])
	if err != nil {
		panic(err) // a 32-byte key is always valid
	}

	var iv [aes.BlockSize]byte
	binary.BigEndian.PutUint64(iv[8:], uint64(off/aes.BlockSize))

	s := cipher.StreamReader{S: cipher.NewCTR(block, iv[:]), R: zeroReader{}}
	if _, err := io.CopyN(io.Discard, s, off%aes.BlockSize); err != nil {
		panic(err) // a zero reader never fails
	}

	return s
}

// zeroReader reads zeros without end, so a CTR stream over it is the bare
// keystream.
type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

// The lengths the tests draw against: about the sizes of the corpus files,
// whose exact lengths the sweep reads from the files themselves.
const (
	testImageLen = 2 << 30
	testTreeLen  = 1_400_000_000
	testFilmLen  = 276_134_947
)

// seededWorkloads are the workloads that draw from a seed, at the given seed.
func seededWorkloads(seed uint64) []workload {
	return []workload{pages(seed, testImageLen), inserts(seed, testTreeLen), sustained(seed, testImageLen)}
}

// seededBytes reads every seeded operation of w, in order, from the stream.
func seededBytes(t *testing.T, w workload) [][]byte {
	t.Helper()

	var out [][]byte

	for _, p := range w.Phases {
		for _, o := range p.Ops {
			if o.Corpus != "" {
				continue
			}

			rc, err := w.open("", o)
			if err != nil {
				t.Fatalf("%s: opening the seeded op at %d: %v", w.Name, o.Off, err)
			}

			b, err := io.ReadAll(rc)
			if err != nil || int64(len(b)) != o.Len {
				t.Fatalf("%s: the seeded op at %d read %d bytes, err %v, want %d", w.Name, o.Off, len(b), err, o.Len)
			}

			out = append(out, b)
		}
	}

	return out
}

// One seed gives the same operations and bytes on every run; another seed
// gives other offsets.
func TestWorkloadSeedRepeats(t *testing.T) {
	for i, w := range seededWorkloads(7) {
		again, other := seededWorkloads(7)[i], seededWorkloads(8)[i]

		if !slices.EqualFunc(w.Phases, again.Phases, func(a, b phase) bool { return a.Size == b.Size && slices.Equal(a.Ops, b.Ops) }) {
			t.Errorf("%s: two runs of seed 7 gave different operations", w.Name)
		}

		if !slices.EqualFunc(seededBytes(t, w), seededBytes(t, again), slices.Equal) {
			t.Errorf("%s: two runs of seed 7 gave different bytes", w.Name)
		}

		if slices.Equal(offsets(w), offsets(other)) {
			t.Errorf("%s: seeds 7 and 8 gave the same offsets, want the seed to choose them", w.Name)
		}

		if slices.EqualFunc(seededBytes(t, w), seededBytes(t, other), slices.Equal) {
			t.Errorf("%s: seeds 7 and 8 gave the same bytes, want the seed to choose them", w.Name)
		}
	}
}

func offsets(w workload) []int64 {
	var out []int64

	for _, p := range w.Phases {
		for _, o := range p.Ops {
			out = append(out, o.Off)
		}
	}

	return out
}

// Each round writes 256 distinct whole pages inside the image, so a draw with
// replacement, which writes fewer, or a page past the image fails.
func TestWorkloadPages(t *testing.T) {
	for _, w := range []workload{pages(7, testImageLen), sustained(7, testImageLen)} {
		want := 1
		if w.Name == workloadSustained {
			want = rounds
		}

		if len(w.Phases) != want {
			t.Fatalf("%s: %d rounds, want %d", w.Name, len(w.Phases), want)
		}

		for r, p := range w.Phases {
			seen := map[int64]bool{}

			for _, o := range p.Ops {
				if o.Off%pageSize != 0 || o.Len != pageSize || o.Off+o.Len > testImageLen || o.Corpus != "" {
					t.Errorf("%s round %d: op at %d of %d bytes from %q, want a seeded 4 KiB page inside %d bytes", w.Name, r, o.Off, o.Len, o.Corpus, int64(testImageLen))
				}

				seen[o.Off] = true
			}

			if len(seen) != pagesPerRound || p.Size != testImageLen {
				t.Errorf("%s round %d: %d distinct pages, size %d; want %d pages and the image's %d bytes", w.Name, r, len(seen), p.Size, pagesPerRound, int64(testImageLen))
			}
		}
	}
}

// No seeded buffer is emitted twice in a run (RFC 2 §9.1): every seeded
// operation of every workload at one seed is hashed and compared with every
// other, so a load generator that reuses a buffer fails.
func TestWorkloadSeededBytesNeverRepeat(t *testing.T) {
	seen := map[[32]byte]string{}

	for _, w := range seededWorkloads(7) {
		for i, b := range seededBytes(t, w) {
			at := fmt.Sprintf("%s op %d", w.Name, i)

			h := sha256.Sum256(b)
			if prev, ok := seen[h]; ok {
				t.Fatalf("%s repeats the seeded bytes of %s", at, prev)
			}

			seen[h] = at
		}
	}
}

// The inserted file is the tree with 100 seeded bytes before each of 64
// distinct offsets inside it, written from the first insertion point to its
// end with no gap or overlap; an insert past the end, or a file the
// operations do not tile, fails.
func TestWorkloadInserts(t *testing.T) {
	w := inserts(7, testTreeLen)
	p := w.Phases[0]

	if p.Size != testTreeLen+insertCount*insertLen {
		t.Fatalf("inserted file: %d bytes, want %d", p.Size, testTreeLen+insertCount*insertLen)
	}

	var seeded int

	next := p.Ops[0].Off // the first insertion point
	from := next         // where the tree's bytes resume

	for i, o := range p.Ops {
		if o.Off != next {
			t.Fatalf("op %d at %d, want %d: the operations leave a gap or overlap", i, o.Off, next)
		}

		switch o.Corpus {
		case "":
			seeded++

			if o.Len != insertLen || o.From != int64(seeded-1)*insertLen {
				t.Errorf("insert %d: %d bytes from stream offset %d, want %d from %d", seeded, o.Len, o.From, insertLen, (seeded-1)*insertLen)
			}

			if from >= testTreeLen {
				t.Errorf("insert %d before tree offset %d, want it inside the %d-byte tree", seeded, from, int64(testTreeLen))
			}
		case corpusRelease:
			if o.From != from || o.Len <= 0 {
				t.Errorf("op %d copies %d tree bytes from %d, want them from %d", i, o.Len, o.From, from)
			}

			from += o.Len
		default:
			t.Errorf("op %d reads %s, want the tree or the stream", i, o.Corpus)
		}

		next += o.Len
	}

	if seeded != insertCount || from != testTreeLen || next != p.Size {
		t.Errorf("%d inserts, tree copied to %d, file written to %d; want %d, %d and %d", seeded, from, next, insertCount, int64(testTreeLen), p.Size)
	}
}

// The next release replaces the tree whole, from offset 0 to its own length.
func TestWorkloadNextRelease(t *testing.T) {
	w := nextRelease(testTreeLen + 1)

	want := []phase{{Ops: []op{{Len: testTreeLen + 1, Corpus: corpusNext}}, Size: testTreeLen + 1}}
	if w.Base != corpusRelease || len(w.Phases) != 1 || !slices.Equal(w.Phases[0].Ops, want[0].Ops) || w.Phases[0].Size != want[0].Size {
		t.Errorf("next release: base %q, phases %+v; want base %q and %+v", w.Base, w.Phases, corpusRelease, want)
	}
}

// The append writes the film in order in 64 KiB writes, the last one short,
// and steps the clock where the bytes appended reach each multiple of 16 MiB,
// and nowhere else.
func TestWorkloadStreamingAppend(t *testing.T) {
	w := streamingAppend(testFilmLen)

	if w.Base != "" || len(w.Phases) != 1 || w.Phases[0].Size != testFilmLen {
		t.Fatalf("streaming append: base %q, %d phases; want no base and one phase of %d bytes", w.Base, len(w.Phases), testFilmLen)
	}

	var at int64

	var steps []int64

	for i, o := range w.Phases[0].Ops {
		if o.Off != at || o.From != at || o.Corpus != corpusFilm || o.Len != min(appendWrite, testFilmLen-at) {
			t.Fatalf("op %d: %d bytes of %s from %d at %d, want %d of the film from %d at %d", i, o.Len, o.Corpus, o.From, o.Off, min(appendWrite, testFilmLen-at), at, at)
		}

		at += o.Len
		if o.Step {
			steps = append(steps, at)
		}
	}

	var want []int64
	for s := int64(appendStep); s <= testFilmLen; s += appendStep {
		want = append(want, s)
	}

	if at != testFilmLen || !slices.Equal(steps, want) {
		t.Errorf("appended %d bytes, clock steps after %v; want %d and %v", at, steps, testFilmLen, want)
	}
}

// open reads a corpus operation's section of the file, lazily, and a seeded
// one from the stream at its offset: the stream read from an offset is the
// same bytes as read from 0 and skipped to it.
func TestWorkloadOpen(t *testing.T) {
	dir := t.TempDir()
	content := []byte("0123456789abcdef")

	if err := os.MkdirAll(filepath.Join(dir, "media"), 0o755); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(dir, filepath.FromSlash(corpusFilm)), content, 0o644); err != nil {
		t.Fatal(err)
	}

	w := workload{Name: workloadPages, Seed: 7}
	read := func(o op) []byte {
		rc, err := w.open(dir, o)
		if err != nil {
			t.Fatalf("open %+v: %v", o, err)
		}

		defer func() { _ = rc.Close() }()

		b, err := io.ReadAll(rc)
		if err != nil {
			t.Fatalf("read %+v: %v", o, err)
		}

		return b
	}

	if got := read(op{Len: 5, Corpus: corpusFilm, From: 3}); string(got) != "34567" {
		t.Errorf("corpus op: %q, want %q", got, "34567")
	}

	whole := read(op{Len: 100})
	if got := read(op{Len: 37, From: 21}); !slices.Equal(got, whole[21:58]) {
		t.Errorf("seeded op from 21: %x, want the stream's bytes 21 to 58, %x", got, whole[21:58])
	}
}
