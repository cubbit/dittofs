package syncertest

import (
	"iter"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/syncer"
)

// wholeEnv is an Env with every field a row needs set and none of them able
// to answer: each interface embeds a nil one, so a call panics. The frame's
// rules read only whether a field is set, and no test here calls one.
func wholeEnv() Env {
	return Env{
		Syncer: struct{ syncer.Syncer }{},
		Store:  struct{ syncer.Store }{},
		Remote: struct{ remote.Store }{},
		NewPut: func(remote.Name, iter.Seq2[remote.Chunk, error]) Put { return Put{} },
		Chunk:  func([]byte) remote.Chunk { return remote.Chunk{} },
		Wait:   func(<-chan struct{}) {},
	}
}

// Each field an Env lacks is named, in declaration order, and a whole Env
// lacks none.
func TestMissingNamesEachNilField(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*Env)
		want []string
	}{
		{"whole", func(*Env) {}, nil},
		{"no Syncer", func(e *Env) { e.Syncer = nil }, []string{"Syncer"}},
		{"no Store", func(e *Env) { e.Store = nil }, []string{"Store"}},
		{"no Remote", func(e *Env) { e.Remote = nil }, []string{"Remote"}},
		{"no NewPut", func(e *Env) { e.NewPut = nil }, []string{"NewPut"}},
		{"no Chunk", func(e *Env) { e.Chunk = nil }, []string{"Chunk"}},
		{"no Wait", func(e *Env) { e.Wait = nil }, []string{"Wait"}},
		{"empty", func(e *Env) { *e = Env{} }, []string{"Syncer", "Store", "Remote", "NewPut", "Chunk", "Wait"}},
	} {
		e := wholeEnv()
		tc.edit(&e)

		if got := missing(e); !slices.Equal(got, tc.want) {
			t.Errorf("%s: missing = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// Each fault a row needs and the opener leaves nil is named, every field of
// Faults by its own name, and a fault the opener gives is not.
func TestLackingNamesEachNilFault(t *testing.T) {
	undo := func() (func(), bool) { return func() {}, true }
	all := Faults{
		Fail: func(remote.Direction, error, int) (func(), bool) { return undo() },
		Lose: func(int) (func(), bool) { return undo() },
		Cut:  func(remote.Direction, int64, int) (func(), bool) { return undo() },
		Flip: func(int64, int) (func(), bool) { return undo() },
		Hold: func(remote.Direction, int64, int) (func(), bool) { return undo() },
		Link: func(_, _ time.Duration) (func(), bool) { return undo() },
		Drop: func(int) (func(), bool) { return undo() },
	}
	every := []string{"Fail", "Lose", "Cut", "Flip", "Hold", "Link", "Drop"}

	for _, tc := range []struct {
		name  string
		f     Faults
		needs []string
		want  []string
	}{
		{"needs nothing", Faults{}, nil, nil},
		{"all given", all, every, nil},
		{"none given", Faults{}, every, every},
		{"one of two given", Faults{Fail: all.Fail}, []string{"Fail", "Hold"}, []string{"Hold"}},
		{"only Drop missing", func() Faults { f := all; f.Drop = nil; return f }(), every, []string{"Drop"}},
	} {
		if got := lacking(tc.f, tc.needs); !slices.Equal(got, tc.want) {
			t.Errorf("%s: lacking(%q) = %q, want %q", tc.name, tc.needs, got, tc.want)
		}
	}
}

// A need naming no field of Faults panics, naming it, rather than skip its
// row for good.
func TestLackingPanicsOnAnUnknownFault(t *testing.T) {
	defer func() {
		r := recover()
		if s, _ := r.(string); !strings.Contains(s, "Faults has no field Faill") {
			t.Errorf("lacking with a misspelt need recovered %v, want a panic naming Faill", r)
		}
	}()

	lacking(Faults{}, []string{"Faill"})
}

// A skip's message names the row and what it lacks.
func TestSkippedNamesTheRowAndWhatItLacks(t *testing.T) {
	got := skipped("upload retries", `faults ["Lose"], which the opener cannot give`)
	for _, want := range []string{"row upload retries skipped", `faults ["Lose"]`} {
		if !strings.Contains(got, want) {
			t.Errorf("skipped = %q, want it to hold %q", got, want)
		}
	}
}

// A row whose fault the opener leaves nil, or whose mode it cannot select, is
// reported skipped and its body never runs; a row the opener serves runs. No
// row here calls the Env it is given.
func TestARowTheOpenerCannotServeIsSkipped(t *testing.T) {
	open := func(_ *testing.T, m Mode) (Env, bool) {
		if m.Encrypt {
			return Env{}, false
		}

		e := wholeEnv()
		e.Faults.Fail = func(remote.Direction, error, int) (func(), bool) { return func() {}, true }

		return e, true
	}

	ran := map[string]bool{}
	body := func(t *testing.T, _ Env) { ran[t.Name()] = true }
	rs := []row{
		{name: "lacks Lose", needs: []string{"Fail", "Lose"}, body: body},
		{name: "lacks its mode", mode: Mode{Encrypt: true}, body: body},
		{name: "served", needs: []string{"Fail"}, body: body},
	}

	subs := map[string]*testing.T{}
	runRows(t, open, func(t *testing.T, f func(*testing.T)) { subs[t.Name()] = t; f(t) }, rs)

	for _, tc := range []struct {
		row     string
		skipped bool
	}{
		{"lacks_Lose", true},
		{"lacks_its_mode", true},
		{"served", false},
	} {
		name := t.Name() + "/" + tc.row

		sub, ok := subs[name]
		if !ok {
			t.Fatalf("row %s never ran through run", name)
		}

		if sub.Skipped() != tc.skipped || ran[name] == tc.skipped {
			t.Errorf("row %s: skipped %v, body ran %v; want skipped %v, body ran %v", name, sub.Skipped(), ran[name], tc.skipped, !tc.skipped)
		}
	}
}

// A case a Faults field refuses skips the row at once; an accepted one lets
// it go on.
func TestGivenSkipsARefusedCase(t *testing.T) {
	for _, ok := range []bool{false, true} {
		var sub *testing.T

		reached := false

		t.Run("case", func(t *testing.T) {
			sub = t
			given(t, ok, "Fail with remote.ErrThrottled")
			reached = true
		})

		if sub.Skipped() == ok || reached != ok {
			t.Errorf("given(ok %v): skipped %v, went on %v; want skipped %v, went on %v", ok, sub.Skipped(), reached, !ok, ok)
		}
	}
}
