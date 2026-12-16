package run

import (
	"context"
	"io"

	"github.com/cubbit/dittofs/test/harness/fixture"
	"github.com/cubbit/dittofs/test/harness/plan"
	"github.com/cubbit/dittofs/test/harness/registry"
)

// fixtureSetup limits a fixture's own steps together: building {bin},
// starting the server and setting it up, and pulling the image. A variable,
// so the tests can shorten it.
var fixtureSetup = plan.FixtureSetup

// fixtureServer is a running fixture: what it gives the commands, the reset
// of a test's share, how a command runs on its client, and its stop, which
// reports the server ending before its cell did.
type fixtureServer interface {
	Placeholders() map[string]string
	Reset(ctx context.Context, share string) error
	Command(argv []string, dir string, env []string, root bool) ([]string, error)
	Stop() error
}

// startFunc starts a cell's server: fixture f, with the variables of the
// services it needs, from the binaries in bin, its output under out and dt's
// lines on its setup to w.
type startFunc func(ctx context.Context, f registry.Fixture, services []string, bin, out string, w io.Writer) (fixtureServer, error)

// startFixture is the start a run takes when its Options name none: the
// kernel's NFS server for a knfsd fixture, DittoFS otherwise.
func startFixture(ctx context.Context, f registry.Fixture, _ []string, bin, out string, w io.Writer) (fixtureServer, error) {
	if f.Server == "knfsd" {
		k, err := fixture.StartKnfsd(ctx, f, out, w)
		if err != nil {
			return nil, err
		}
		return k, nil
	}
	s, err := fixture.Start(ctx, f, bin, out, w)
	if err != nil {
		return nil, err
	}
	return s, nil
}

// cellFixture is fixture f with a cell's matrix values filled in.
func cellFixture(f registry.Fixture, vals map[string]string) (registry.Fixture, error) {
	for _, s := range []*string{&f.Server, &f.Profile, &f.NFS.Version, &f.NFS.Options, &f.SMB.Encryption, &f.Shares, &f.Squash, &f.Lease, &f.Reset} {
		v, err := replace(*s, vals, nil, nil)
		if err != nil {
			return f, err
		}
		*s = v
	}
	return f, nil
}
