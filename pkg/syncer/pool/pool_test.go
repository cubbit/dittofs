package pool_test

import (
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/carver"
	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/sim"
	"github.com/cubbit/dittofs/pkg/syncer"
	"github.com/cubbit/dittofs/pkg/syncer/pool"
)

// The syncer reads the node's clock through pool.Clock, so the simulator's
// clock must satisfy it.
var _ pool.Clock = (*sim.TestClock)(nil)

func validConfig() pool.Config {
	return pool.Config{
		UploadWorkers: 1,
		FetchWorkers:  64,
		Max:           1 << 20,
		MaxDecodeLen:  1<<20 + 4096,
		HeaderCap:     1 << 20,
		BlockTarget:   4 << 20,
		MaxChunks:     1024,
		Clock:         sim.NewTestClock(time.Unix(0, 0)),
		Logger:        slog.New(slog.DiscardHandler),
	}
}

func newSyncer(t *testing.T) syncer.Syncer {
	t.Helper()
	s, err := pool.New(validConfig())
	if err != nil {
		t.Fatalf("New(valid config) = %v, want nil", err)
	}
	closeAtCleanup(t, s)
	return s
}

// closeAtCleanup closes s when t ends, which stops its probe loops; a row
// that closed s itself is refused there as closed.
func closeAtCleanup(t testing.TB, s syncer.Syncer) {
	t.Cleanup(func() {
		if err := s.Close(); err != nil && !errors.Is(err, remote.ErrInvalid) {
			t.Errorf("Close = %v, want nil or remote.ErrInvalid", err)
		}
	})
}

func TestNewAcceptsAConfigAtEachBound(t *testing.T) {
	prof.Watch(t, prof.Options{})
	cfg := validConfig()
	cfg.FetchWorkers, cfg.Max, cfg.MaxDecodeLen, cfg.HeaderCap, cfg.BlockTarget = 1, 1<<20, 1<<20, 1, carver.MinBlockTarget
	if s, err := pool.New(cfg); err != nil || s == nil {
		t.Fatalf("New(%+v) = %v, %v; want a syncer and nil", cfg, s, err)
	}

	cfg.BlockTarget = carver.MaxBlockTarget
	if s, err := pool.New(cfg); err != nil || s == nil {
		t.Fatalf("New with the largest BlockTarget, %d = %v, %v; want a syncer and nil", cfg.BlockTarget, s, err)
	}
}

func TestNewRefusesAnInvalidConfigNamingTheField(t *testing.T) {
	prof.Watch(t, prof.Options{})
	cases := []struct {
		name, field string
		bad         func(*pool.Config)
	}{
		{"no upload workers", "UploadWorkers", func(c *pool.Config) { c.UploadWorkers = 0 }},
		{"negative upload workers", "UploadWorkers", func(c *pool.Config) { c.UploadWorkers = -1 }},
		{"no fetch workers", "FetchWorkers", func(c *pool.Config) { c.FetchWorkers = 0 }},
		{"upload workers past the bound", "UploadWorkers", func(c *pool.Config) { c.UploadWorkers = 4097 }},
		{"fetch workers past the bound", "FetchWorkers", func(c *pool.Config) { c.FetchWorkers = 4097 }},
		{"Max below 1 MiB", "Max", func(c *pool.Config) { c.Max = 1<<20 - 1 }},
		{"zero MaxDecodeLen", "MaxDecodeLen", func(c *pool.Config) { c.MaxDecodeLen = 0 }},
		{"MaxDecodeLen below Max", "MaxDecodeLen", func(c *pool.Config) { c.MaxDecodeLen = c.Max - 1 }},
		{"zero HeaderCap", "HeaderCap", func(c *pool.Config) { c.HeaderCap = 0 }},
		{"zero BlockTarget", "BlockTarget", func(c *pool.Config) { c.BlockTarget = 0 }},
		{"negative BlockTarget", "BlockTarget", func(c *pool.Config) { c.BlockTarget = -1 }},
		{"BlockTarget below 1 MiB", "BlockTarget", func(c *pool.Config) { c.BlockTarget = carver.MinBlockTarget - 1 }},
		{"BlockTarget above 64 MiB", "BlockTarget", func(c *pool.Config) { c.BlockTarget = carver.MaxBlockTarget + 1 }},
		{"zero MaxChunks", "MaxChunks", func(c *pool.Config) { c.MaxChunks = 0 }},
		{"nil Clock", "Clock", func(c *pool.Config) { c.Clock = nil }},
		{"nil Logger", "Logger", func(c *pool.Config) { c.Logger = nil }},
		// Two fields wrong: the first in New's order is named.
		{"no upload workers and Max below 1 MiB", "UploadWorkers", func(c *pool.Config) { c.UploadWorkers, c.Max = 0, 1<<20-1 }},
		{"zero MaxChunks and nil Clock", "MaxChunks", func(c *pool.Config) { c.MaxChunks, c.Clock = 0, nil }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := validConfig()
			tc.bad(&cfg)
			s, err := pool.New(cfg)
			if err == nil {
				t.Fatalf("New with %s = %v, nil error; want it refused", tc.name, s)
			}
			if !errors.Is(err, remote.ErrInvalid) {
				t.Errorf("New with %s: error %q does not wrap remote.ErrInvalid", tc.name, err)
			}
			if !strings.Contains(err.Error(), "Config."+tc.field+" ") {
				t.Errorf("New with %s: error %q does not name Config.%s", tc.name, err, tc.field)
			}
		})
	}
}

