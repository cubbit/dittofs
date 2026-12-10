package enginetest

import "testing"

// TestMissingIsInOrder checks missing names the first component asked and not
// built in the order carver, chain, syncer, Refs, whatever order the options
// asked in, since every row's message names only that first one.
func TestMissingIsInOrder(t *testing.T) {
	all := []component{carver, chain, syncer, refs}
	cases := []struct {
		name   string
		asked  []component
		built  []component
		want   component
		wantOK bool
	}{
		{name: "nothing asked", asked: nil, built: nil},
		{name: "nothing asked, all built", asked: nil, built: all},
		{name: "all asked, all built", asked: all, built: all},
		{name: "all asked, none built", asked: all, want: carver, wantOK: true},
		{name: "all asked in reverse", asked: []component{refs, syncer, chain, carver}, want: carver, wantOK: true},
		{name: "carver built", asked: all, built: []component{carver}, want: chain, wantOK: true},
		{name: "carver and chain built", asked: all, built: []component{carver, chain}, want: syncer, wantOK: true},
		{name: "all but Refs built", asked: all, built: []component{carver, chain, syncer}, want: refs, wantOK: true},
		{name: "Refs and syncer asked", asked: []component{refs, syncer}, want: syncer, wantOK: true},
		{name: "Refs and chain asked", asked: []component{refs, chain}, want: chain, wantOK: true},
		{name: "chain asked, chain built", asked: []component{chain}, built: []component{chain}},
		{name: "syncer asked, others built", asked: []component{syncer}, built: []component{carver, chain, refs}, want: syncer, wantOK: true},
		{name: "Refs asked twice", asked: []component{refs, refs}, want: refs, wantOK: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := missing(tc.asked, tc.built)
			if ok != tc.wantOK || (ok && got != tc.want) {
				t.Errorf("missing(%v, %v) = %v, %v; want %v, %v", tc.asked, tc.built, got, ok, tc.want, tc.wantOK)
			}
		})
	}
}
