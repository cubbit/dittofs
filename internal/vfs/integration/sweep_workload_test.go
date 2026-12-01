package integration

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/pkg/carver/corpus"
)

// The workloads of the target sweep (RFC 2 Appendix C, "Input"): seeded
// operation lists over the pinned corpus, the same on every run. A workload
// names its bytes rather than holding them, so no file is ever in memory: an
// operation's bytes come from a corpus file at an offset, or from the
// workload's seeded stream at an offset, and the stream's ranges never overlap
// within a workload, so the only repetition the sweep writes is the
// workload's own (RFC 2 §9.1).

// The corpus files the workloads read, at their place under the corpus
// directory (kind/name).
const (
	corpusRelease = "source/linux-6.6-git.tar"
	corpusNext    = "source/linux-6.6.1-git.tar"
	corpusImage   = "vm/debian-12-genericcloud-amd64.raw"
	corpusFilm    = "media/big-buck-bunny-1080p.mp4"
)

const (
	sweepPage        = 4 << 10
	sweepPages       = 256 // pages a round overwrites
	sweepRounds      = 16  // rounds of the sustained overwrites
	sweepInserts     = 64
	sweepInsertLen   = 100
	sweepAppendWrite = 64 << 10
	sweepAppendStep  = 16 << 20 // the clock steps by a quarter of offload.max_age each time this many bytes are appended
)

// The append steps the clock after the write that ends on a multiple of
// sweepAppendStep, so each step must end a write.
var _ [0]struct{} = [sweepAppendStep % sweepAppendWrite]struct{}{}

// sweepOp is a range of the workload's file, Len bytes at Off: Corpus's bytes
// from From, or, with Corpus empty, the seeded stream's from From. A caller
// writes it in pieces of its own choosing, and advances the clock by a
// quarter of offload.max_age once its last piece is written when Step is set.
// The streaming append's operations are its 64 KiB writes.
type sweepOp struct {
	Off, Len int64
	Corpus   string
	From     int64
	Step     bool
}

// sweepPhase is what the sweep writes between two offloads: its operations,
// and the file's length once they are written, to which the file is
// truncated. A held phase is written with offload dispatch held and released
// once its last write returns, so it lands as one burst.
type sweepPhase struct {
	Ops  []sweepOp
	Size int64
	Held bool
}

// sweepWorkload is one row of the sweep's input, its phases written in turn,
// each offloaded before the next. Phase 0 is the original, written whole; the
// report counts what the later phases add. The streaming append has no
// original, so its phase 0 is empty.
//
// ponytail: each phase's edits land as one burst before offload, so passes
// coalesce neighbouring edits that a slower writer would offer apart. Replace
// the schedule with a trace-driven one once a trace of a real workload exists.
type sweepWorkload struct {
	Name   string
	Seed   uint64
	Phases []sweepPhase
}

// original is phase 0 when it is a corpus file written whole.
func original(corpus string, n int64) sweepPhase {
	return sweepPhase{Ops: []sweepOp{{Len: n, Corpus: corpus}}, Size: n, Held: true}
}

// nextRelease writes the next release over the tree from offset 0, truncated
// to its length. It draws nothing, so it takes no seed.
func nextRelease(treeLen, nextLen int64) sweepWorkload {
	return sweepWorkload{Name: workloadRelease, Phases: []sweepPhase{
		original(corpusRelease, treeLen),
		{Ops: []sweepOp{{Len: nextLen, Corpus: corpusNext}}, Size: nextLen, Held: true},
	}}
}

// pages overwrites 256 distinct 4 KiB-aligned pages of the VM image, chosen
// by the seed, each with fresh seeded bytes.
func pages(seed uint64, imageLen int64) sweepWorkload {
	return sweepWorkload{Name: workloadPages, Seed: seed, Phases: overwriteRounds(drawer(workloadPages, seed), imageLen, 1)}
}

