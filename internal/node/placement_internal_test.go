package node

import (
	"reflect"
	"testing"
)

// judgePlacement returns every journal on the store's filesystem, with or
// without a maximum, and none on another.
func TestJudgePlacement(t *testing.T) {
	const (
		storeDev    uint64 = 7
		otherDev    uint64 = 9
		maxOfOneGiB int64  = 1 << 30
		noMaximum   int64  = 0
	)
	bounded := placed{Path: "/srv/j-bounded", Dev: storeDev, MaxBytes: maxOfOneGiB}
	unbounded := placed{Path: "/srv/j-unbounded", Dev: storeDev, MaxBytes: noMaximum}
	apart := placed{Path: "/elsewhere/j", Dev: otherDev, MaxBytes: noMaximum}
	for _, tc := range []struct {
		name       string
		journals   []placed
		wantBeside []placed
	}{
		{name: "apart, no maximum", journals: []placed{apart}},
		{name: "beside, with a maximum", journals: []placed{bounded}, wantBeside: []placed{bounded}},
		{name: "beside, no maximum", journals: []placed{unbounded}, wantBeside: []placed{unbounded}},
		{
			name:       "bounded and unbounded beside it, one apart",
			journals:   []placed{bounded, apart, unbounded},
			wantBeside: []placed{bounded, unbounded},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := judgePlacement(storeDev, tc.journals); !reflect.DeepEqual(got, tc.wantBeside) {
				t.Errorf("judgePlacement's journals beside the store: got %+v, want %+v", got, tc.wantBeside)
			}
		})
	}
}
