//go:build journal_conformance

package conformance

import (
	"testing"

	"github.com/cubbit/dittofs/pkg/journal/journaltest"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/model"
)

// TestModel_RecordedMarksReachTheOpen runs sequences that record the marks
// their syncs returned and then lose the storage, over the real journal: the
// open after each crash is handed the marks the sequence recorded, and must
// serve every synced byte, neither refusing a tail the marks prove nor losing
// one they do not name. Each sequence is held to having recorded marks and
// crashed, so the open really was handed some.
func TestModel_RecordedMarksReachTheOpen(t *testing.T) {
	w := func(file int, off int64) model.Step {
		return model.Step{Op: model.OpWrite, File: file, Share: file % 2, Off: off, Len: 64, Byte: byte(file + 1)}
	}
	sync := func(file int) model.Step { return model.Step{Op: model.OpSync, File: file, Share: file % 2} }
	read := func(file int) model.Step { return model.Step{Op: model.OpRead, File: file, Share: file % 2, Len: 512} }
	rec := func(which uint8) model.Step { return model.Step{Op: model.OpMarksRecorded, Pick: which} }
	crash := model.CrashStep(model.CrashLost, 0)

	cases := map[string][]model.Step{
		"the last sync's marks": {w(0, 0), sync(0), rec(1), w(0, 66), crash, read(0)},
		"an older sync's marks": {w(0, 0), sync(0), w(1, 0), sync(1), w(0, 66), sync(0), rec(2), w(0, 140), crash, read(0), read(1), {Op: model.OpReopen}, read(0)},
		"none recorded":         {w(0, 0), sync(0), rec(0), crash, read(0)},
		"marks of a segment repacked away": {
			{Op: model.OpWrite, Len: 1024}, {Op: model.OpWrite, Len: 1024, Byte: 2}, sync(0), rec(1),
			{Op: model.OpDelete}, {Op: model.OpRepack}, crash, read(0),
		},
	}
	for name, steps := range cases {
		t.Run(name, func(t *testing.T) {
			open, reached := journaltest.ModelTargets(t)
			model.Check(t, "marks.txt", steps, open, name)
			got := reached()
			if want := name != "none recorded"; (got.Recorded > 0) != want {
				t.Errorf("restarts with recorded marks: %d, want some: %v", got.Recorded, want)
			}
			if got.Crashes == 0 {
				t.Error("no crash reached the journal, want one: the open was never handed the marks")
			}
		})
	}
}