// sustained is sixteen rounds of 256 pages, each offloaded before the next.
// Each round draws its own pages, so a page may be overwritten in more than
// one round, each time with bytes no other round wrote.
func sustained(seed uint64, imageLen int64) sweepWorkload {
	return sweepWorkload{Name: workloadSustained, Seed: seed, Phases: overwriteRounds(drawer(workloadSustained, seed), imageLen, sweepRounds)}
}

// drawer is a workload's seeded source of offsets, keyed by its name as its
// byte stream is, so two workloads at one seed draw apart.
func drawer(name string, seed uint64) *rand.Rand {
	key := sha256.Sum256([]byte(name))
	return rand.New(rand.NewPCG(seed, binary.BigEndian.Uint64(key[:8])))
}

// overwriteRounds is the image whole, then n rounds of distinct whole pages
// inside it, drawn from r, the seeded stream read on from one page to the next
// and one round to the next.
func overwriteRounds(r *rand.Rand, imageLen int64, n int) []sweepPhase {
	whole := imageLen / sweepPage
	if whole < sweepPages {
		panic(fmt.Sprintf("overwriteRounds: an image of %d bytes holds %d whole pages, fewer than %d", imageLen, whole, sweepPages))
	}

	phases := []sweepPhase{original(corpusImage, imageLen)}

	var stream int64
	for range n {
		drawn := make(map[int64]bool, sweepPages)
		ops := make([]sweepOp, 0, sweepPages)

		for len(ops) < sweepPages {
			p := r.Int64N(whole)
			if drawn[p] {
				continue
			}

			drawn[p] = true
			ops = append(ops, sweepOp{Off: p * sweepPage, Len: sweepPage, From: stream})
			stream += sweepPage
		}

		phases = append(phases, sweepPhase{Ops: ops, Size: imageLen, Held: true})
	}

	return phases
}

// inserts inserts 100 fresh seeded bytes at each of 64 distinct offsets inside
// the tree, chosen by the seed, and writes the edited file once, as an editor
// saves it: from the first insertion point to its end. Each insertion goes
// before the original byte at its offset.
func inserts(seed uint64, treeLen int64) sweepWorkload {
	if treeLen < sweepInserts {
		panic(fmt.Sprintf("inserts: a file of %d bytes has fewer than %d offsets", treeLen, sweepInserts))
	}

	r := drawer(workloadInserts, seed)
	drawn := make(map[int64]bool, sweepInserts)
	at := make([]int64, 0, sweepInserts)

	for len(at) < sweepInserts {
		p := r.Int64N(treeLen)
		if !drawn[p] {
			drawn[p] = true
			at = append(at, p)
		}
	}

	slices.Sort(at)

	ops := make([]sweepOp, 0, 2*sweepInserts)
	for i, p := range at {
		end := treeLen
		if i+1 < len(at) {
			end = at[i+1]
		}

		shift := int64(i) * sweepInsertLen
		ops = append(ops,
			sweepOp{Off: p + shift, Len: sweepInsertLen, From: shift},
			sweepOp{Off: p + shift + sweepInsertLen, Len: end - p, Corpus: corpusRelease, From: p})
	}

	return sweepWorkload{Name: workloadInserts, Seed: seed, Phases: []sweepPhase{
		original(corpusRelease, treeLen),
		{Ops: ops, Size: treeLen + sweepInserts*sweepInsertLen, Held: true},
	}}
}

// streamingAppend appends the film to an empty file in 64 KiB writes, not
// held, the clock stepped after every 16 MiB, so the age trigger fires
// mid-stream. It has no original, and draws nothing.
func streamingAppend(filmLen int64) sweepWorkload {
	ops := make([]sweepOp, 0, (filmLen+sweepAppendWrite-1)/sweepAppendWrite)
	for off := int64(0); off < filmLen; off += sweepAppendWrite {
		n := min(sweepAppendWrite, filmLen-off)
		ops = append(ops, sweepOp{Off: off, Len: n, Corpus: corpusFilm, From: off, Step: (off+n)%sweepAppendStep == 0})
	}

	return sweepWorkload{Name: workloadAppend, Phases: []sweepPhase{{}, {Ops: ops, Size: filmLen}}}
}

