package nfs

import (
	"context"
	"encoding/binary"
	"sync/atomic"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// Every error of vfs.Errors() that an NLM procedure meets is answered by a
// row of NLM's table, a status of NLM's own or the accept state a row names,
// and none falls to the fault as unmapped: a probe row in place of a
// procedure the table does not serve yet answers each in turn over loopback,
// and adapter_unmapped_errors_total stays at 0 under nfs3 (RFC 21 section
// 11.6, RFC 20 section 4.5).
func TestNLMsTableMapsEveryServiceError(t *testing.T) {
	const (
		progNLM = 100021
		lock    = 22 // NLMPROC4_NM_LOCK, which no row serves
	)
	d := leakChecked(t)
	h := handlers(d)
	ts := tables(d, h)
	if _, taken := ts.NLM.Ops[lock]; taken {
		t.Fatalf("NLM's table holds a row at %d: pick a code no row holds", lock)
	}
	errs := vfs.Errors()
	var next atomic.Int64
	row := core.Row[void, void](lock, "NLM_PROBE", core.NeedsNothing,
		func(context.Context, *core.Request, void) (void, error) {
			return void{}, errs[next.Add(1)-1]
		})
	row.Versions = core.Range{First: 4, Last: 4}
	ts.NLM.Ops[lock] = row

	srv, err := core.NewServer(d, nfsSettings(allVersions), core.Listener{
		Services: []string{"nfs", "mount", "nlm", "nsm"},
		Network:  "tcp",
		Protocol: protocol.New(ts, d.Budgets, h.Sessions, hostClock{}),
	})
	if err != nil {
		t.Fatal(err)
	}
	start(t, srv)
	c := dial(t, srv)

	for i, e := range errs {
		got := ask(t, c, call(uint32(100+i), progNLM, 4, lock, none))
		if len(got) < 8 || binary.BigEndian.Uint32(got) != uint32(100+i) {
			t.Fatalf("%v: answered %x, want a reply to xid %d", e, got, 100+i)
		}
	}
	if n := next.Load(); n != int64(len(errs)) {
		t.Errorf("the probe row ran %d times, want %d: the calls stopped before it", n, len(errs))
	}
	if got := recorded(t, d.Metrics, "adapter_unmapped_errors_total", "nfs3"); got != 0 {
		t.Errorf("%v unmapped errors under nfs3, want none", got)
	}
}
