//go:build e2e && stress

package e2e

import (
	"context"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/test/e2e/framework"
	"github.com/cubbit/dittofs/test/e2e/helpers"
	"github.com/cubbit/dittofs/test/stress"
)

var stressSeed = flag.Uint64("stress.seed", 0, "run only this seed of each scenario instead of the fixed list")

// stressSeeds are the seeds every run of the scenarios replays.
var stressSeeds = []uint64{1, 2, 3}

// scenarioDirMode is the permission of a scenario's directory below the
// share's root: the owner, root, lists, enters and changes it.
const scenarioDirMode = 0o700

// stressVersions are the NFS versions the scenarios run over, each through
// mounts of its own.
var stressVersions = []string{"4.1", "3"}

// Every scenario, at the small scale, through the kernel's NFS client: each
// client a mount of its own of one share, the scenario's directory below its
// root, every call through the path driver, leaves the tree its model
// expects, read back through the first client's mount. The restart scenario
// restarts the server, cleanly, and checks through a mount made after it, so
// no page the client cached before the restart answers for the server after
// it. Each run's figures are logged, never asserted.
//
// decision: the mounts run as root, admitted by a grant to everyone, as
// fixture shares that squash nobody are: the grants name no record holding
// root's uid. The share's own admission rows are TestAdmissionNFSv3's.
func TestStressScenarios(t *testing.T) {
	seeds := stressSeeds
	if *stressSeed != 0 {
		seeds = []uint64{*stressSeed}
	}
	sc := stress.Small()
	for _, vers := range stressVersions {
		t.Run("nfs"+vers, func(t *testing.T) {
			sh := helpers.NewShare(t, "stress")
			helpers.Grant(t, sh, entity.Everyone.ID.String(), helpers.ReadWrite)
			for _, s := range stress.Scenarios() {
				for _, seed := range seeds {
					t.Run(fmt.Sprintf("%s/seed=%d", s.Name, seed), func(t *testing.T) {
						dir := fmt.Sprintf("%s-%d", s.Name, seed)
						ds := mountClients(t, sh, vers, dir, sc.Clients)
						fig, err := stress.Run(t.Context(), s, ds, stress.NewModel(), seed, sc, stress.NewRecorder())
						if err != nil {
							t.Fatalf("over NFSv%s: %v; rerun it with -stress.seed=%d", vers, err, seed)
						}
						t.Logf("NFSv%s seed %d: %v", vers, seed, fig)
					})
				}
			}
		})
	}
}

// mountClients mounts sh at version vers n times and returns a path driver
// per mount over dir below the share's root, which it makes through the
// first. The first is a stress.Restarter.
func mountClients(t *testing.T, sh helpers.Share, vers, dir string, n int) []stress.Driver {
	t.Helper()
	r := &remounting{t: t, share: sh, vers: vers, dir: dir}
	ds := make([]stress.Driver, n)
	for i := range ds {
		m, err := r.mount()
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			if err := os.Mkdir(filepath.Join(m.Path, dir), scenarioDirMode); err != nil {
				t.Fatalf("making the scenario's directory %s through an NFSv%s mount: %v", dir, vers, err)
			}
			r.Driver = stress.Dir(filepath.Join(m.Path, dir))
			ds[i] = r
			continue
		}
		ds[i] = stress.Dir(filepath.Join(m.Path, dir))
	}
	return ds
}

// remounting is the first client's path driver over its mount, whose Restart
// unmounts every client's mount, restarts the server, and replaces the
// driver with one over a new mount: nothing the kernel's client cached
// before the restart answers for the server after it. The other clients'
// drivers name mounts that are gone, which no scenario reaches after a
// restart.
type remounting struct {
	stress.Driver
	t      *testing.T
	share  helpers.Share
	vers   string
	dir    string
	mounts []*framework.Mount
}

// mount mounts the share once more.
func (r *remounting) mount() (*framework.Mount, error) {
	r.t.Helper()
	m, err := helpers.MountNFS(r.t, r.share, r.vers, "sys")
	if err != nil {
		return nil, fmt.Errorf("mounting %s over NFSv%s: %w", r.share.Name, r.vers, err)
	}
	r.mounts = append(r.mounts, m)
	return m, nil
}

// decision: the restart is clean, SIGTERM and not a kill, as the
// composition's restart is: every file was synced before it, so the check
// asks only what a synced write is promised, and a crash stays the journal
// soak's, which simulates it below the journal. The mounts are unmounted
// before it, while the server still answers, since the restarted server
// binds a new port and a hard mount of the old one would hang its unmount.
// Restart the server under a live mount once the fixture keeps its port.
func (r *remounting) Restart(ctx context.Context) error {
	for _, m := range r.mounts {
		m.Unmount()
	}
	r.mounts = nil
	if err := helpers.Restart(ctx); err != nil {
		return err
	}
	m, err := r.mount()
	if err != nil {
		return fmt.Errorf("after the restart: %w", err)
	}
	r.Driver = stress.Dir(filepath.Join(m.Path, r.dir))
	return nil
}
