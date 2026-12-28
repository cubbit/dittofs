package node

import (
	"bytes"
	"errors"
	"log/slog"
	"net/netip"
	"slices"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/pkg/bootstrap"
	"github.com/cubbit/dittofs/pkg/resources"
)

// journalPaths hands the engine every journal directory, in order.
func TestJournalPathsKeepsEveryJournalInOrder(t *testing.T) {
	t.Parallel()
	journals := []bootstrap.Journal{{Path: "/data/j1"}, {Path: "/data/j2"}}

	got := journalPaths(journals)

	want := []string{"/data/j1", "/data/j2"}
	if !slices.Equal(got, want) {
		t.Errorf("journalPaths of two journals: got %q, want %q", got, want)
	}
}

// The connection-state and hold pools name an address they refuse in the log
// they are built with. Catches one left on the process's own logger, whose lines
// lack the node's attributes.
func TestTheRefusingBudgetsLogToTheLogGiven(t *testing.T) {
	var log bytes.Buffer
	b, _ := newBudgets(slog.New(slog.NewTextHandler(&log, nil)))
	addr := netip.MustParseAddr("192.0.2.1")
	for name, p := range map[string]*resources.Budget{"connection": b.Connection, "hold": b.Hold} {
		if _, err := p.ReserveFor(addr, poolCeiling/2); !errors.Is(err, resources.ErrAddrQuarter) {
			t.Fatalf("half the %s pool for one address = %v, want ErrAddrQuarter", name, err)
		}
		if !strings.Contains(log.String(), "pool="+name+" client="+addr.String()) {
			t.Errorf("the %s pool's refusal is not in the log given, which holds %q", name, log.String())
		}
	}
}
