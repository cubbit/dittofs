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
	"strings"
	"sync"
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

// maxPatternLen bounds a pattern fill's period, short enough to repeat many
// times in one write. A fill's period is drawn from 1 to it, so some periods
// divide a block and repeat it whole, and others shift by a few bytes from
// one block to the next.
const maxPatternLen = 61

// Bytes fills p with the fill's bytes from off, the distance from the
// write's start.
func (f Fill) Bytes(p []byte, off int64) {
	switch f.Kind {
	case FillZeros:
		clear(p)
	case FillPattern:
		period := int64(1 + f.Seed%maxPatternLen)
		var pat [maxPatternLen]byte
		for i := range period {
			pat[i] = byte(splitMix(f.Seed + uint64(i)))
		}
		// One period from off's phase, then p's own filled prefix, a whole
		// number of periods, copied after itself.
		phase := off % period
		n := copy(p, pat[phase:period])
		n += copy(p[n:], pat[:phase])
		for n < len(p) {
			n += copy(p[n:], p[:n])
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
// made by fill from origin, the offset the write began at. data, when the
// writer kept the bytes it wrote, holds them from origin, so the check reads
// them back without making them again from fill.
type segment struct {
	start, end int64
	origin     int64
	fill       Fill
	data       []byte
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
// It is safe for concurrent use, so N clients apply their calls to one
// model; their expected tree depends on the interleaving only if two of them
// touch one name.
type Model struct {
	mu    sync.Mutex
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
func (m *Model) Mkdir(p string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.add(p, &node{dir: true, children: map[string]bool{}})
}

// Create records an empty file created at p.
func (m *Model) Create(p string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.add(p, &node{})
}

// Rename records from moved to to, with everything below it, replacing a
// file at to.
func (m *Model) Rename(from, to string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n, ok := m.nodes[from]
	if !ok {
		panic(fmt.Sprintf("stress: model: rename of %s, which the model does not have", from))
	}
	if old, ok := m.nodes[to]; ok && old.dir {
		panic(fmt.Sprintf("stress: model: rename over %s, a directory", to))
	}
	m.drop(from)
	below := from + "/"
	for _, p := range slices.Sorted(maps.Keys(m.nodes)) {
		if strings.HasPrefix(p, below) {
			m.nodes[to+"/"+p[len(below):]] = m.nodes[p]
			delete(m.nodes, p)
		}
	}
	m.add(to, n)
}

// Remove records the file or the empty directory at p removed.
func (m *Model) Remove(p string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n, ok := m.nodes[p]
	if !ok || (n.dir && len(n.children) > 0) {
		panic(fmt.Sprintf("stress: model: remove of %s, which the model does not have or is a directory that is not empty", p))
	}
	m.drop(p)
}

// drop takes p's own entry out of the tree and its directory, leaving what
// is below it.
func (m *Model) drop(p string) {
	delete(m.nodes[path.Dir(p)].children, path.Base(p))
	delete(m.nodes, p)
}

// Write records n bytes of fill written to the file at p from off.
func (m *Model) Write(p string, off, n int64, fill Fill) {
	m.write(p, off, n, fill, nil)
}

// WriteData records the bytes of data written to the file at p from off,
// with the fill that made them. Keeping data lets the check compare the
// file with those very bytes instead of making them again from fill.
func (m *Model) WriteData(p string, off int64, data []byte, fill Fill) {
	m.write(p, off, int64(len(data)), fill, data)
}

func (m *Model) write(p string, off, n int64, fill Fill, data []byte) {
	m.mu.Lock()
	defer m.mu.Unlock()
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
			kept = append(kept, segment{start: s.start, end: off, origin: s.origin, fill: s.fill, data: s.data})
		}
		if s.end > end {
			kept = append(kept, segment{start: end, end: s.end, origin: s.origin, fill: s.fill, data: s.data})
		}
	}
	kept = append(kept, segment{start: off, end: end, origin: off, fill: fill, data: data})
	slices.SortFunc(kept, func(a, b segment) int { return cmp.Compare(a.start, b.start) })
	f.segments = kept
	f.size = max(f.size, end)
}

// Truncate records the file at p set to size: a write's bytes past it are
// dropped, and an extension reads as zeros.
func (m *Model) Truncate(p string, size int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	f := m.file(p)
	kept := f.segments[:0:0]
	for _, s := range f.segments {
		if s.start < size {
			s.end = min(s.end, size)
			kept = append(kept, s)
		}
	}
	f.segments = kept
	f.size = size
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
			if s.data != nil {
				copy(p[lo-off:hi-off], s.data[lo-s.origin:hi-s.origin])
			} else {
				s.fill.Bytes(p[lo-off:hi-off], lo-s.origin)
			}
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
	m.mu.Lock()
	defer m.mu.Unlock()

	return m.checkDir(ctx, d, ".")
}

func (m *Model) checkDir(ctx context.Context, d Driver, dir string) error {
	ents, err := d.ReadDir(ctx, dir)
	if err != nil {
		return fmt.Errorf("%s: read the directory: %w", dir, err)
	}
	listed := make(map[string]Entry, len(ents))
	got := make([]string, 0, len(ents))
	for _, e := range ents {
		listed[e.Name] = e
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
		if err := m.checkEntry(ctx, d, path.Join(dir, want[j]), listed[want[j]]); err != nil {
			return err
		}
		i++
		j++
	}

	return nil
}

// checkEntry compares p's entry as its directory listed it, then as Stat
// describes it, with the model, and then its bytes or its own entries.
func (m *Model) checkEntry(ctx context.Context, d Driver, p string, listed Entry) error {
	want := m.nodes[p]
	if err := want.match(p, "listed", listed); err != nil {
		return err
	}
	e, err := d.Stat(ctx, p)
	if err != nil {
		return fmt.Errorf("%s: stat: %w", p, err)
	}
	if err := want.match(p, "stat", e); err != nil {
		return err
	}
	if want.dir {
		return m.checkDir(ctx, d, p)
	}

	return checkBytes(ctx, d, p, want)
}

// match compares the kind of e, and a file's size, with n; how names where
// e came from.
func (n *node) match(p, how string, e Entry) error {
	switch {
	case e.Dir && !n.dir:
		return fmt.Errorf("%s: a directory, the model has a file (%s)", p, how)
	case !e.Dir && n.dir:
		return fmt.Errorf("%s: a file, the model has a directory (%s)", p, how)
	case !n.dir && e.Size != n.size:
		return fmt.Errorf("%s: size %d, the model has %d (%s)", p, e.Size, n.size, how)
	}

	return nil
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
