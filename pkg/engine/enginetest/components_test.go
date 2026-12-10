package enginetest

import "testing"

// TestMissingIsInOrder checks, over every subset asked and every subset built,
// that New's refusal names the first component asked and not built in the
// order carver, chain, syncer, Refs, whatever order the options asked in,
// with D1's exact text: every row's known failure matches on that text.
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
	}
}

// TestRefuseControlText checks a control's refusal carries D1's exact text.
func TestRefuseControlText(t *testing.T) {
	const want = "fixture: the gates' switch is not built"
	if got := refuseControl("the gates' switch"); got != want {
		t.Errorf("refuseControl(%q) = %q, want %q", "the gates' switch", got, want)
	}
}
