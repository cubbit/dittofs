package node

import (
	"testing"

	"github.com/cubbit/dittofs/pkg/bootstrap"
	"github.com/cubbit/dittofs/pkg/journal"
)

// A bootstrap journal that sizes its stock opens with those settings, and
// one that names none leaves the node's own options alone.
func TestJournalOptionsByPath(t *testing.T) {
	t.Parallel()

	opts := journalOptionsByPath([]bootstrap.Journal{
		{Path: "/srv/journal-a", Streams: 2, SpareTarget: 3},
		{Path: "/srv/journal-b"},
		{Path: "/srv/journal-c", SpareTarget: 1},
	})

	if len(opts) != 2 {
		t.Fatalf("got %d devices with options, want 2: %+v", len(opts), opts)
	}
	if _, ok := opts["/srv/journal-b"]; ok {
		t.Errorf("a journal naming no stock gained options: %+v", opts["/srv/journal-b"])
	}
	if got := journal.SettingsOf(opts["/srv/journal-a"]...); got.Streams != 2 || got.SpareTarget != 3 {
		t.Errorf("journal-a settings: got streams %d spare target %d, want 2 and 3", got.Streams, got.SpareTarget)
	}
	// A spare target alone leaves streams to the journal's default.
	if got := journal.SettingsOf(opts["/srv/journal-c"]...); got.Streams != 0 || got.SpareTarget != 1 {
		t.Errorf("journal-c settings: got streams %d spare target %d, want 0 and 1", got.Streams, got.SpareTarget)
	}
}
