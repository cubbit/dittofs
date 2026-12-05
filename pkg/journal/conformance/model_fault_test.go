//go:build journal_conformance

package conformance

import (
	"testing"

	"github.com/cubbit/dittofs/pkg/journal/journaltest"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/model"
)

// TestModel_TornWritesAndTheTimer runs sequences with a torn write and with the
// clock moved past the sync bound over the real journal, one row per rule the
// model decides. A torn write fails with the device's error and changes
// nothing a read, a sync or a crash shows, and the writes after it are made as
// if none had been; the clock moving syncs what no Sync covered, and the model
// allows each unsynced record to survive a crash or be lost, so the rows hold
// the comparison to what the journal then serves.
//
// Files 0 and 2 append to one stream and file 1 to the other, so a tear armed
// behind a write of file 0 meets the next write of file 0 or 2, and waits for
// one when the next write is file 1's.
func TestModel_TornWritesAndTheTimer(t *testing.T) {
	w := func(file int, off, n int64, b byte) model.Step {
		return model.Step{Op: model.OpWrite, File: file, Share: file % 2, Off: off, Len: n, Byte: b}
	}
	sync := func(file int) model.Step { return model.Step{Op: model.OpSync, File: file, Share: file % 2} }
	read := func(file int) model.Step { return model.Step{Op: model.OpRead, File: file, Share: file % 2, Len: 128} }
	tear := func(n int64) model.Step { return model.Step{Op: model.OpTornWrite, Off: n} }
	advance := func(n int64) model.Step { return model.Step{Op: model.OpAdvance, Off: n} }
	arm := model.Step{Op: model.OpFailWindow}
	crash := model.CrashStep(model.CrashLost, 0)

	cases := []struct {
		name  string
		steps []model.Step
		tears bool // the row tears a write
	}{
		{"a torn write fails and changes nothing, the next write is made", []model.Step{
			w(0, 0, 32, 1), sync(0), tear(8), w(0, 32, 32, 2), read(0), w(0, 32, 32, 3), sync(0), read(0), crash, read(0),
		}, true},
		{"a tear keeping the whole record leaves the write whole", []model.Step{
			w(0, 0, 32, 1), tear(1024), w(2, 0, 32, 2), read(2), sync(0), sync(2), crash, read(0), read(2),
		}, false},
		{"a tear keeping one byte", []model.Step{
			w(0, 0, 32, 1), tear(1), w(0, 32, 32, 2), sync(0), read(0),
		}, true},
		{"a tear meets the write that rolls the segment", []model.Step{
			w(0, 0, 1024, 1), tear(8), w(0, 1024, 1024, 2), w(0, 2048, 1024, 3), sync(0), read(0), crash, read(0),
		}, true},
		{"a tear waits for a write of its own stream", []model.Step{
			w(0, 0, 32, 1), tear(8), w(1, 0, 32, 2), read(1), w(0, 32, 32, 3), read(0), sync(0), sync(1),
		}, true},
		{"unsynced writes before a tear are synced by the sync after it", []model.Step{
			w(0, 0, 32, 1), w(1, 0, 32, 4), w(2, 0, 32, 2), tear(8), w(0, 32, 32, 3), sync(0), sync(2), crash, read(0), read(2),
		}, true},
		{"a tear then a failed window", []model.Step{
			w(0, 0, 32, 1), tear(8), w(0, 32, 32, 2), w(0, 64, 32, 3), arm, sync(0), read(0), sync(0), crash, read(0),
		}, true},
		{"a tear replaced by a window arm never fires", []model.Step{
			w(0, 0, 32, 1), tear(8), arm, w(0, 32, 32, 2), sync(0), read(0),
		}, false},
		{"a tear cleared by a restart never fires", []model.Step{
			w(0, 0, 32, 1), sync(0), tear(8), crash, w(0, 32, 32, 2), read(0),
		}, false},
		{"a tear with no write behind it does nothing", []model.Step{
			tear(8), w(0, 0, 32, 1), sync(0), read(0),
		}, false},
		{"the timer's sync leaves the live state as it was", []model.Step{
			w(0, 0, 64, 1), advance(1), read(0), w(0, 64, 64, 2), advance(4), read(0), sync(0), read(0),
		}, false},
		{"an unsynced write meets the timer and a crash", []model.Step{
			w(0, 0, 64, 1), advance(2), crash, read(0), w(0, 0, 64, 2), advance(1), crash, read(0),
		}, false},
		{"the timer between syncs moves the marks on and the recorded ones open", []model.Step{
			w(0, 0, 64, 1), sync(0), {Op: model.OpMarksRecorded, Pick: 1}, w(0, 64, 64, 2), advance(1), sync(0), crash, read(0),
		}, false},
		{"the timer meets a failed window's arm", []model.Step{
			w(0, 0, 64, 1), arm, advance(2), sync(0), read(0), sync(0), crash, read(0),
		}, false},
		{"the timer after a torn write", []model.Step{
			w(0, 0, 64, 1), tear(8), w(0, 64, 64, 2), advance(2), read(0), crash, read(0),
		}, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			open, reached := journaltest.ModelTargets(t)
			model.Check(t, "torn.txt", c.steps, open, c.name)
			if got := reached().Tears; (got > 0) != c.tears {
				t.Errorf("torn writes: %d, want some: %v", got, c.tears)
			}
		})
	}
}
