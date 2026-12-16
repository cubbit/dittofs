package engine_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/engine"
	"github.com/cubbit/dittofs/pkg/engine/enginetest"
	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/vfs/vfserr"
)

// A removal commits although its stream moved to a later segment, and marked
// it, before a group commit read the mark of the removal's record: the
// stream's one mark then never covers that record again.
func TestARemovalItsStreamsMarkPassedCommits(t *testing.T) {
	const (
		segmentCap = 1 << 20
		backstop   = 10 * time.Second
	)
	f := enginetest.New(t, enginetest.WithSegmentCap(segmentCap))
	ctx, cancel := context.WithTimeout(t.Context(), backstop)
	defer cancel()
	write := func(id entity.FileID, p []byte) {
		t.Helper()
		for {
			_, err := f.E.Write(ctx, f.Share.ID, id, 0, p, engine.WriteOpts{Done: func() {}})
			if err == nil {
				return
			}
			if !errors.Is(err, vfserr.ErrDelay) || ctx.Err() != nil {
				t.Fatalf("write: %v", err)
			}
			time.Sleep(time.Millisecond) // the pool makes its spares in real time
		}
	}
	_, file := f.File("file")
	_, other := f.File("other")
	write(file, []byte("0123456789"))
	write(other, []byte("0123456789"))

	// Another file's truncate holds a group commit that has read its marks.
	entered, release := f.HoldNextCommit()
	held, truncated := make(chan error, 1), make(chan error, 1)
	go func() { held <- f.E.Truncate(ctx, f.Share.ID, other, 5) }()
	<-entered
	before := len(f.Syncs())
	go func() { truncated <- f.E.Truncate(ctx, f.Share.ID, file, 5) }()
	for len(f.Syncs()) == before {
		if ctx.Err() != nil {
			t.Fatal("the truncate never synced its record")
		}
		time.Sleep(time.Millisecond)
	}
	marks := f.Syncs()[before].Marks
	if len(marks) != 1 {
		t.Fatalf("the truncate's sync returned marks %+v, want its record's", marks)
	}

	passed := func() bool {
		for _, m := range f.JournalSyncMarks() {
			if m.Stream == marks[0].Stream {
				return m.Segment != marks[0].Segment
			}
		}
		return false
	}
	for i := 0; !passed(); i++ {
		_, id := f.File(fmt.Sprintf("filler%d", i))
		write(id, bytes.Repeat([]byte("x"), segmentCap/4))
		if _, err := f.Handle().Sync(ctx, journal.NewFileID(id)); err != nil {
			t.Fatalf("sync of a later write: %v", err)
		}
	}
	release()
	if err := <-held; err != nil {
		t.Errorf("the truncate whose group commit was held: %v, want it committed", err)
	}
	if err := <-truncated; err != nil {
		t.Errorf("the truncate whose mark the stream passed: %v after %d more syncs, want it committed", err, len(f.Syncs())-before)
	}
}
