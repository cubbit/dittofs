//go:build vfs_load

package integration

import (
	"context"
	"flag"
	"fmt"
	"testing"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/journal/journaltest"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/test/stress"
)

var stressSeed = flag.Uint64("stress.seed", 0, "run only this seed of each scenario instead of the fixed list")

// stressSeeds are the seeds every run of the scenarios replays.
var stressSeeds = []uint64{1, 2, 3}

// smallSegmentCap is the small scale's segment size, the node harness's.
const smallSegmentCap = 1 << 20

// smallIdleSealShare is the share of a segment the idle sealer's threshold
// is, a sixteenth, as the node harness and the journal's fixtures scale it.
const smallIdleSealShare = 16

// smallStreams is the small scale's append streams, and so its spares.
const smallStreams = 2

// smallNode is the scale a hosted runner affords, as the node harness opens
// its journals: two append streams of 1 MiB segments, the idle sealer's
// threshold a sixteenth of the segment, on any mount. Sixteen streams of the
// format's 256 MiB would hold 8.25 GiB of spares, more than a runner's disk.
func smallNode(clients int) nodeParams {
	s := journal.Settings{Streams: smallStreams, SpareTarget: smallStreams, IdleSealBytes: smallSegmentCap / smallIdleSealShare}
	journaltest.SetSegmentCap(&s, smallSegmentCap)
	return nodeParams{journal: s, suitable: true, clients: clients}
}

// Every scenario, at the small scale, over a fresh node composition under a
// temporary directory, through the VFS driver, one per client, leaves the tree its model
// expects; and the composition's stop leaves no goroutine, descriptor or
// heap behind, nor, in the restart scenario, the first composition's stop
// before the restart. Each run's figures are logged, never asserted.
func TestStress(t *testing.T) {
	seeds := stressSeeds
	if *stressSeed != 0 {
		seeds = []uint64{*stressSeed}
	}
	for _, s := range stress.Scenarios() {
		for _, seed := range seeds {
			t.Run(fmt.Sprintf("%s/seed=%d", s.Name, seed), func(t *testing.T) {
				// Registered first, so its checks run after the composition's stop.
				prof.Watch(t, prof.Options{})
				nc := composeNode(t, t.TempDir(), smallNode(stress.Small().Clients))
				var ds []stress.Driver
				for i, call := range nc.clients {
					d, err := newVFSDriver(t.Context(), nc.fs, call, vfs.ShareRef{Path: nc.store.Share.Path})
					if err != nil {
						t.Fatalf("seed %d: client %d's driver: %v", seed, i, err)
					}
					ds = append(ds, d)
				}
				ds[0] = &restartingDriver{vfsDriver: ds[0].(*vfsDriver), tb: t, nc: nc}
				fig, err := stress.Run(t.Context(), s, ds, stress.NewModel(), seed, stress.Small(), stress.NewRecorder())
				if err != nil {
					t.Fatalf("%v; rerun it with -stress.seed=%d", err, seed)
				}
				t.Logf("seed %d: %v", seed, fig)
			})
		}
	}
}

// restartingDriver is the first client's VFS driver over a node
// composition, whose Restart restarts the composition and replaces the
// driver with a new one over the new service, rooted at the share's root
// again: no handle resolved before the restart is kept, so every path is
// looked up again over what the restarted service kept. The other clients'
// drivers still name the stopped service, which no scenario reaches after a
// restart.
type restartingDriver struct {
	*vfsDriver
	tb testing.TB
	nc *nodeComposition
}

// Restart fails the test, rather than answering an error, when a step of
// the composition's restart fails.
func (r *restartingDriver) Restart(ctx context.Context) error {
	r.nc.restart(r.tb)
	d, err := newVFSDriver(ctx, r.nc.fs, r.call, vfs.ShareRef{Path: r.nc.store.Share.Path})
	if err != nil {
		return err
	}
	r.vfsDriver = d
	return nil
}
