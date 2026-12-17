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

// startWarns starts h's node, stops it at cleanup, and fails the test unless
// one WARN line of its log holds every one of want.
func startWarns(t *testing.T, h *nodetest.Harness, logs *lockedBuffer, want ...string) {
	t.Helper()
	if err := h.Node().Start(t.Context()); err != nil {
		t.Fatalf("Start over a store beside a journal: got %v, want a start", err)
	}
	t.Cleanup(func() { h.Stop(t) })
	for line := range strings.Lines(logs.String()) {
		if !strings.Contains(line, "level=WARN") {
			continue
		}
		missing := false
		for _, w := range want {
			missing = missing || !strings.Contains(line, w)
		}
		if !missing {
			return
		}
	}
	t.Fatalf("the node's log holds no WARN naming all of %q; log:\n%s", want, logs)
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

// zeroDeviceFS is a platform storage that reports a zero-sized device, so a
// journal opened over it resolves no maximum.
type zeroDeviceFS struct{ *kit.HoldFS }

func (zeroDeviceFS) DeviceSize() (int64, error) { return 0, nil }

// A start over a metadata store on the filesystem of a journal whose
// resolved maximum is zero is refused naming both paths and the way out.
func TestStartRefusesAStoreBesideAJournalWithNoMaximum(t *testing.T) {
	store := t.TempDir()
	var journalDir string
	h := nodetest.New(t, nodetest.WithNew(func(cfg node.Config) (*node.Node, error) {
		cfg.Bootstrap.Metadata.Badger.Path = store
		journalDir = cfg.Bootstrap.Journals[0].Path
		cfg.Journal = append(cfg.Journal, journal.WithStorage(zeroDeviceFS{kit.NewHoldFS(journalDir)}))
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