// corpusDir is a corpus directory as checkCorpus returns it. The type marks
// the intent and does not enforce it: an untyped constant or a conversion
// still yields one, so the sweep's run must call checkCorpus itself before
// any workload reads.
type corpusDir string

// checkCorpus hashes each corpus file the workloads read, once, against its
// pin among pins, before any of them is read, and refuses a file with no pin
// or whose bytes are not the pinned ones: the run's record names the pinned
// hashes, so a stale or swapped file of the same length must not be measured.
func checkCorpus(dir string, pins []corpus.Entry, ws ...sweepWorkload) (corpusDir, error) {
	checked := make(map[string]bool)

	for _, w := range ws {
		for _, p := range w.Phases {
			for _, o := range p.Ops {
				if o.Corpus == "" || checked[o.Corpus] {
					continue
				}

				i := slices.IndexFunc(pins, func(e corpus.Entry) bool { return e.Kind+"/"+e.Name == o.Corpus })
				if i < 0 {
					return "", fmt.Errorf("%s: %s reads a corpus file with no pin", w.Name, o.Corpus)
				}

				if err := corpus.Check(dir, pins[i]); err != nil {
					return "", fmt.Errorf("%s: %w", w.Name, err)
				}

				checked[o.Corpus] = true
			}
		}
	}

	return corpusDir(dir), nil
}

// open returns a reader of o's bytes, read lazily: the corpus file's range
// under dir, refused when the file is shorter than the range, or the seeded
// stream's.
func (w sweepWorkload) open(dir corpusDir, o sweepOp) (io.ReadCloser, error) {
	if o.Corpus == "" {
		return io.NopCloser(io.LimitReader(seededAt(w.Name, w.Seed, o.From), o.Len)), nil
	}

	f, err := os.Open(filepath.Join(string(dir), filepath.FromSlash(o.Corpus)))
	if err != nil {
		return nil, err
	}

	fi, err := f.Stat()
	if err == nil && fi.Size() < o.From+o.Len {
		err = fmt.Errorf("%s: %d bytes from %d, past the end of a file of %d", o.Corpus, o.Len, o.From, fi.Size())
	}

	if err != nil {
		_ = f.Close()
		return nil, err
	}

	return struct {
		io.Reader
		io.Closer
	}{io.NewSectionReader(f, o.From, o.Len), f}, nil
}

// layout is the file once phases 0 to k are written: the ranges it is made
// of, in order, each a piece of one operation, tiling the file from 0 to
// phase k's size. It panics on a gap, or a file that ends short of that size,
// which no workload leaves.
func (w sweepWorkload) layout(k int) []sweepOp {
	var segs []sweepOp

	for _, p := range w.Phases[:k+1] {
		for _, o := range p.Ops {
			o.Step = false
			segs = overlay(segs, o, o.Off, o.Off+o.Len)
		}

		segs = overlay(segs, sweepOp{}, p.Size, max(p.Size, end(segs)))
	}

	var at int64
	for _, s := range segs {
		if s.Off != at {
			panic(fmt.Sprintf("layout of %s at phase %d: a gap at %d", w.Name, k, at))
		}

		at += s.Len
	}

	if at != w.Phases[k].Size {
		panic(fmt.Sprintf("layout of %s at phase %d: the file ends at %d, short of its size %d", w.Name, k, at, w.Phases[k].Size))
	}

	return segs
}