func TestStatsReportsEachHalfsWorkersApart(t *testing.T) {
	prof.Watch(t, prof.Options{})
	st := newSyncer(t).Stats()
	if st.Upload.Workers != 1 {
		t.Errorf("Stats().Upload.Workers = %d, want 1", st.Upload.Workers)
	}
	if st.Fetch.Workers != 64 {
		t.Errorf("Stats().Fetch.Workers = %d, want 64", st.Fetch.Workers)
	}
}

func TestRegisterRefusesAProbeLeftOff(t *testing.T) {
	prof.Watch(t, prof.Options{})
	s := newSyncer(t)

	// Both probes on is not refused as a probe off, so a refusal of every
	// registration cannot pass as the probe refusal.
	if _, err := s.Register("on", nil, syncer.ProbeKey{}, syncer.Probes{PutProbe: true, GetProbe: true}); strings.Contains(fmt.Sprint(err), "probe off") {
		t.Fatalf("Register with both probes on = %v, want no probe-off refusal", err)
	}

	for _, probes := range []syncer.Probes{{PutProbe: false, GetProbe: true}, {PutProbe: true, GetProbe: false}, {}} {
		id, err := s.Register("off", nil, syncer.ProbeKey{}, probes)
		if !errors.Is(err, remote.ErrInvalid) {
			t.Errorf("Register(%+v) = %v, want an error wrapping remote.ErrInvalid", probes, err)
		}
		// The probe check runs before the nil Store's, so its refusal names it.
		if !strings.Contains(fmt.Sprint(err), "probe off") {
			t.Errorf("Register(%+v) = %v, want the probe-off refusal", probes, err)
		}
		if id != 0 {
			t.Errorf("Register(%+v) minted StoreID %d, want 0", probes, id)
		}
	}
}

// CheckWorkers accepts 1 to 4096 workers and refuses the rest naming the
// range; New's rows refuse the same counts by calling it.
func TestCheckWorkers(t *testing.T) {
	for _, n := range []int{-1, 0, 1, 128, 4096, 4097} {
		err := pool.CheckWorkers(n)
		if ok := n >= 1 && n <= 4096; ok != (err == nil) {
			t.Errorf("CheckWorkers(%d) = %v, want accepted %v", n, err, ok)
		}
		if err != nil && !strings.Contains(err.Error(), "want 1 to 4096") {
			t.Errorf("CheckWorkers(%d) = %q, want it to name 1 to 4096", n, err)
		}
	}
}
