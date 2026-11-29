// Package syncertest is the syncer's Group A suite (RFC 3 §1.4, §7): rows that
// build a syncer over a remote store, call it, and assert on what the store
// holds, the load it recorded and what came back, run over whatever store an
// opener opens. The in-memory store runs it at every change; a store over a
// real service behind a fault proxy runs it through its own opener.
//
// The suite reaches no store of its own: an opener brings the store, the codec
// over it and the faults it can make it fail with, so the same rows run over
// either.
package syncertest

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"iter"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/syncer"
)

// Opener builds a syncer over a fresh remote store in mode m, through the
// codec, as production builds it, and cleans up with t.Cleanup. ok is false
// when it cannot select m; every opener selects the zero Mode.
type Opener func(t *testing.T, m Mode) (e Env, ok bool)

// Mode is what a row asks of the chain the opener builds.
type Mode struct {
	Checksum remote.Checksum // the put's up-front checksum; zero takes the store's own
	Encrypt  bool            // the chain encrypts
}

// Env is one row's syncer and the stores beneath it.
type Env struct {
	Syncer syncer.Syncer
	Store  syncer.Store // the codec over Remote, which the rows register
	Remote remote.Store // the store itself, read back by the rows

	// NewPut builds the put of block name from src through the codec, so a
	// row builds an upload's attempt without importing it.
	NewPut func(name remote.Name, src iter.Seq2[remote.Chunk, error]) Put

	// Chunk makes a chunk of plain whose Hash is the one the codec verifies.
	Chunk func(plain []byte) remote.Chunk

	// Wait returns once done closes, letting the syncer's time pass: a row
	// never moves time or sleeps itself (RFC 3 §1.4).
	Wait func(done <-chan struct{})

	Faults Faults
}

// End is Hold's position after a put's last body byte, the value of
// remote/memory's End, which syncertest may not import.
const End int64 = -1

// Put is one block's put, built by Env.NewPut.
type Put struct {
	Attempt func(ctx context.Context, m remote.Meter) error
	Stored  func() []remote.ChunkRange // once an Attempt has returned nil
}

// Faults are what the opener can make Remote do. A nil field is a fault it
// cannot give; ok false refuses one case. times 0 means every matching call.
type Faults struct {
	Fail func(d remote.Direction, err error, times int) (undo func(), ok bool)
	Lose func(times int) (undo func(), ok bool) // a put committed, its reply lost
	Cut  func(d remote.Direction, after int64, times int) (undo func(), ok bool)
	Flip func(off int64, times int) (undo func(), ok bool)                       // one byte of a get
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
	ok := t.Run("ReadBack", func(t *testing.T) {
		prof.Watch(t, prof.Options{})
		run(t, func(t *testing.T) {
			e, ok := open(t, Mode{})
			if !ok {
				t.Fatal("the opener cannot select the zero Mode, which every opener must")
			}

			whole(t, e)

			if err := readBack(t.Context(), e); err != nil {
				t.Fatal(err)
			}
		})
	})
	if ok {
		runRows(t, open, run, rows)
	}
}

// runRows runs each of rs as Run does, without the read-back check.
//
// A row is judged in this order: its mode, its faults, then the Env's own
// fields, so a row the opener cannot serve is skipped before anything else
// of the Env is read; Run's read-back check has already held the Env whole.
func runRows(t *testing.T, open Opener, run func(*testing.T, func(*testing.T)), rs []row) {
	for _, r := range rs {
		t.Run(r.name, func(t *testing.T) {
			prof.Watch(t, prof.Options{})
			run(t, func(t *testing.T) {
				e, ok := open(t, r.mode)
				if !ok {
					t.Skip(skipped(r.name, fmt.Sprintf("mode %+v, which the opener cannot select", r.mode)))
				}

				if lack := lacking(e.Faults, r.needs); lack != nil {
					t.Skip(skipped(r.name, fmt.Sprintf("faults %q, which the opener cannot give", lack)))
				}

				whole(t, e)
				r.body(t, e)
			})
		})
	}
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
// through e.Store and finds the block in e.Remote (RFC 3 §1.4), returning
// what differed.
func readBack(ctx context.Context, e Env) error {
	want := []remote.Chunk{e.Chunk([]byte("syncertest read back, first")), e.Chunk([]byte("syncertest read back, second"))}
	name := remote.Name{'s', 'y', 'n', 'c', 'e', 'r', 't', 'e', 's', 't'}

	p := e.NewPut(name, func(yield func(remote.Chunk, error) bool) {
		for _, c := range want {
			if !yield(c, nil) {
				return
			}
		}
	})
	if err := p.Attempt(ctx, remote.Meter{}); err != nil {
		return fmt.Errorf("the put through Env.NewPut failed: %w", err)
	}

	stored := p.Stored()
	if len(stored) != len(want) {
		return fmt.Errorf("the put stored %d chunk ranges, want %d", len(stored), len(want))
	}

	var got []remote.Chunk

	for c, err := range e.Store.Get(ctx, name, stored, remote.Meter{}) {
		if err != nil {
			return fmt.Errorf("the get through Env.Store failed after %d chunks: %w", len(got), err)
		}

		got = append(got, remote.Chunk{Hash: c.Hash, Bytes: slices.Clone(c.Bytes)})
	}

	if len(got) != len(want) {
		return fmt.Errorf("the get through Env.Store yielded %d chunks, want %d", len(got), len(want))
	}

	for i := range want {
		if got[i].Hash != want[i].Hash || !bytes.Equal(got[i].Bytes, want[i].Bytes) {
			return fmt.Errorf("chunk %d read back through Env.Store as %x %q, want %x %q", i, got[i].Hash, got[i].Bytes, want[i].Hash, want[i].Bytes)
		}
	}

	body, _, err := e.Remote.Get(ctx, name, remote.Range{})
	if err != nil {
		return fmt.Errorf("the block put is not found in Env.Remote: %w", err)
	}

	_, err = io.Copy(io.Discard, body)
	if cerr := body.Close(); err == nil {
		err = cerr
	}

	if err != nil {
		return fmt.Errorf("reading the block from Env.Remote: %w", err)
	}

	return nil
}
