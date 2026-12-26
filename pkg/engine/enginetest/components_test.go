package enginetest

import (
	"testing"

	"github.com/cubbit/dittofs/pkg/engine"
)

// TestMissingIsInOrder checks, over every subset asked and every subset built,
// that New's refusal names the first component asked and not built in the
// order carver, chain, syncer, Refs, whatever order the options asked in,
// with the refusal's exact text, which every row's known failure matches on.
func TestMissingIsInOrder(t *testing.T) {
	order := []component{carver, chain, syncer, refs}
	wantMsg := map[component]string{
		carver: "fixture: the carver is not composed",
		chain:  "fixture: the chain is not composed",
		syncer: "fixture: the syncer is not composed",
		refs:   "fixture: the Refs is not composed",
	}
	if len(order) != int(nComponents) {
		t.Fatalf("the test's order holds %d components, want %d", len(order), nComponents)
	}

	// subset is the components whose bits mask sets, listed last first, so
	// the order asked never matches the order checked.
	subset := func(mask int) []component {
		var out []component
		for i := len(order) - 1; i >= 0; i-- {
			if mask&(1<<i) != 0 {
				out = append(out, order[i])
			}
		}
		return out
	}

	for a := range 1 << len(order) {
		for b := range 1 << len(order) {
			asked, built := subset(a), subset(b)
			// The first component in order asked and not built, by its bit.
			want, wantOK := component(0), false
			for i, c := range order {
				if a&(1<<i) != 0 && b&(1<<i) == 0 {
					want, wantOK = c, true
					break
				}
			}

			got, ok := missing(asked, built)
			if ok != wantOK || (ok && got != want) {
				t.Errorf("missing(%v, %v) = %v, %v; want %v, %v", asked, built, got, ok, want, wantOK)
			}
			wantText := ""
			if wantOK {
				wantText = wantMsg[want]
			}
			msg, ok := refusal(asked, built)
			if ok != wantOK || msg != wantText {
				t.Errorf("refusal(%v, %v) = %q, %v; want %q, %v", asked, built, msg, ok, wantText, wantOK)
			}
		}
		if t.Failed() {
			return
		}
	}

	// A component asked twice is refused once, by its own name.
	twice := []component{refs, refs}
	if got, ok := missing(twice, nil); !ok || got != refs {
		t.Errorf("missing(%v, nil) = %v, %v; want %v, true", twice, got, ok, refs)
	}
	if msg, ok := refusal(twice, nil); !ok || msg != wantMsg[refs] {
		t.Errorf("refusal(%v, nil) = %q, %v; want %q, true", twice, msg, ok, wantMsg[refs])
	}
}

// TestRefuseText checks a control's refusal carries the refusal's exact text,
// which every row's known failure matches on.
func TestRefuseText(t *testing.T) {
	const want = "fixture: the gates' switch is not built"
	if got := refuse("the gates' switch"); got != want {
		t.Errorf("refuse(%q) = %q, want %q", "the gates' switch", got, want)
	}
}

// WithoutReadahead hands every start both of the fixture's shares with a
// read-ahead cap below one block; without it both keep the node's cap.
func TestWithoutReadaheadBindsEveryShareWithReadaheadOff(t *testing.T) {
	// Each fixture runs in its own subtest, so one's profiler watch ends
	// before the next begins.
	for _, c := range []struct {
		name string
		opts []Option
		want int64
	}{
		{"with the option", []Option{WithoutReadahead()}, noReadaheadBytes},
		{"without it", nil, ShareSettings.ReadaheadBytes},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := New(t, c.opts...)
			for _, s := range []engine.Share{f.Share, f.Second} {
				if s.Settings.ReadaheadBytes != c.want {
					t.Errorf("share %v bound with readahead.max_bytes %d, want %d", s.ID, s.Settings.ReadaheadBytes, c.want)
				}
			}
		})
	}
}
