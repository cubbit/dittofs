package memory_test

import (
	"crypto/rand"
	"encoding/binary"
	"os"
	"runtime"
	"strconv"
	"sync"
	"testing"

	"lukechampine.com/blake3"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest/memory"
)

// CollideA and CollideB are distinct names with one digest under CollideKey,
// and Colliding's share digests under that key: a listing of a directory
// holding both, and a name besides, carries the pair under one cursor.
func TestCollidingNamesShareACursor(t *testing.T) {
	a, b := []byte(memory.CollideA), []byte(memory.CollideB)
	digest := entity.NewDigester(memory.CollideKey)
	if string(a) == string(b) || digest.Digest(a) != digest.Digest(b) {
		t.Fatalf("%q and %q digest to %#x and %#x under the key, want two names with one digest",
			a, b, digest.Digest(a), digest.Digest(b))
	}
	s := memory.Colliding(t)
	for _, name := range []string{memory.CollideA, memory.CollideB, "other"} {
		if _, err := s.Create(t.Context(), s.Admin(), s.Store.Root, []byte(name), vfs.CreateArgs{Kind: vfs.CreateDir}); err != nil {
			t.Fatalf("create %s: %v", name, err)
		}
	}
	p, err := s.ReadDir(t.Context(), s.Admin(), s.Store.Root, 0, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	cursors := map[string]vfs.Cursor{}
	for _, e := range p.Entries {
		cursors[string(e.Name)] = e.Cursor
	}
	if ca, cb := cursors[memory.CollideA], cursors[memory.CollideB]; ca == 0 || ca != cb || cursors["other"] == ca {
		t.Errorf("the listing's cursors are %v, want the pair under one cursor and other under its own", cursors)
	}
}

// TestFindCollidingNames is the search that found CollideA and CollideB: a
// parallel Pollard rho with distinguished points over the names
// strconv.FormatUint(x, 36), each step the digest of the last name, which
// meets two names with one 63-bit digest after about 2^32 digests in little
// memory. Each worker reuses one keyed hasher, checked against entity.Digest
// first. It runs only when DITTOFS_COLLIDE_SEARCH is set, since it takes a
// few minutes on eight cores, and logs the pair it finds.
func TestFindCollidingNames(t *testing.T) {
	if os.Getenv("DITTOFS_COLLIDE_SEARCH") == "" {
		t.Skip("set DITTOFS_COLLIDE_SEARCH to search for a colliding pair under CollideKey")
	}
	name := func(x uint64) []byte { return []byte(strconv.FormatUint(x, 36)) }
	stepper := func() func(uint64) uint64 {
		h := blake3.New(8, memory.CollideKey[:])
		var buf []byte
		var out [8]byte
		return func(x uint64) uint64 {
			h.Reset()
			buf = strconv.AppendUint(buf[:0], x, 36)
			_, _ = h.Write(buf)
			return max(binary.BigEndian.Uint64(h.Sum(out[:0]))>>1, 3)
		}
	}
	check := stepper()
	collide := entity.NewDigester(memory.CollideKey)
	for x := range uint64(1000) {
		if check(x<<40) != collide.Digest(name(x<<40)) {
			t.Fatalf("the search's digest of %q differs from entity.Digest", name(x<<40))
		}
	}
	const distinguished = 1<<20 - 1 // a point whose low 20 bits are zero ends a trail
	type trail struct{ start, n uint64 }
	var mu sync.Mutex
	seen := map[uint64]trail{}
	found, stop := make(chan [2]uint64, 1), make(chan struct{})
	defer close(stop)
	for range runtime.GOMAXPROCS(0) {
		go func() {
			step := stepper()
			for {
				select {
				case <-stop:
					return
				default:
				}
				var b [8]byte
				_, _ = rand.Read(b[:])
				s := binary.BigEndian.Uint64(b[:]) >> 1
				x, n := s, uint64(0)
				for ; x&distinguished != 0 && n < 64<<20; n++ {
					x = step(x)
				}
				if x&distinguished != 0 {
					continue // a trail caught in a cycle: start another
				}
				mu.Lock()
				o, ok := seen[x]
				if !ok {
					seen[x] = trail{s, n}
				}
				mu.Unlock()
				if !ok {
					continue
				}
				// Two trails meet at x: walk them level, then together, to
				// the step where they merge.
				a, an, c, cn := o.start, o.n, s, n
				for ; an > cn; an-- {
					a = step(a)
				}
				for ; cn > an; cn-- {
					c = step(c)
				}
				if a == c {
					continue // one trail starts on the other
				}
				for {
					na, nc := step(a), step(c)
					if na == nc {
						select {
						case found <- [2]uint64{a, c}:
						default:
						}
						return
					}
					a, c = na, nc
				}
			}
		}()
	}
	p := <-found
	t.Logf("CollideA = %q, CollideB = %q, both digesting to %#x", name(p[0]), name(p[1]), entity.NewDigester(memory.CollideKey).Digest(name(p[0])))
}
