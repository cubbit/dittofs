//go:build !windows

package node_test

import (
	"bytes"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/cubbit/dittofs/internal/node"
	"github.com/cubbit/dittofs/internal/node/nodetest"
	"github.com/cubbit/dittofs/internal/statfs"
	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/kit"
)

// lockedBuffer is a buffer the node's logger writes to and the test reads,
// from different goroutines.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// besideJournal builds a harness whose bootstrap names a store directory on
// the journal device's filesystem, both under the test's temporary root, and
// whose node logs to the returned buffer.
func besideJournal(t *testing.T, opts ...nodetest.Option) (h *nodetest.Harness, store, journal string, logs *lockedBuffer) {
	t.Helper()
	store, logs = t.TempDir(), &lockedBuffer{}
	opts = append(opts, nodetest.WithNew(func(cfg node.Config) (*node.Node, error) {
		cfg.Bootstrap.Metadata.Badger.Path = store
		journal = cfg.Bootstrap.Journals[0].Path
		cfg.Logger = slog.New(slog.NewTextHandler(logs, nil))
		return node.New(cfg)
	}))
	return nodetest.New(t, opts...), store, journal, logs
}

// hasWarn reports whether one WARN line of logs holds every one of want.
func hasWarn(logs *lockedBuffer, want ...string) bool {
	for line := range strings.Lines(logs.String()) {
		if !strings.Contains(line, "level=WARN") {
			continue
		}
		missing := false
		for _, w := range want {
			missing = missing || !strings.Contains(line, w)
		}
		if !missing {
			return true
		}
	}
	return false
}

// startWarns starts h's node, stops it at cleanup, and fails the test unless
// one WARN line of its log holds every one of want.
func startWarns(t *testing.T, h *nodetest.Harness, logs *lockedBuffer, want ...string) {
	t.Helper()
	if err := h.Node().Start(t.Context()); err != nil {
		t.Fatalf("Start over a store beside a journal: got %v, want a start", err)
	}
	t.Cleanup(func() { h.Stop(t) })
	if !hasWarn(logs, want...) {
		t.Fatalf("the node's log holds no WARN naming all of %q; log:\n%s", want, logs)
	}
}

// A start over a metadata store on the filesystem of a journal that names no
// maximum starts, because the journal derives its default maximum of 80% of
// the device, and warns naming both paths and that derived maximum.
func TestStartWarnsOfAStoreBesideADefaultMaximumJournal(t *testing.T) {
	h, store, journalDir, logs := besideJournal(t)
	var st unix.Statfs_t
	if err := unix.Statfs(journalDir, &st); err != nil {
		t.Fatalf("statfs %s: %v", journalDir, err)
	}
	wantMax := statfs.Total(&st) * 80 / 100
	startWarns(t, h, logs, "the journal's maximum must leave the store room", "store="+store, "journal="+journalDir,
		fmt.Sprintf("journal_max_bytes=%d", wantMax))
}

// A start over a metadata store on the filesystem of a journal with a
// maximum starts, and warns naming both paths.
func TestStartWarnsOfAStoreBesideABoundedJournal(t *testing.T) {
	const journalMax = 1 << 40 // far above what the harness's journal ever reserves
	h, store, journal, logs := besideJournal(t, nodetest.JournalMax(journalMax))
	startWarns(t, h, logs, "the journal's maximum must leave the store room", "store="+store, "journal="+journal,
		fmt.Sprintf("journal_max_bytes=%d", journalMax))
}

// testDeviceFS is a platform storage that reports the device size the test
// chooses.
type testDeviceFS struct {
	*kit.HoldFS
	size int64
}

func (f testDeviceFS) DeviceSize() (int64, error) { return f.size, nil }

// A start warns with the maximum the journal really opens with when the
// bootstrap overrides the journal's streams and spare target: the first stock
// floor follows those overrides, not the node's base settings.
func TestStartWarnsWithTheOverriddenFirstStockMaximum(t *testing.T) {
	const (
		deviceBytes = 24 << 20
		wantMax     = int64(deviceBytes * 80 / 100)
	)
	store, logs := t.TempDir(), &lockedBuffer{}
	var journalDir string
	h := nodetest.New(t, nodetest.WithNew(func(cfg node.Config) (*node.Node, error) {
		cfg.Bootstrap.Metadata.Badger.Path = store
		journalDir = cfg.Bootstrap.Journals[0].Path
		cfg.Bootstrap.Journals[0].Streams = 1
		cfg.Bootstrap.Journals[0].SpareTarget = 1
		cfg.Logger = slog.New(slog.NewTextHandler(logs, nil))
		cfg.Journal = append(cfg.Journal, journal.WithStorage(testDeviceFS{kit.NewHoldFS(journalDir), deviceBytes}))
		return node.New(cfg)
	}))
	if err := h.Node().Start(t.Context()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { h.Stop(t) })
	if got := h.Node().Engine().Stats().Journals[journalDir].Stats.MaxBytes; got != wantMax {
		t.Errorf("the opened journal's maximum = %d, want the overridden first stock's 80%% of the device %d", got, wantMax)
	}
	if !hasWarn(logs, "the journal's maximum must leave the store room", "store="+store, "journal="+journalDir,
		fmt.Sprintf("journal_max_bytes=%d", wantMax)) {
		t.Fatalf("the node's log holds no WARN naming the journal's overridden maximum %d; log:\n%s", wantMax, logs)
	}
}

// A start over a metadata store on the filesystem of a journal whose
// resolved maximum is zero is refused naming both paths and the way out.
func TestStartRefusesAStoreBesideAJournalWithNoMaximum(t *testing.T) {
	store := t.TempDir()
	var journalDir string
	h := nodetest.New(t, nodetest.WithNew(func(cfg node.Config) (*node.Node, error) {
		cfg.Bootstrap.Metadata.Badger.Path = store
		journalDir = cfg.Bootstrap.Journals[0].Path
		cfg.Journal = append(cfg.Journal, journal.WithStorage(testDeviceFS{kit.NewHoldFS(journalDir), 0}))
		return node.New(cfg)
	}))
	err := h.Node().Start(t.Context())
	if err == nil {
		t.Fatal("Start beside a journal with no maximum: got nil, want a refusal")
	}
	for _, want := range []string{store, journalDir, "no maximum", "set a maximum on the journal", "move the store or the journal"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("Start refusal %q does not name %q", err, want)
		}
	}
	if err := h.Node().Stop(t.Context()); err != nil {
		t.Fatalf("Stop: %v", err)
	}
}
