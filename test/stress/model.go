package stress

import (
	"bytes"
	"cmp"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"maps"
	"path"
	"slices"
)

// FillKind is how a write's bytes are made from its seed.
type FillKind uint8

const (
	// FillRandom is seeded random bytes.
	FillRandom FillKind = iota
	// FillPattern repeats a short seeded pattern, so a bug that shows only
	// for repeated content shows.
	FillPattern
	// FillZeros is written zeros, which read back as a hole does but were
	// written.
	FillZeros
	fillKinds
)

// Fill makes the bytes of one write, from its kind and its seed. A byte's
// value depends only on its distance from the write's start, so the model
// keeps a write as its fill and recomputes the bytes when it checks them.
type Fill struct {
	Kind FillKind
	Seed uint64
}

// SplitMix64's constants (Steele, Lea and Flood, "Fast splittable
// pseudorandom number generators").
const (
	splitMixGamma  = 0x9e3779b97f4a7c15
	splitMixMul1   = 0xbf58476d1ce4e5b9
	splitMixMul2   = 0x94d049bb133111eb
	splitMixShift1 = 30
	splitMixShift2 = 27
	splitMixShift3 = 31
)

// splitMix is SplitMix64's output for state x: a counter-based generator, so
// any word of a fill is computed without the ones before it.
func splitMix(x uint64) uint64 {
	x += splitMixGamma
	x = (x ^ (x >> splitMixShift1)) * splitMixMul1
	x = (x ^ (x >> splitMixShift2)) * splitMixMul2

	return x ^ (x >> splitMixShift3)
}

// wordBytes is the bytes of one generated word.
const wordBytes = 8

// maxPatternLen bounds a pattern fill's period: short enough to repeat many
// times in one write, odd so it does not line up with a block.
const maxPatternLen = 61

// Bytes fills p with the fill's bytes from off, the distance from the
// write's start.
func (f Fill) Bytes(p []byte, off int64) {
	switch f.Kind {
	case FillZeros:
		clear(p)
	case FillPattern:
		period := int64(1 + f.Seed%maxPatternLen)
		for i := range p {
			p[i] = byte(splitMix(f.Seed + uint64((off+int64(i))%period)))
		}
	default:
		var word [wordBytes]byte
		for i := 0; i < len(p); {
			pos := off + int64(i)
			binary.LittleEndian.PutUint64(word[:], splitMix(f.Seed^uint64(pos/wordBytes)*splitMixGamma))
			i += copy(p[i:], word[pos%wordBytes:])
		}
	}
}

// segment is one write the model still holds: bytes [start, end) of a file,
// made by fill from origin, the offset the write began at.
type segment struct {
	start, end int64
	origin     int64
	fill       Fill
}

// node is one entry of the model's tree.
type node struct {
	dir      bool
	children map[string]bool // a directory's names
	size     int64           // a file's
	segments []segment       // a file's writes, sorted and disjoint; zeros elsewhere
}

// Model is the tree a scenario expects: each call a driver answered
// successfully is applied to it, and Check compares it with the driver's.
type Model struct {
	nodes map[string]*node
}

// NewModel is an empty tree: the root alone.
func NewModel() *Model {
	return &Model{nodes: map[string]*node{".": {dir: true, children: map[string]bool{}}}}
}

func (m *Model) add(p string, n *node) {
	parent, ok := m.nodes[path.Dir(p)]
	if !ok || !parent.dir {
		panic(fmt.Sprintf("stress: model: %s added under %s, which is not a directory of the model", p, path.Dir(p)))
	}
	parent.children[path.Base(p)] = true
	m.nodes[p] = n
}

// Mkdir records a directory made at p.
func (m *Model) Mkdir(p string) { m.add(p, &node{dir: true, children: map[string]bool{}}) }

// Create records an empty file created at p.
func (m *Model) Create(p string) { m.add(p, &node{}) }

// Write records n bytes of fill written to the file at p from off.
func (m *Model) Write(p string, off, n int64, fill Fill) {
	f := m.file(p)
	if n <= 0 {
		return
	}
	end := off + n
	kept := f.segments[:0:0]
	for _, s := range f.segments {
		if s.end <= off || s.start >= end {
			kept = append(kept, s)
			continue
		}
		if s.start < off {
			kept = append(kept, segment{start: s.start, end: off, origin: s.origin, fill: s.fill})
		}
		if s.end > end {
			kept = append(kept, segment{start: end, end: s.end, origin: s.origin, fill: s.fill})
		}
	}
	kept = append(kept, segment{start: off, end: end, origin: off, fill: fill})
	slices.SortFunc(kept, func(a, b segment) int { return cmp.Compare(a.start, b.start) })
	f.segments = kept
	f.size = max(f.size, end)
}