// overlay cuts [lo, hi) out of segs and puts o there, unless o is empty, which
// leaves the range cut out.
func overlay(segs []sweepOp, o sweepOp, lo, hi int64) []sweepOp {
	out := make([]sweepOp, 0, len(segs)+2)

	for _, s := range segs {
		if e := s.Off + s.Len; e <= lo || s.Off >= hi {
			out = append(out, s)
			continue
		}

		if s.Off < lo {
			out = append(out, sweepOp{Off: s.Off, Len: lo - s.Off, Corpus: s.Corpus, From: s.From})
		}

		if e := s.Off + s.Len; e > hi {
			out = append(out, sweepOp{Off: hi, Len: e - hi, Corpus: s.Corpus, From: s.From + hi - s.Off})
		}
	}

	if o.Len > 0 {
		out = append(out, o)
	}

	slices.SortFunc(out, func(a, b sweepOp) int { return int(min(max(a.Off-b.Off, -1), 1)) })

	return out
}

func end(segs []sweepOp) int64 {
	if len(segs) == 0 {
		return 0
	}

	return segs[len(segs)-1].Off + segs[len(segs)-1].Len
}

// content reads the file as it stands once phases 0 to k are written, lazily,
// one range open at a time: what the whole-file twin cuts, built from the
// operations rather than read back through the path under test.
func (w sweepWorkload) content(dir corpusDir, k int) io.ReadCloser {
	return &layoutReader{w: w, dir: dir, segs: w.layout(k)}
}

type layoutReader struct {
	w    sweepWorkload
	dir  corpusDir
	segs []sweepOp
	cur  io.ReadCloser
	left int64 // bytes cur has still to yield
}

// Read fails a range that ends short of its length, as a corpus file shrunk
// after it was opened leaves it, rather than shifting the bytes after it.
func (r *layoutReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}

	for {
		if r.cur == nil {
			if len(r.segs) == 0 {
				return 0, io.EOF
			}

			rc, err := r.w.open(r.dir, r.segs[0])
			if err != nil {
				return 0, err
			}

			r.cur, r.left, r.segs = rc, r.segs[0].Len, r.segs[1:]
		}

		n, err := r.cur.Read(p)
		r.left -= int64(n)

		if err == io.EOF {
			err = r.Close()
			if err == nil && r.left != 0 {
				err = fmt.Errorf("%s: a range ended %d bytes short: %w", r.w.Name, r.left, io.ErrUnexpectedEOF)
			}
		}

		if n > 0 || err != nil {
			return n, err
		}
	}
}

