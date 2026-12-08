//go:build !windows

package node_test

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"github.com/cubbit/dittofs/internal/node"
	"github.com/cubbit/dittofs/internal/node/nodetest"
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
	t.Cleanup(func() {
		if err := h.Node().Stop(context.Background()); err != nil {
			t.Errorf("Stop: %v", err)
		}
	})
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

// A start over a metadata store on the filesystem of a journal with no
// maximum starts, and warns naming both paths and the way out.
func TestStartWarnsOfAStoreBesideAnUnboundedJournal(t *testing.T) {
	h, store, journal, logs := besideJournal(t)
	startWarns(t, h, logs, "journal that has no maximum", "store="+store, "journal="+journal,
		"set a maximum on the journal", "move the store or the journal")
}

// A start over a metadata store on the filesystem of a journal with a
// maximum starts, and warns naming both paths.
func TestStartWarnsOfAStoreBesideABoundedJournal(t *testing.T) {
	const journalMax = 1 << 40 // far above what the harness's journal ever reserves
	h, store, journal, logs := besideJournal(t, nodetest.JournalMax(journalMax))
	startWarns(t, h, logs, "the journal's maximum must leave the store room", "store="+store, "journal="+journal,
		fmt.Sprintf("journal_max_bytes=%d", journalMax))
}