func (m *Model) file(p string) *node {
	f, ok := m.nodes[p]
	if !ok || f.dir {
		panic(fmt.Sprintf("stress: model: %s is not a file of the model", p))
	}

	return f
}

// readAt fills p with the expected bytes of the file at p from off, zeros
// where nothing was written; p must end inside the file.
func (n *node) readAt(p []byte, off int64) {
	clear(p)
	end := off + int64(len(p))
	for _, s := range n.segments {
		lo, hi := max(s.start, off), min(s.end, end)
		if lo < hi {
			s.fill.Bytes(p[lo-off:hi-off], lo-s.origin)
		}
	}
}

// checkChunk is the bytes Check reads and compares per call.
const checkChunk = 1 << 20

// Check walks the driver's tree and the model's together, and reports the
// first path whose entry, kind, size or bytes differ, naming the offset of
// the first byte that differs. Every path is resolved through the driver
// again, and every file is opened afresh and closed.
func Check(ctx context.Context, d Driver, m *Model) error {
	return m.checkDir(ctx, d, ".")
}

func (m *Model) checkDir(ctx context.Context, d Driver, dir string) error {
	ents, err := d.ReadDir(ctx, dir)
	if err != nil {
		return fmt.Errorf("%s: read the directory: %w", dir, err)
	}
	got := make([]string, 0, len(ents))
	for _, e := range ents {
		got = append(got, e.Name)
	}
	slices.Sort(got)
	want := slices.Sorted(maps.Keys(m.nodes[dir].children))

	for i, j := 0, 0; i < len(got) || j < len(want); {
		switch {
		case j == len(want) || (i < len(got) && got[i] < want[j]):
			return fmt.Errorf("%s: an entry the model does not have", path.Join(dir, got[i]))
		case i == len(got) || want[j] < got[i]:
			return fmt.Errorf("%s: missing, the model has it", path.Join(dir, want[j]))
		}
		if err := m.checkEntry(ctx, d, path.Join(dir, want[j])); err != nil {
			return err
		}
		i++
		j++
	}

	return nil
}

func (m *Model) checkEntry(ctx context.Context, d Driver, p string) error {
	want := m.nodes[p]
	e, err := d.Stat(ctx, p)
	if err != nil {
		return fmt.Errorf("%s: stat: %w", p, err)
	}
	switch {
	case e.Dir && !want.dir:
		return fmt.Errorf("%s: a directory, the model has a file", p)
	case !e.Dir && want.dir:
		return fmt.Errorf("%s: a file, the model has a directory", p)
	case want.dir:
		return m.checkDir(ctx, d, p)
	case e.Size != want.size:
		return fmt.Errorf("%s: size %d, the model has %d", p, e.Size, want.size)
	}

	return checkBytes(ctx, d, p, want)
}

func checkBytes(ctx context.Context, d Driver, p string, want *node) (err error) {
	f, err := d.Open(ctx, p)
	if err != nil {
		return fmt.Errorf("%s: open: %w", p, err)
	}
	defer func() {
		if cerr := f.Close(ctx); cerr != nil && err == nil {
			err = fmt.Errorf("%s: close: %w", p, cerr)
		}
	}()

	gotBuf := make([]byte, min(want.size, checkChunk))
	wantBuf := make([]byte, len(gotBuf))
	for off := int64(0); off < want.size; off += int64(len(gotBuf)) {
		n := int(min(int64(len(gotBuf)), want.size-off))
		got, exp := gotBuf[:n], wantBuf[:n]
		if r, err := f.ReadAt(ctx, got, off); r != n || err != nil {
			return fmt.Errorf("%s: read %d bytes at offset %d: got %d, %v; want %d, nil", p, n, off, r, err, n)
		}
		want.readAt(exp, off)
		if i := firstDiff(got, exp); i >= 0 {
			return fmt.Errorf("%s: differs at offset %d: got %#02x, the model has %#02x", p, off+int64(i), got[i], exp[i])
		}
	}

	var past [1]byte
	if r, err := f.ReadAt(ctx, past[:], want.size); r != 0 || !errors.Is(err, io.EOF) {
		return fmt.Errorf("%s: read at its end, offset %d: got %d, %v; want 0, io.EOF", p, want.size, r, err)
	}

	return nil
}

// firstDiff is the index of the first byte where a and b differ, or -1.
func firstDiff(a, b []byte) int {
	if bytes.Equal(a, b) {
		return -1
	}
	for i := range a {
		if a[i] != b[i] {
			return i
		}
	}

	return -1
}
