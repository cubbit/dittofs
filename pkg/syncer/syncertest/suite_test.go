package syncertest

import (
	"fmt"
	"iter"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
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
		NewPut: func(iter.Seq2[remote.Chunk, error]) Put { panic("wholeEnv's NewPut called") },
		Chunk:  func([]byte) remote.Chunk { panic("wholeEnv's Chunk called") },
		Wait:   func(<-chan struct{}) { panic("wholeEnv's Wait called") },

		MaxChunk:    1,
		BlockTarget: 1,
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
		{"no MaxChunk", func(e *Env) { e.MaxChunk = 0 }, []string{"MaxChunk"}},
		{"no BlockTarget", func(e *Env) { e.BlockTarget = 0 }, []string{"BlockTarget"}},
		{"empty", func(e *Env) { *e = Env{} }, []string{"Syncer", "Store", "Remote", "NewPut", "Chunk", "Wait", "MaxChunk", "BlockTarget"}},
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
	all := Faults{
		Fail: func(remote.Direction, error, int) (func(), bool) { return nil, true },
		Lose: func(int) (func(), bool) { return nil, true },
		Cut:  func(remote.Direction, int64, int) (func(), bool) { return nil, true },
		Flip: func(int64, int) (func(), bool) { return nil, true },
		Hold: func(remote.Direction, int64, int) (func(), bool) { return nil, true },
		Link: func(_, _ time.Duration) (func(), bool) { return nil, true },
		Drop: func(int) (func(), bool) { return nil, true },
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

// A row the opener cannot serve is refused with a message naming the row and
// what it lacks: the mode before the faults, and every fault missing; a row
// it serves is not refused.
func TestRefusalNamesTheRowAndWhatItLacks(t *testing.T) {
	fail := Faults{Fail: func(remote.Direction, error, int) (func(), bool) { return nil, true }}

	for _, tc := range []struct {
		name     string
		r        row
		selected bool
		f        Faults
		want     []string // each a part of the message; none means no refusal
	}{
		{"served", row{name: "retries", needs: []string{"Fail"}}, true, fail, nil},
		{"mode refused", row{name: "sealed", mode: Mode{Encrypt: true}, needs: []string{"Lose"}}, false, Faults{}, []string{"row sealed skipped", "mode {Checksum:0 PickChecksum:false Encrypt:true}", "cannot select"}},
		{"faults lacking", row{name: "lost reply", needs: []string{"Fail", "Lose", "Drop"}}, true, fail, []string{"row lost reply skipped", `faults ["Lose" "Drop"]`, "cannot give"}},
	} {
		got := refusal(tc.r, tc.selected, tc.f)
		if tc.want == nil && got != "" {
			t.Errorf("%s: refusal = %q, want none", tc.name, got)
		}

		for _, w := range tc.want {
			if !strings.Contains(got, w) {
				t.Errorf("%s: refusal = %q, want it to hold %q", tc.name, got, w)
			}
		}
	}
}

// A row list naming a fault Faults lacks, or two rows of one name, panics
// before any row runs.
func TestCheckRefusesAMisspeltFaultAndADuplicateRow(t *testing.T) {
	for _, tc := range []struct {
		name string
		rs   []row
		want string
	}{
		{"misspelt fault behind a refused mode", []row{{name: "a", mode: Mode{Encrypt: true}, needs: []string{"Faill"}}}, "Faults has no field Faill"},
		{"duplicate name", []row{{name: "a"}, {name: "a"}}, "two rows are named a"},
		{"duplicate once spaces are underscores", []row{{name: "lost reply"}, {name: "lost_reply"}}, "two rows are named lost_reply"},
		{"named as the read-back check", []row{{name: "ReadBack"}}, "named as Run's read-back check"},
		{"a checksum not picked", []row{{name: "a", mode: Mode{Checksum: remote.ChecksumCRC32C}}}, "names a Checksum without PickChecksum"},
	} {
		func() {
			defer func() {
				if s, _ := recover().(string); !strings.Contains(s, tc.want) {
					t.Errorf("%s: check recovered %q, want a panic holding %q", tc.name, s, tc.want)
				}
			}()

			check(tc.rs)
		}()
	}
}

// A row whose mode the opener cannot select, whose fault it leaves nil, or
// one of whose cases a fault refuses, is reported skipped and its body never
// runs past the refusal; a row the opener serves runs. Both ways a row is
// run are held: a plain call, and synctest.Test, which runs the row on a T of
// its own. The skips reported here are planted. No row calls its Env.
func TestARowTheOpenerCannotServeIsSkipped(t *testing.T) {
	open := func(_ *testing.T, m Mode) (Env, bool) {
		if m.Encrypt {
			return Env{}, false
		}

		e := wholeEnv()
		e.Faults.Fail = func(remote.Direction, error, int) (func(), bool) { return nil, false }

		return e, true
	}

	for _, runner := range []struct {
		name string
		run  func(*testing.T, func(*testing.T))
	}{
		{"plain", func(t *testing.T, f func(*testing.T)) { f(t) }},
		{"synctest", synctest.Test},
	} {
		t.Run(runner.name, func(t *testing.T) {
			ran := map[string]bool{}
			body := func(t *testing.T, _ Env) { ran[t.Name()] = true }
			rs := []row{
				{name: "lacks Lose", needs: []string{"Fail", "Lose"}, body: body},
				{name: "lacks its mode", mode: Mode{Encrypt: true}, body: body},
				{name: "refused case", needs: []string{"Fail"}, body: func(t *testing.T, e Env) {
					_, ok := e.Faults.Fail(remote.DirPut, remote.ErrThrottled, 1)
					given(t, ok, "Fail with remote.ErrThrottled")
					body(t, e)
				}},
				{name: "served", needs: []string{"Fail"}, body: body},
			}

			subs := map[string]*testing.T{}
			runRows(t, open, func(t *testing.T, f func(*testing.T)) { subs[t.Name()] = t; runner.run(t, f) }, rs, func(Mode) bool { return true })

			for _, tc := range []struct {
				row     string
				skipped bool
			}{
				{"lacks_Lose", true},
				{"lacks_its_mode", true},
				{"refused_case", true},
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
		})
	}
}

// A case a Faults field refuses skips the row at once; an accepted one lets
// it go on. The skip reported here is planted.
func TestGivenSkipsARefusedCase(t *testing.T) {
	for _, ok := range []bool{false, true} {
		var sub *testing.T

		reached := false

		t.Run(fmt.Sprint("ok=", ok), func(t *testing.T) {
			sub = t
			given(t, ok, "Fail with remote.ErrThrottled")
			reached = true
		})

		if sub.Skipped() == ok || reached != ok {
			t.Errorf("given(ok %v): skipped %v, went on %v; want skipped %v, went on %v", ok, sub.Skipped(), reached, !ok, ok)
		}
	}
}

// Each Mode the rows use is read back once, the zero Mode first, so a row in
// a mode the opener ignores cannot pass unchecked.
func TestModesListsEachModeOnceZeroFirst(t *testing.T) {
	enc := Mode{Encrypt: true}
	sum := Mode{Checksum: remote.ChecksumCRC32C, PickChecksum: true}
	none := Mode{PickChecksum: true}
	rs := []row{{name: "a", mode: enc}, {name: "b"}, {name: "c", mode: sum}, {name: "d", mode: enc}, {name: "e", mode: none}}

	if got, want := modes(rs), []Mode{{}, enc, sum, none}; !slices.Equal(got, want) {
		t.Errorf("modes = %+v, want %+v", got, want)
	}

	names := map[string]Mode{}
	for _, m := range []Mode{{}, enc, sum, none, {Encrypt: true, PickChecksum: true}} {
		if prev, ok := names[readBackName(m)]; ok {
			t.Errorf("readBackName(%+v) = %q, also the name of %+v", m, readBackName(m), prev)
		}

		names[readBackName(m)] = m
	}
}

// A row that picks remote.ChecksumNone reaches the opener as None, though
// None is the zero of remote.Checksum; a row that picks none takes the
// store's own. The opener here reads what each row's mode puts with.
func TestARowPickingNoneReachesTheOpenerAsNone(t *testing.T) {
	const own = remote.ChecksumCRC32C

	got := map[string]remote.Checksum{}
	open := func(t *testing.T, m Mode) (Env, bool) {
		got[t.Name()] = m.Sum(own)
		return wholeEnv(), true
	}

	body := func(*testing.T, Env) {}
	rs := []row{
		{name: "none", mode: Mode{PickChecksum: true, Checksum: remote.ChecksumNone}, body: body},
		{name: "md5", mode: Mode{PickChecksum: true, Checksum: remote.ChecksumMD5}, body: body},
		{name: "own", body: body},
	}
	runRows(t, open, func(t *testing.T, f func(*testing.T)) { f(t) }, rs, func(Mode) bool { return true })

	for _, tc := range []struct {
		row  string
		want remote.Checksum
	}{
		{"none", remote.ChecksumNone},
		{"md5", remote.ChecksumMD5},
		{"own", own},
	} {
		name := t.Name() + "/" + tc.row
		if s, ok := got[name]; !ok || s != tc.want {
			t.Errorf("row %s: the opener put with checksum %d (opened %v), want %d", name, s, ok, tc.want)
		}
	}
}

// A block read back in an encrypting mode fails when a chunk's plain bytes
// show in the remote store; a plain mode does not look.
func TestSealedRefusesPlainBytesWhenEncrypting(t *testing.T) {
	plain := [][]byte{[]byte("first"), []byte("second")}
	leak := []byte("header first index")

	for _, tc := range []struct {
		name string
		raw  []byte
		m    Mode
		fail bool
	}{
		{"encrypting, plain shows", leak, Mode{Encrypt: true}, true},
		{"encrypting, sealed", []byte("\x8a\x01\xfe"), Mode{Encrypt: true}, false},
		{"plain mode", leak, Mode{}, false},
	} {
		if err := sealed(tc.raw, plain, tc.m); (err != nil) != tc.fail {
			t.Errorf("%s: sealed = %v, want failure %v", tc.name, err, tc.fail)
		}
	}
}

// A row whose mode was not read back, because a -run filter left the check
// out or it was skipped, is skipped and its body never runs.
func TestARowWhoseModeWasNotReadBackIsSkipped(t *testing.T) {
	open := func(*testing.T, Mode) (Env, bool) { return wholeEnv(), true }
	ran := false
	subs := map[string]*testing.T{}

	runRows(t, open, func(t *testing.T, f func(*testing.T)) { subs[t.Name()] = t; f(t) },
		[]row{{name: "unread", body: func(*testing.T, Env) { ran = true }}}, func(Mode) bool { return false })

	sub := subs[t.Name()+"/unread"]
	if sub == nil {
		t.Fatal("row unread never ran through run")
	}

	if !sub.Skipped() || ran {
		t.Errorf("row unread: skipped %v, body ran %v; want skipped true, body ran false", sub.Skipped(), ran)
	}
}
