package v3

import (
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfsharness"
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
)

// NULL calls nothing and answers nothing: the table is labelled nfs3, its row
// at 0 needs nothing, the runner's record stays empty and the reply body
// carries no bytes (RFC 5531 section 9).
func TestNullMakesNoCall(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	tab := Table(&Handlers{})

	if tab.Protocol != "nfs3" {
		t.Errorf("the table is labelled %q, want nfs3", tab.Protocol)
	}

	row, ok := tab.Ops[0]
	if !ok || row.Name != "NULL" || row.Needs != core.NeedsNothing {
		t.Errorf("the table holds %v at 0, want its NULL row needing nothing", row)
	}

	got := nfsharness.Row(t, rn, tab, wire.ProgNFS, 0,
		&core.Request{Version: wire.VersNFS3}, nil, adaptertest.Expect{})

	if len(got) != 0 {
		t.Errorf("NULL answered %x, want no bytes", got)
	}

	if ops := rn.Mem.Ops(); len(ops) != 0 {
		t.Errorf("NULL recorded %d operations, want none", len(ops))
	}
}
