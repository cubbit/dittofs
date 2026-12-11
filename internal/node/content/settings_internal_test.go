package content

import (
	"testing"

	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/journal/journaltest"
)

// A device's stock replaces only its streams and spare target: the rest of
// the node's settings, the segment cap included, survives the overlay.
func TestWithSettingsKeepsTheBaseFields(t *testing.T) {
	t.Parallel()

	var base journal.Settings
	journaltest.SetSegmentCap(&base, 1<<20)
	base.MaxBytes = 1234
	base.IdleSealBytes = 5678
	base.Streams = 8
	base.SpareTarget = 8

	got := journal.SettingsOf(withSettings(
		[]journal.Option{journal.WithSettings(base)},
		journal.Settings{Streams: 2, SpareTarget: 2},
	)...)

	if got.MaxBytes != 1234 || got.IdleSealBytes != 5678 {
		t.Errorf("the overlay dropped base settings: MaxBytes %d, IdleSealBytes %d", got.MaxBytes, got.IdleSealBytes)
	}
	if got.Streams != 2 || got.SpareTarget != 2 {
		t.Errorf("the overlay did not apply the stock: streams %d, spare target %d", got.Streams, got.SpareTarget)
	}
	if cap := journal.SegmentCapOf(got); cap != 1<<20 {
		t.Errorf("the overlay dropped the segment cap: got %d, want %d", cap, 1<<20)
	}
}
