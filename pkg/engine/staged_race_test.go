package engine_test

import (
	"bytes"
	"sync"
	"testing"

	"github.com/cubbit/dittofs/pkg/engine"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
)

// RFC 8 §6.3 O6, the staged count's lock: writes add to one file's staged
// count while passes' Done zero it and offloadDue's read takes it, all at
// once; once the writes and the Dones are joined, one more write leaves the
// count at its bytes alone. A count reached outside the file state's lock
// fails only under the race detector, which unit runs. It drives the
// engine's test exports for the Done and the read: point it at the offload
// source's own calls once they land.
func TestStagedBytesUnderConcurrentWritesAndDones(t *testing.T) {
	const (
		writes = 200
		dones  = 200
		page   = 4096
	)
	u := newUnit(t)
	f := entity.NewFileID()
	p := bytes.Repeat([]byte{2}, page)
	var wg sync.WaitGroup
	wg.Go(func() {
		for i := range writes {
			if _, err := u.e.Write(t.Context(), u.share.ID, f, int64(i*page), p, engine.WriteOpts{Done: func() {}}); err != nil {
				t.Errorf("write %d: %v", i, err)
				return
			}
		}
	})
	wg.Go(func() {
		for range dones {
			u.e.PassDone(f)
		}
	})
	wg.Go(func() {
		for range dones {
			if n := u.e.StagedBytes(f); n < 0 || n > writes*page {
				t.Errorf("StagedBytes %d, want between 0 and %d", n, writes*page)
				return
			}
		}
	})
	wg.Wait()
	u.e.PassDone(f)
	if _, err := u.e.Write(t.Context(), u.share.ID, f, 0, p, engine.WriteOpts{Done: func() {}}); err != nil {
		t.Fatalf("the last write: %v", err)
	}
	if got := u.e.StagedBytes(f); got != page {
		t.Errorf("StagedBytes after a Done and one write = %d, want %d", got, page)
	}
}
