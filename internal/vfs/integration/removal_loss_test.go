//go:build engine_conformance

package integration

import (
	"bytes"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/journal/journaltest/kit"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/sim"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// loseNextSegmentWrite is a journal fault that, while armed, loses the first
// segment write it meets: the write is reported done and no later sync makes
// it durable, the device that loses an acknowledged sync.
type loseNextSegmentWrite struct {
	mu    sync.Mutex
	armed bool
	lost  bool
}

func (l *loseNextSegmentWrite) At(op string, key []byte) (time.Duration, int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.armed || l.lost || op != kit.OpWrite || !strings.HasSuffix(string(key), ".seg") {
		return 0, 0, nil
	}
	l.lost = true
	return 0, sim.Lose, nil
}

func (l *loseNextSegmentWrite) arm(on bool) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.armed = on
	return l.lost
}

// A truncate or deallocate whose record the device loses after its sync
// reported success, at the tail of its segment, with a crash before anything
// else lands, never serves the bytes it dropped as current: the composition
// built after the crash either refuses the share, the journal owing the
// metadata reconcile once a recorded mark shows the tail lost, or reads the
// dropped range as zeros or Lost. Answering the removal before a recorded
// mark covers its record leaves the open nothing to find, and the old bytes
// read back once the file grows over them.
func TestALostRemovalRecordNeverServesWhatItDropped(t *testing.T) {
	const (
		size    = 40000 // the file's size before the removal
		cut     = 25341 // the truncate's new size
		holeOff = 30000 // the deallocate's hole
		holeLen = 1000
		probe   = 30351 // an offset every removal dropped
		probeN  = 16
		old     = 0x32 // the bytes the removals dropped
	)

	for _, tc := range []struct {
		name   string
		remove func(c *composition, h entity.Handle) error
		// grow brings the dropped range back inside the file, where only
		// the truncates need it.
		grow bool
	}{
		{
			name: "truncate",
			remove: func(c *composition, h entity.Handle) error {
				_, err := c.fs.SetAttr(t.Context(), c.admin, vfs.Target{H: h}, vfs.AttrChange{Attrs: entity.Attrs{}.WithSize(cut)})
				return err
			},
			grow: true,
		},
		{
			// Leaves no held or retained piece for the index's fallback to
			// mark: the mark can name only the removal's own header-only
			// record, through the liveness tracker.
			name: "truncate to zero",
			remove: func(c *composition, h entity.Handle) error {
				_, err := c.fs.SetAttr(t.Context(), c.admin, vfs.Target{H: h}, vfs.AttrChange{Attrs: entity.Attrs{}.WithSize(0)})
				return err
			},
			grow: true,
		},
		{
			name: "deallocate",
			remove: func(c *composition, h entity.Handle) error {
				_, err := c.fs.Deallocate(t.Context(), c.admin, vfs.Anonymous(h), holeOff, holeLen)
				return err
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := compose(t)
			ctx := t.Context()
			h, _ := c.File("f")
			fault := &loseNextSegmentWrite{}
			c.Seam.SetFault(fault)
			t.Cleanup(func() { c.Seam.SetFault(nil) })

			if _, err := c.fs.Write(ctx, c.admin, vfs.Anonymous(h), 0, bytes.Repeat([]byte{old}, size), vfs.FileSync); err != nil {
				t.Fatalf("the stable write of [0, %d): %v", size, err)
			}

			fault.arm(true)
			err := tc.remove(c, h)
			if lost := fault.arm(false); !lost {
				t.Fatalf("the %s wrote no segment record for the fault to lose", tc.name)
			}
			if err != nil {
				t.Fatalf("the %s whose record was lost: %v, want success", tc.name, err)
			}

			c.Crash()

			// frozen reports the interim refusal the open answers. Any
			// DelayFrozen is the wanted outcome, whatever record the open
			// counted: a share owing the metadata reconcile serves nothing
			// until it runs.
			frozen := func(op string, err error) bool {
				if errors.Is(err, &vfs.Delay{Cause: vfs.DelayFrozen}) {
					t.Logf("after the crash, %s: %v: the journal owes the reconcile", op, err)
					return true
				}
				if err != nil {
					t.Fatalf("after the crash, %s: %v, want success or ErrDelay (DelayFrozen)", op, err)
				}
				return false
			}

			if tc.grow {
				_, err := c.fs.SetAttr(ctx, c.admin, vfs.Target{H: h}, vfs.AttrChange{Attrs: entity.Attrs{}.WithSize(size)})
				if frozen("the grow back to its old size", err) {
					return
				}
			}

			buf := make([]byte, probeN)
			rd, err := c.fs.Read(ctx, c.admin, vfs.Anonymous(h), probe, buf)
			if errors.Is(err, vfs.ErrLost) || frozen("the read of the dropped range", err) {
				return
			}
			if rd.N != probeN {
				t.Fatalf("after the crash, the read of [%d, %d) answered %d bytes, want %d inside the file's size %d",
					probe, probe+probeN, rd.N, probeN, size)
			}
			if !bytes.Equal(buf, make([]byte, probeN)) {
				t.Errorf("after the crash, the %s's dropped range [%d, %d) read %x, want zeros, Lost or the share refused: "+
					"the bytes the %s dropped were served as current", tc.name, probe, probe+probeN, buf, tc.name)
			}
		})
	}
}
