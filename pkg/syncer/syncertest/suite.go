// Package syncertest is the syncer's Group A suite (RFC 3 §1.4, §7): rows that
// build a syncer over a remote store, call it, and assert on what the store
// holds, the load it recorded and what came back, run over whatever store an
// opener opens. The in-memory store runs it at every change; a store over a
// real service behind a fault proxy runs it through its own opener.
//
// The suite reaches no store of its own: the opener brings it.
package syncertest

import (
	"bytes"
	"context"
	"fmt"
	"iter"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/syncer"
)

// Opener builds a syncer over a fresh remote store in mode m, through the
// codec, as production builds it, and cleans up with t.Cleanup: what it
// opened, the block Run's read-back check puts included, and every goroutine
// and descriptor, idle connections too, since each row runs under a leak
// check. ok is false when it cannot select m; every opener selects the zero
// Mode. A row may close the syncer
// itself, so the opener's cleanup accepts Close's closed refusal, an error
// wrapping remote.ErrInvalid, as the in-memory opener's does. A Hold's wait
// ends once the call's ctx does, so a row that fails holding a call lets
// the syncer's Close drain.
type Opener func(t *testing.T, m Mode) (e Env, ok bool)

// Mode is what a row asks of the chain the opener builds.
type Mode struct {
	Checksum     remote.Checksum // the put's up-front checksum, read only when PickChecksum is set
	PickChecksum bool            // the row picks Checksum, None included; false takes the store's own
	Encrypt      bool            // the chain encrypts
}

// Sum is the up-front checksum the opener's chain puts with in mode m, given
// own, the store's own: Checksum when the row picks it, own otherwise.
func (m Mode) Sum(own remote.Checksum) remote.Checksum {
	if m.PickChecksum {
		return m.Checksum
	}

	return own
}

// Env is one row's syncer and the stores beneath it.
type Env struct {
	Syncer syncer.Syncer
	Store  syncer.Store // the codec over Remote, which the rows register
	Remote remote.Store // the store itself, read back by the rows

	// NewPut builds the put of src's block through the codec, under a name
	// it mints as production does, from a fresh nonce, the chain and the
	// chunk IDs, so a row builds an upload's attempt without importing it.
	// It ranges src exactly once, to name the block, so a row can tell that
	// range from the codec's.
	NewPut func(src iter.Seq2[remote.Chunk, error]) Put

	// Chunk makes a chunk of plain whose Hash is the one the codec verifies.
	Chunk func(plain []byte) remote.Chunk

	// Wait returns once done closes, letting the syncer's time pass: a row
	// never moves time or sleeps itself (RFC 3 §1.4).
	Wait func(done <-chan struct{})

	// Settle returns once every goroutine of the syncer, the store and the
	// row has done all it can without time passing: each is blocked on what
	// only another call, a release or the clock's moving ends. It moves no
	// time. A row settles, on its own goroutine only, before it checks what
	// needs no time to happen, such as a call entering a queue, or that
	// something has not happened.
	//
	// decision: Settle is synctest.Wait, so an opener that gives it runs the
	// rows under synctest.Test; a goroutine blocked other than durably (a
	// lock held across a store call, a channel made outside the bubble)
	// holds it, for good if that goroutine stays blocked. Outside a bubble nothing shows when every goroutine is
	// blocked, so an opener over a real store could give only a real-time
	// grace: its positive checks would fail on a slow host and its negative
	// checks pass. A real-store opener overturns it: run the rows that settle
	// only in the bubble, or give each of their waits a channel.
	Settle func()

	// MaxChunk is the largest chunk a put through NewPut may carry, and
	// BlockTarget the block target of the syncer's namespaces: together they
	// give the largest block a carver cuts. A row that needs them is skipped
	// while either is unset.
	MaxChunk    int
	BlockTarget int64

	Faults Faults
}

// End is Hold's position after a put's last body byte, the value of
// remote/memory's End, which syncertest may not import.
const End int64 = -1

