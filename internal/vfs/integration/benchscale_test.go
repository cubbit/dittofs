package integration

import (
	"fmt"
	"testing"

	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/journal/journaltest"
)

// benchScaleEnv picks the engine benchmarks' scale: unset or "full" is the
// composition RFC 8 §15.4's figures are read from; "small" is the hosted
// runner's, which only checks that every benchmark still runs.
const benchScaleEnv = "DITTOFS_STRESS_SCALE"

// benchSmallSegmentCap is the segment size at the small scale. The journal's
// first spare stock, which a composition fills before it starts, comes to
// about 1.5 GiB rather than 24.5 GiB, and a B5 composition's writes still fit
// in that first stock, as they do at the format's own size; with 4 MiB
// segments B5's bursts were refused for capacity.
const benchSmallSegmentCap = 16 << 20

// benchScaleOf is s at the scale value names, or an error naming the value
// when it names no scale.
func benchScaleOf(value string, s journal.Settings) (journal.Settings, error) {
	switch value {
	case "", "full":
		return s, nil
	case "small":
		journaltest.SetSegmentCap(&s, benchSmallSegmentCap)

		return s, nil
	default:
		return journal.Settings{}, fmt.Errorf("%s=%q: want small or full", benchScaleEnv, value)
	}
}

func TestBenchScaleOf(t *testing.T) {
	in := journal.Settings{SpareTarget: 80}
	small := in
	journaltest.SetSegmentCap(&small, 16<<20)

	for _, c := range []struct {
		value   string
		want    journal.Settings
		wantCap int64
		err     string
	}{
		{"", in, journaltest.SegmentCap, ""},
		{"full", in, journaltest.SegmentCap, ""},
		{"small", small, 16 << 20, ""},
		{"SMALL", journal.Settings{}, 0, `DITTOFS_STRESS_SCALE="SMALL": want small or full`},
		{"small ", journal.Settings{}, 0, `DITTOFS_STRESS_SCALE="small ": want small or full`},
		{"1", journal.Settings{}, 0, `DITTOFS_STRESS_SCALE="1": want small or full`},
	} {
		got, err := benchScaleOf(c.value, in)
		if c.err != "" {
			if err == nil || err.Error() != c.err {
				t.Errorf("%q: error %v, want %s", c.value, err, c.err)
			}

			continue
		}

		if err != nil {
			t.Errorf("%q: %v", c.value, err)

			continue
		}

		if got != c.want {
			t.Errorf("%q: settings %+v, want %+v", c.value, got, c.want)
		}

		if n := journal.SegmentCapOf(got); n != c.wantCap {
			t.Errorf("%q: segment cap %d, want %d", c.value, n, c.wantCap)
		}
	}
}
