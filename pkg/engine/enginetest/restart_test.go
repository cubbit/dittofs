package enginetest

import (
	"bytes"
	"errors"
	"testing"

	"github.com/cubbit/dittofs/pkg/metadata/kv/keys"
)

// Each restart that hands Start every bound share hands it the second share
// exactly when the stopped process had it bound, the first share always, and
// the plain restart after it hands only the first again.
func TestRestartsHandStartEveryBoundShare(t *testing.T) {
	controls := []struct {
		name    string
		restart func(t *testing.T, f *Fixture)
	}{
		{"CrashAll", func(t *testing.T, f *Fixture) { f.CrashAll() }},
		{"CrashAllAfter", func(t *testing.T, f *Fixture) { f.CrashAllAfter(func() {}) }},
		{"RestartAllAnsweringStart", func(t *testing.T, f *Fixture) {
			if err := f.RestartAllAnsweringStart(func() {}); err != nil {
				t.Fatalf("RestartAllAnsweringStart: %v", err)
			}
		}},
	}
	for _, c := range controls {
		for _, bound := range []bool{true, false} {
			name := c.name + "/only the first bound"
			if bound {
				name = c.name + "/both bound"
			}
			t.Run(name, func(t *testing.T) {
				f := New(t)
				if bound {
					if err := f.E.Bind(t.Context(), f.Second); err != nil {
						t.Fatalf("Bind the second share: %v", err)
					}
				}
				first, second := f.ShareOpens(f.Share.Tag), f.ShareOpens(f.Second.Tag)
				c.restart(t, f)
				if got := f.ShareOpens(f.Share.Tag) - first; got != 1 {
					t.Errorf("opens of the first share's tag in the restart = %d, want 1", got)
				}
				want := int64(0)
				if bound {
					want = 1
				}
				if got := f.ShareOpens(f.Second.Tag) - second; got != want {
					t.Errorf("opens of the second share's tag in the restart, bound %v = %d, want %d", bound, got, want)
				}
				second = f.ShareOpens(f.Second.Tag)
				f.Restart()
				if got := f.ShareOpens(f.Second.Tag) - second; got != 0 {
					t.Errorf("opens of the second share's tag in the plain restart after %s = %d, want 0", c.name, got)
				}
			})
		}
	}
}

// RestartAllAnsweringStart answers a Start whose start transaction fails on
// the second share, the write of its version limit, as its error: the write
// is made only for a share Start was handed.
func TestRestartAllAnsweringStartAnswersStartsError(t *testing.T) {
	f := New(t)
	if err := f.E.Bind(t.Context(), f.Second); err != nil {
		t.Fatalf("Bind the second share: %v", err)
	}
	err := f.RestartAllAnsweringStart(func() {
		limit := append(keys.ID([]byte{keys.KindS}, f.Second.ID[:]), keys.SVl)
		f.FailUpdatesSetting(func(key []byte) bool { return bytes.Equal(key, limit) })
	})
	if !errors.Is(err, ErrMatchedUpdate) {
		t.Fatalf("RestartAllAnsweringStart with the second share's version-limit write failing = %v, want the injected %v", err, ErrMatchedUpdate)
	}
	if f.E != nil {
		t.Errorf("f.E after the failed Start = %v, want nil", f.E)
	}
}