// Put is one block's put, built by Env.NewPut.
type Put struct {
	Name    remote.Name // the block's name, which NewPut minted
	Attempt func(ctx context.Context, m remote.Meter) error
	Stored  func() []remote.ChunkRange // once a put of the block has stored it
	Census  func() remote.Census       // the census a fetch of the block decodes under, once stored
}

// Faults are what the opener can make Remote do. A nil field is a fault it
// cannot give; ok false refuses one case. times 0 means every matching call.
type Faults struct {
	Fail func(d remote.Direction, err error, times int) (undo func(), ok bool)
	Lose func(times int) (undo func(), ok bool) // a put committed, its reply lost
	Cut  func(d remote.Direction, after int64, times int) (undo func(), ok bool)
	Flip func(off int64, times int) (undo func(), ok bool)                       // the byte at block offset off of each get that covers it, as remote/memory's Flip; a get that does not cover off is neither changed nor counted
	Hold func(d remote.Direction, at int64, times int) (release func(), ok bool) // at as remote/memory's Hold; End after a put's last byte
	Link func(perCall, perByte time.Duration) (undo func(), ok bool)
	Drop func(times int) (undo func(), ok bool) // a put's whole body received, the connection closed before any reply
}

// row is one Group A check: the mode it opens, the Faults fields it needs by
// name, and its body.
type row struct {
	name  string
	mode  Mode
	needs []string
	body  func(t *testing.T, e Env)
}

// rows is every Group A row. Each file of rows appends its own from an init
// function.
var rows []row

// Run runs every Group A row over the stores open opens, one subtest each,
// each under internal/prof's leak check, after a first subtest that checks
// the opener's Env is whole and its chain reads back a block it put. A row
// whose fault or mode the opener cannot give is skipped, naming the row and
// what it lacks. run runs one row: synctest.Test for the in-memory opener, a
// plain call over a real store.
//
// The watch is process-wide, so the test calling Run must not watch, and must
// not run beside a parallel test.
func Run(t *testing.T, open Opener, run func(*testing.T, func(*testing.T))) {
	check(rows)

	read := map[Mode]bool{}

	for _, m := range modes(rows) {
		t.Run(readBackName(m), func(t *testing.T) {
			prof.Watch(t, prof.Options{})
			within(t, run, func(t *testing.T) string {
				e, ok := open(t, m)
				if !ok {
					if m == (Mode{}) {
						t.Fatal("the opener cannot select the zero Mode, which every opener must")
					}

					return fmt.Sprintf("%s skipped: the opener cannot select mode %+v", readBackName(m), m)
				}

				whole(t, e)

				if err := readBack(t.Context(), e, m); err != nil {
					t.Fatal(err)
				}

				// Set only once the check passed: a -run filter that leaves it
				// out, or a skip, leaves it unset, and the rows of m skip.
				read[m] = true

				return ""
			})
		})
	}

	if !read[Mode{}] {
		t.Log("no row run: the read-back check of the zero Mode did not pass; a -run filter must keep ReadBack")
		return
	}

	runRows(t, open, run, rows, func(m Mode) bool { return read[m] })
}

// modes is the zero Mode, then each other Mode of rs once, in row order.
func modes(rs []row) []Mode {
	ms := []Mode{{}}

	for _, r := range rs {
		if !slices.Contains(ms, r.mode) {
			ms = append(ms, r.mode)
		}
	}

	return ms
}

// readBackName is the subtest name of the read-back check in mode m.
func readBackName(m Mode) string {
	if m == (Mode{}) {
		return readBackPrefix
	}

	sum := "own"
	if m.PickChecksum {
		sum = fmt.Sprint(m.Checksum)
	}

	return fmt.Sprintf("%s_checksum%s_encrypt%v", readBackPrefix, sum, m.Encrypt)
}

// readBackPrefix begins every read-back subtest's name, so no row may.
const readBackPrefix = "ReadBack"

