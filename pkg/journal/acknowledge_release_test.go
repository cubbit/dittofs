package journal

import (
	"bytes"
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/internal/segment"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/raw"
)

// The planted versions of file 1's [0,16), by name.
const (
	relOldCounter = 3    // V1, in segment 1, the version the release must keep away
	relNewCounter = 5    // V2, in the acknowledged segment 2, offloaded then released
	relOldPattern = 0x11 // V1's bytes
	relLen        = 16
)

// An acknowledgement retires its segment only once every record pending when
// it looks is durable: a release of the segment's offloaded bytes that has not
// synced yet is what keeps the older version beneath them away after a crash.
// It holds whether the acknowledgement retires the segment itself, or is woken
// by the retirement worker giving its claim back because that same record is
// still pending.
func TestAcknowledgeRetiresOnlyOncePendingRecordsAreDurable(t *testing.T) {
	for _, tc := range []struct {
		name    string
		collide bool // the worker holds segment 2's claim when the acknowledgement retires
	}{
		{"the acknowledgement retires the segment itself", false},
		{"woken by the worker's refusal over the pending release", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v1 := rawRecordWrite(200, relOldCounter, relLen, relOldPattern)
			keep := rawRecordWriteOf(201, 4, 8, 0x44, fileOf(2))
			v2 := rawRecordWrite(300, relNewCounter, relLen, 0x22)
			stamp := raw.Record{Kind: uint8(format.KindStamp), FileID: fileOf(4).Bytes(), Seq: 301, Version: raw.Version{Counter: relNewCounter}, Tag: 1, Cut: &raw.CutBody{Cut: 1}}
			p := plantAck(t, []raw.Record{v1, keep}, []raw.Record{v2, stamp}, 1, []raw.Record{rawRecordWriteOf(400, 7, 8, 0x77, fileOf(3))})
			j, h := p.open(t)
			if err := j.core.WaitSpares(t.Context()); err != nil {
				t.Fatalf("WaitSpares: %v", err)
			}
			ext := []Extent{{Off: 0, Len: relLen}}
			ver := Version{Counter: relNewCounter}
			if err := h.MarkOffloaded(t.Context(), fileOf(1), ext, ver, ver); err != nil {
				t.Fatalf("MarkOffloaded V2's [0,16): %v", err)
			}
			if _, err := h.Sync(t.Context(), fileOf(1)); err != nil {
				t.Fatalf("Sync file 1: %v", err)
			}
			if tc.collide {
				// The acknowledgement's own retirement prompts the worker and
				// lets it take segment 2's claim first; the worker's pass then
				// holds that claim until the acknowledgement has parked on it,
				// and refuses over the release record still pending.
				parked := make(chan struct{})
				claimed := make(chan struct{})
				var parkOnce, hookOnce, claimOnce sync.Once
				var armed atomic.Bool
				j.core.SetAckParked(func(core.SegmentID) { parkOnce.Do(func() { close(parked) }) })
				j.core.SetRetirementAfterClaim(func(id core.SegmentID) {
					if id == 2 && armed.Load() {
						claimOnce.Do(func() { close(claimed); <-parked })
					}
				})
				j.core.Retirer().SetRetireHook(func(id core.SegmentID, _ segment.Reason) {
					if id == 2 {
						hookOnce.Do(func() { armed.Store(true); j.core.PromptRetirement(2); <-claimed })
					}
				})
			}
			if err := h.Release(t.Context(), fileOf(1), ext); err != nil {
				t.Fatalf("Release V2's [0,16): %v", err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute) // a backstop bound, no time the code waits on
			defer cancel()
			if _, err := j.Acknowledge(ctx, segmentTwo); err != nil {
				t.Fatalf("Acknowledge segment 2: %v", err)
			}
			p.segmentTwoGone(t)

			if err := p.fixture.seam.Crash(); err != nil {
				t.Fatalf("crash: %v", err)
			}
			_ = j.Close()
			p.fault.Store(false)
			p.fs.FS = p.fixture.seam.FS()
			_, h = p.open(t)
			if got, missing := readBytes(t, h, fileOf(1), 0, relLen); bytes.Contains(got, []byte{relOldPattern}) {
				t.Fatalf("file 1's [0,16) after the crash read %x missing %v, want no byte of V1: the release of V2 must be durable before segment 2 is unlinked", got, missing)
			}
		})
	}
}