func (r *layoutReader) Close() error {
	if r.cur == nil {
		return nil
	}

	err := r.cur.Close()
	r.cur = nil

	return err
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
func seededWorkloads(seed uint64) []sweepWorkload {
	return []sweepWorkload{pages(seed, testImageLen), inserts(seed, testTreeLen), sustained(seed, testImageLen)}
}

// seededOps are w's seeded operations, in order.
func seededOps(w sweepWorkload) []sweepOp {
	var out []sweepOp

	for _, p := range w.Phases {
		for _, o := range p.Ops {
			if o.Corpus == "" {
				out = append(out, o)
			}
		}
	}

	return out
}

// seededBytes reads every seeded operation of w, in order, from the stream.
func seededBytes(t *testing.T, w sweepWorkload) [][]byte {
	t.Helper()

	var out [][]byte

	for _, o := range seededOps(w) {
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

	return out
}

func offsets(w sweepWorkload) []int64 {
	var out []int64

	for _, p := range w.Phases {
		for _, o := range p.Ops {
			out = append(out, o.Off)
		}
	}

	return out
}

// One seed gives the same operations and bytes on every run; another seed
// gives other offsets, as another workload at the same seed does. The first offsets of seed 7 are pinned, so a change of
// the generator that would make two toolchains' reports differ fails here.
func TestWorkloadSeedRepeats(t *testing.T) {
	again, other := seededWorkloads(7), seededWorkloads(8)

	for i, w := range seededWorkloads(7) {
		if !slices.EqualFunc(w.Phases, again[i].Phases, func(a, b sweepPhase) bool {
			return a.Size == b.Size && a.Held == b.Held && slices.Equal(a.Ops, b.Ops)
		}) {
			t.Errorf("%s: two runs of seed 7 gave different operations", w.Name)
		}

		bytes7 := seededBytes(t, w)
		if !slices.EqualFunc(bytes7, seededBytes(t, again[i]), slices.Equal) {
			t.Errorf("%s: two runs of seed 7 gave different bytes", w.Name)
		}

		if slices.Equal(offsets(w), offsets(other[i])) {
			t.Errorf("%s: seeds 7 and 8 gave the same offsets, want the seed to choose them", w.Name)
		}

		if slices.EqualFunc(bytes7, seededBytes(t, other[i]), slices.Equal) {
			t.Errorf("%s: seeds 7 and 8 gave the same bytes, want the seed to choose them", w.Name)
		}
	}

	if p, s := pages(7, testImageLen).Phases[1].Ops, sustained(7, testImageLen).Phases[1].Ops; slices.Equal(p, s) {
		t.Errorf("pages and the sustained workload's first round at seed 7 overwrite the same pages, want each workload to draw its own")
	}

	if got, want := offsets(pages(7, testImageLen))[1:4], []int64{618631168, 1128017920, 823541760}; !slices.Equal(got, want) {
		t.Errorf("the first pages of seed 7: %v, want %v", got, want)
	}
}

// Each round writes 256 distinct whole pages inside the image. The image here
// holds exactly 256 pages, so a draw with replacement, which writes fewer,
// fails on every seed, as a page past the image does.
func TestWorkloadPages(t *testing.T) {
	const imageLen = sweepPages * sweepPage

	for _, w := range []sweepWorkload{pages(7, imageLen), sustained(7, imageLen)} {
		want := 1
		if w.Name == workloadSustained {
			want = sweepRounds
		}

		if len(w.Phases) != want+1 || w.Phases[0].Ops[0] != (sweepOp{Len: imageLen, Corpus: corpusImage}) {
			t.Fatalf("%s: %d phases starting %+v, want the image whole then %d rounds", w.Name, len(w.Phases), w.Phases[0], want)
		}

		for r, p := range w.Phases[1:] {
			seen := map[int64]bool{}

			for _, o := range p.Ops {
				if o.Off%sweepPage != 0 || o.Len != sweepPage || o.Off+o.Len > imageLen || o.Corpus != "" {
					t.Errorf("%s round %d: op at %d of %d bytes from %q, want a seeded 4 KiB page inside %d bytes", w.Name, r, o.Off, o.Len, o.Corpus, imageLen)
				}

				seen[o.Off] = true
			}

			if len(seen) != sweepPages || p.Size != imageLen || !p.Held {
				t.Errorf("%s round %d: %d distinct pages, size %d, held %v; want %d pages, the image's %d bytes, held", w.Name, r, len(seen), p.Size, p.Held, sweepPages, imageLen)
			}
		}
	}
}

// No seeded bytes are emitted twice in a run (RFC 2 §9.1): each workload's
// seeded operations read disjoint ranges of its stream, and every seeded
// operation of every workload at one seed is hashed and compared with every
// other, so a load generator that reuses a buffer, or reads part of one
// again, fails.
func TestWorkloadSeededBytesNeverRepeat(t *testing.T) {
	seen := map[[32]byte]string{}

	for _, w := range seededWorkloads(7) {
		ops := seededOps(w)
		slices.SortFunc(ops, func(a, b sweepOp) int { return int(min(max(a.From-b.From, -1), 1)) })

		for i := 1; i < len(ops); i++ {
			if ops[i].From < ops[i-1].From+ops[i-1].Len {
				t.Fatalf("%s: stream ranges [%d, %d) and [%d, %d) overlap", w.Name, ops[i-1].From, ops[i-1].From+ops[i-1].Len, ops[i].From, ops[i].From+ops[i].Len)
			}
		}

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
// end with no gap or overlap. A tree of 64 bytes takes every offset, so an
// insert drawn past the end fails on every seed.
func TestWorkloadInserts(t *testing.T) {
	for _, treeLen := range []int64{testTreeLen, sweepInserts} {
		w := inserts(7, treeLen)
		p := w.Phases[1]

		if w.Phases[0].Ops[0] != (sweepOp{Len: treeLen, Corpus: corpusRelease}) || p.Size != treeLen+sweepInserts*sweepInsertLen || !p.Held {
			t.Fatalf("tree of %d: original %+v, inserted file of %d bytes held %v; want the tree whole and %d bytes held", treeLen, w.Phases[0], p.Size, p.Held, treeLen+sweepInserts*sweepInsertLen)
		}

		var seeded int

		next := p.Ops[0].Off // the first insertion point
		from := next         // where the tree's bytes resume

		for i, o := range p.Ops {
			if o.Off != next {
				t.Fatalf("tree of %d: op %d at %d, want %d: the operations leave a gap or overlap", treeLen, i, o.Off, next)
			}

			switch o.Corpus {
			case "":
				seeded++

				if o.Len != sweepInsertLen || o.From != int64(seeded-1)*sweepInsertLen {
					t.Errorf("tree of %d: insert %d: %d bytes from stream offset %d, want %d from %d", treeLen, seeded, o.Len, o.From, sweepInsertLen, (seeded-1)*sweepInsertLen)
				}

				if from >= treeLen {
					t.Errorf("tree of %d: insert %d before tree offset %d, want it inside the tree", treeLen, seeded, from)
				}
			case corpusRelease:
				if o.From != from || o.Len <= 0 {
					t.Errorf("tree of %d: op %d copies %d tree bytes from %d, want them from %d", treeLen, i, o.Len, o.From, from)
				}

				from += o.Len
			default:
				t.Errorf("tree of %d: op %d reads %s, want the tree or the stream", treeLen, i, o.Corpus)
			}

			next += o.Len
		}

		if seeded != sweepInserts || from != treeLen || next != p.Size {
			t.Errorf("tree of %d: %d inserts, tree copied to %d, file written to %d; want %d, %d and %d", treeLen, seeded, from, next, sweepInserts, treeLen, p.Size)
		}
	}
}

// The next release replaces the tree whole, from offset 0, truncated to its
// own length.
func TestWorkloadNextRelease(t *testing.T) {
	w := nextRelease(testTreeLen, testTreeLen-1)
	want := sweepPhase{Ops: []sweepOp{{Len: testTreeLen - 1, Corpus: corpusNext}}, Size: testTreeLen - 1, Held: true}

	if len(w.Phases) != 2 || !slices.Equal(w.Phases[1].Ops, want.Ops) || w.Phases[1].Size != want.Size || !w.Phases[1].Held {
		t.Errorf("next release: phases %+v, want the tree whole then %+v", w.Phases, want)
	}
}

// The append writes the film in order in 64 KiB writes, the last one short,
// not held, and steps the clock where the bytes appended reach each multiple
// of 16 MiB, and nowhere else; its phase 0 is empty.
func TestWorkloadStreamingAppend(t *testing.T) {
	w := streamingAppend(testFilmLen)

	if len(w.Phases) != 2 || len(w.Phases[0].Ops) != 0 || w.Phases[0].Size != 0 || w.Phases[1].Size != testFilmLen || w.Phases[1].Held {
		t.Fatalf("streaming append: phases %d, phase 0 %+v; want an empty phase 0 and one unheld phase of %d bytes", len(w.Phases), w.Phases[0], testFilmLen)
	}

	var at int64

	var steps []int64

	for i, o := range w.Phases[1].Ops {
		if o.Off != at || o.From != at || o.Corpus != corpusFilm || o.Len != min(sweepAppendWrite, testFilmLen-at) {
			t.Fatalf("op %d: %d bytes of %s from %d at %d, want %d of the film from %d at %d", i, o.Len, o.Corpus, o.From, o.Off, min(sweepAppendWrite, testFilmLen-at), at, at)
		}

		at += o.Len
		if o.Step {
			steps = append(steps, at)
		}
	}

	var want []int64
	for s := int64(sweepAppendStep); s <= testFilmLen; s += sweepAppendStep {
		want = append(want, s)
	}

	if at != testFilmLen || !slices.Equal(steps, want) {
		t.Errorf("appended %d bytes, clock steps after %v; want %d and %v", at, steps, testFilmLen, want)
	}
}

// writeCorpus writes b as the corpus file name under dir.
func writeCorpus(t *testing.T, dir, name string, b []byte) {
	t.Helper()

	path := filepath.Join(dir, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatal(err)
	}
}

func readAll(t *testing.T, rc io.ReadCloser, what string) []byte {
	t.Helper()

	defer func() { _ = rc.Close() }()

	b, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("%s: %v", what, err)
	}

	return b
}

// open reads a corpus operation's range of the file, refuses one past the
// file's end, and reads a seeded one from the stream at its offset: the
// stream read from an offset is the same bytes as read from 0 and skipped to
// it.
func TestWorkloadOpen(t *testing.T) {
	dir := t.TempDir()
	writeCorpus(t, dir, corpusFilm, []byte("0123456789abcdef"))

	w := sweepWorkload{Name: workloadPages, Seed: 7}
	read := func(o sweepOp) []byte {
		rc, err := w.open(corpusDir(dir), o)
		if err != nil {
			t.Fatalf("open %+v: %v", o, err)
		}

		return readAll(t, rc, fmt.Sprintf("read %+v", o))
	}

	if got := read(sweepOp{Len: 5, Corpus: corpusFilm, From: 3}); string(got) != "34567" {
		t.Errorf("corpus op: %q, want %q", got, "34567")
	}

	if _, err := w.open(corpusDir(dir), sweepOp{Len: 5, Corpus: corpusFilm, From: 12}); err == nil {
		t.Errorf("corpus op past the end of a 16-byte file: no error, want a refusal")
	}

	whole := read(sweepOp{Len: 100})
	if got := read(sweepOp{Len: 37, From: 21}); !slices.Equal(got, whole[21:58]) {
		t.Errorf("seeded op from 21: %x, want the stream's bytes 21 to 58, %x", got, whole[21:58])
	}
}

// content reads nothing into an empty buffer without blocking, and fails,
// rather than shifting what follows, when a corpus file shrinks under a range
// it has opened.
func TestWorkloadContentShortRange(t *testing.T) {
	dir := t.TempDir()
	writeCorpus(t, dir, corpusFilm, make([]byte, 2*sweepAppendWrite))

	rc := streamingAppend(2*sweepAppendWrite).content(corpusDir(dir), 1)
	defer func() { _ = rc.Close() }()

	if n, err := rc.Read(nil); n != 0 || err != nil {
		t.Fatalf("Read of an empty buffer: %d, %v; want 0, nil", n, err)
	}

	if _, err := rc.Read(make([]byte, 1)); err != nil {
		t.Fatalf("Read of the first byte: %v", err)
	}

	if err := os.Truncate(filepath.Join(dir, filepath.FromSlash(corpusFilm)), 10); err != nil {
		t.Fatal(err)
	}

	if _, err := io.ReadAll(rc); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("reading on after the film shrank to 10 bytes: %v, want io.ErrUnexpectedEOF", err)
	}
}

// content is the file each phase leaves, checked against the file built by
// applying the same operations to a buffer: the original, each round of pages
// over the one before, the inserted tree, the next release truncated, and the
// append.
func TestWorkloadContent(t *testing.T) {
	const pagesLen = 2 * sweepPages * sweepPage

	tree, next, image, film := make([]byte, 6000), make([]byte, 5000), make([]byte, pagesLen), make([]byte, 3*sweepAppendWrite+7)
	for _, b := range [][]byte{tree, next, image, film} {
		_, _ = rand.NewChaCha8([32]byte{byte(len(b))}).Read(b)
	}

	dir := t.TempDir()
	files := map[string][]byte{corpusRelease: tree, corpusNext: next, corpusImage: image, corpusFilm: film}

	for name, b := range files {
		writeCorpus(t, dir, name, b)
	}

	ws := []sweepWorkload{
		nextRelease(int64(len(tree)), int64(len(next))),
		pages(7, pagesLen),
		sustained(7, pagesLen),
		inserts(7, int64(len(tree))),
		streamingAppend(int64(len(film))),
	}

	checked, err := checkCorpus(dir, pinsOf(files), ws...)
	if err != nil {
		t.Fatalf("checkCorpus of the files as written: %v", err)
	}

	for _, w := range ws {
		var want []byte

		for k, p := range w.Phases {
			for _, o := range p.Ops {
				var b []byte
				if o.Corpus == "" {
					b = readAll(t, io.NopCloser(io.LimitReader(seededAt(w.Name, w.Seed, o.From), o.Len)), "the stream")
				} else {
					b = files[o.Corpus][o.From : o.From+o.Len]
				}

				if grow := o.Off + o.Len - int64(len(want)); grow > 0 {
					want = append(want, make([]byte, grow)...)
				}

				copy(want[o.Off:], b)
			}

			want = want[:p.Size]

			if got := readAll(t, w.content(checked, k), w.Name); !slices.Equal(got, want) {
				at := 0
				for at < min(len(got), len(want)) && got[at] == want[at] {
					at++
				}

				t.Errorf("%s after phase %d: %d bytes, first differing at %d; want the %d the operations write", w.Name, k, len(got), at, len(want))
			}
		}
	}
}

// pinsOf pins each file of files, keyed by kind/name, by its bytes.
func pinsOf(files map[string][]byte) []corpus.Entry {
	var pins []corpus.Entry

	for name, b := range files {
		kind, base, _ := strings.Cut(name, "/")
		pins = append(pins, corpus.Entry{Kind: kind, Name: base, Stored: sha256.Sum256(b)})
	}

	return pins
}

// checkCorpus refuses, before anything is read, a corpus file whose bytes are
// not its pin's, though its length is, and a corpus file with no pin; and
// every file the workloads read has a pin in the corpus's own list.
func TestWorkloadCheckCorpus(t *testing.T) {
	film := []byte("0123456789abcdef")
	files := map[string][]byte{corpusFilm: film}
	w := streamingAppend(int64(len(film)))

	dir := t.TempDir()
	writeCorpus(t, dir, corpusFilm, film)

	if _, err := checkCorpus(dir, pinsOf(files), w); err != nil {
		t.Fatalf("checkCorpus of the pinned film: %v, want nil", err)
	}

	writeCorpus(t, dir, corpusFilm, []byte("fedcba9876543210"))

	if _, err := checkCorpus(dir, pinsOf(files), w); err == nil || !strings.Contains(err.Error(), "SHA-256") {
		t.Errorf("checkCorpus of a swapped film of the same length: %v, want a SHA-256 refusal", err)
	}

	if _, err := checkCorpus(dir, nil, w); err == nil || !strings.Contains(err.Error(), "no pin") {
		t.Errorf("checkCorpus with no pin for the film: %v, want a no-pin refusal", err)
	}

	for _, name := range []string{corpusRelease, corpusNext, corpusImage, corpusFilm} {
		if !slices.ContainsFunc(corpus.Entries, func(e corpus.Entry) bool { return e.Kind+"/"+e.Name == name }) {
			t.Errorf("%s: no entry in corpus.Entries, want its pin", name)
		}
	}
}