// runRows runs each of rs as Run does, without the read-back check: a row
// whose mode or faults the opener cannot give is skipped before the Env's
// own fields are read, which Run's read-back check has held whole, and so is
// a row whose mode read reports not read back.
func runRows(t *testing.T, open Opener, run func(*testing.T, func(*testing.T)), rs []row, read func(Mode) bool) {
	check(rs)

	for _, r := range rs {
		t.Run(r.name, func(t *testing.T) {
			// decision: the watch sits outside run, since its settle waits in
			// real time, which a synctest bubble's clock would void.
			prof.Watch(t, prof.Options{})
			within(t, run, func(t *testing.T) string {
				e, ok := open(t, r.mode)
				if reason := refusal(r, ok, e.Faults); reason != "" {
					return reason
				}

				if !read(r.mode) {
					return skipped(r.name, fmt.Sprintf("mode %+v read back first, which its check did not pass", r.mode))
				}

				whole(t, e)
				r.body(t, e)

				return ""
			})
		})
	}
}

// within runs f through run on t, then skips t with the reason f returns, or
// when f skipped the T run handed it. synctest.Test runs f on a T of its own
// and reports only its failure back, so a skip left on that T would read as a
// pass (RFC 3 §7). A run that never calls f fails t.
func within(t *testing.T, run func(*testing.T, func(*testing.T)), f func(*testing.T) string) {
	var (
		inner  *testing.T
		reason string
	)

	run(t, func(t *testing.T) {
		inner = t
		reason = f(t)
	})

	switch {
	case inner == nil:
		t.Fatal("run returned without running the row")
	case reason != "":
		t.Skip(reason)
	case inner.Skipped():
		t.Skip("skipped inside run, the reason logged above")
	}
}

// check panics when a row names a fault Faults has no field for, before any
// row runs, so a mode the opener refuses cannot hide the mistake; when two
// rows share a subtest name, which the test runner would quietly number
// apart; when a row's name begins as the read-back check's do; and when a
// row names a Checksum it does not pick, which the opener would ignore.
func check(rs []row) {
	seen := map[string]bool{}

	for _, r := range rs {
		lacking(Faults{}, r.needs)

		if r.mode.Checksum != remote.ChecksumNone && !r.mode.PickChecksum {
			panic("syncertest: row " + r.name + " names a Checksum without PickChecksum")
		}

		// The runner writes a space in a subtest's name as an underscore.
		sub := strings.ReplaceAll(r.name, " ", "_")
		if strings.HasPrefix(sub, readBackPrefix) {
			panic("syncertest: row " + r.name + " is named as Run's read-back check")
		}

		if seen[sub] {
			panic("syncertest: two rows are named " + sub)
		}

		seen[sub] = true
	}
}

// refusal is why the opener cannot serve r, given whether it selected r's mode
// and the faults it gives, or "" when it can.
func refusal(r row, selected bool, f Faults) string {
	if !selected {
		return skipped(r.name, fmt.Sprintf("mode %+v, which the opener cannot select", r.mode))
	}

	if lack := lacking(f, r.needs); lack != nil {
		return skipped(r.name, fmt.Sprintf("faults %q, which the opener cannot give", lack))
	}

	return ""
}

// whole fails t naming each field e lacks.
func whole(t *testing.T, e Env) {
	t.Helper()

	if miss := missing(e); miss != nil {
		t.Fatalf("the opener returned an Env with no %q", miss)
	}
}

// skipped is the message of a row skipped for what it lacks, so a skip is
// never read as a pass (RFC 3 §7).
func skipped(row, lack string) string {
	return fmt.Sprintf("row %s skipped: it needs %s", row, lack)
}

// given skips the row t runs when ok is false, the answer of a Faults field
// that refuses one case, naming the row and the case.
func given(t *testing.T, ok bool, what string) {
	t.Helper()

	if !ok {
		t.Skip(skipped(t.Name(), what+", which the opener refuses"))
	}
}

