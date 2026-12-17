package engine_test

import (
	"bytes"
	"testing"

	"github.com/cubbit/dittofs/pkg/engine"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
)

// blockTarget is a block target, the smallest a namespace may set.
const blockTarget = 1 << 20

// Write counts the bytes it staged on the file's state, which offloadDue
// reads as the file's dirty bytes: two writes of half a block target add up
// to the target, and a pass's Done for the file zeroes the count.
func TestWriteCountsStagedBytes(t *testing.T) {
	u := newUnit(t)
	if got := u.e.UploadWorkers(); got != engine.DefaultUploadWorkers {
		t.Errorf("UploadWorkers after New = %d, want %d", got, engine.DefaultUploadWorkers)
	}
	u.e.SetUploadWorkers(engine.DefaultUploadWorkers / 2)
	if got := u.e.UploadWorkers(); got != engine.DefaultUploadWorkers/2 {
		t.Errorf("UploadWorkers after SetUploadWorkers(%d) = %d", engine.DefaultUploadWorkers/2, got)
	}

	f := entity.NewFileID()
	half := bytes.Repeat([]byte{1}, blockTarget/2)
	for i := range 2 {
		if _, err := u.e.Write(t.Context(), u.share.ID, f, int64(i*len(half)), half, engine.WriteOpts{Done: func() {}}); err != nil {
			t.Fatalf("write %d: %v", i, err)
		}
	}

	if got := u.e.StagedBytes(f); got != blockTarget {
		t.Errorf("StagedBytes after two writes of half a block target = %d, want %d", got, blockTarget)
	}

	u.e.PassDone(f)
	if got := u.e.StagedBytes(f); got != 0 {
		t.Errorf("StagedBytes after the pass's Done = %d, want 0", got)
	}
}