// missing is each field of e a row needs that e leaves nil, by name.
func missing(e Env) []string {
	var miss []string

	for _, f := range []struct {
		name string
		nil  bool
	}{
		{"Syncer", e.Syncer == nil},
		{"Store", e.Store == nil},
		{"Remote", e.Remote == nil},
		{"NewPut", e.NewPut == nil},
		{"Chunk", e.Chunk == nil},
		{"Wait", e.Wait == nil},
		{"Settle", e.Settle == nil},
	} {
		if f.nil {
			miss = append(miss, f.name)
		}
	}

	return miss
}

// lacking is each of needs, a Faults field by name, that f leaves nil. A name
// Faults has no field for panics: it is a mistake in the row, which a skip
// would hide for good.
func lacking(f Faults, needs []string) []string {
	var lack []string

	v := reflect.ValueOf(f)
	for _, n := range needs {
		field := v.FieldByName(n)
		if !field.IsValid() {
			panic("syncertest: Faults has no field " + n)
		}

		if field.IsNil() {
			lack = append(lack, n)
		}
	}

	return lack
}

// readBack puts a block of two chunks through e.NewPut, reads them back
// through e.Store and finds the block in e.Remote (RFC 3 §1.4), where, in an
// encrypting mode m, neither chunk's plain bytes show; it returns what
// differed.
func readBack(ctx context.Context, e Env, m Mode) error {
	plain := [][]byte{[]byte("syncertest read back, first"), []byte("syncertest read back, second")}

	want := make([]remote.Chunk, len(plain))
	for i, b := range plain {
		want[i] = e.Chunk(slices.Clone(b))
	}

	if want[0].Hash == want[1].Hash {
		return fmt.Errorf("Env.Chunk gave two different chunks the one hash %x", want[0].Hash)
	}

	p := e.NewPut(func(yield func(remote.Chunk, error) bool) {
		for _, c := range want {
			if !yield(c, nil) {
				return
			}
		}
	})
	if p.Attempt == nil || p.Stored == nil || p.Census == nil {
		return fmt.Errorf("Env.NewPut returned a Put with no Attempt, Stored or Census")
	}

	name := p.Name

	if err := p.Attempt(ctx, remote.Meter{}); err != nil {
		return fmt.Errorf("the put through Env.NewPut failed: %w", err)
	}

	stored := p.Stored()
	if len(stored) != len(want) {
		return fmt.Errorf("the put stored %d chunk ranges, want %d", len(stored), len(want))
	}

	var got []remote.Chunk

	for c, err := range e.Store.Get(ctx, name, stored, p.Census(), remote.Meter{}) {
		if err != nil {
			return fmt.Errorf("the get through Env.Store failed after %d chunks: %w", len(got), err)
		}

		got = append(got, remote.Chunk{Hash: c.Hash, Bytes: slices.Clone(c.Bytes)})
	}

	if len(got) != len(want) {
		return fmt.Errorf("the get through Env.Store yielded %d chunks, want %d", len(got), len(want))
	}

	for i := range want {
		if got[i].Hash != want[i].Hash || !bytes.Equal(got[i].Bytes, plain[i]) {
			return fmt.Errorf("chunk %d read back through Env.Store as %x %q, want %x %q", i, got[i].Hash, got[i].Bytes, want[i].Hash, plain[i])
		}
	}

	raw, err := object(ctx, e, name)
	if err != nil {
		return fmt.Errorf("the block put is not read back whole from Env.Remote: %w", err)
	}

	return sealed(raw, plain, m)
}

// sealed is why raw, a block's bytes in the remote store, shows one of plain
// in mode m, which encrypts, or nil.
func sealed(raw []byte, plain [][]byte, m Mode) error {
	if !m.Encrypt {
		return nil
	}

	for i, b := range plain {
		if bytes.Contains(raw, b) {
			return fmt.Errorf("chunk %d's plain bytes show in Env.Remote's block in mode %+v, which encrypts", i, m)
		}
	}

	return nil
}
