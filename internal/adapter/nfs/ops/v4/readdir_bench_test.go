package v4

import (
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest/memory"
)

// BenchmarkReadDir lists a directory of 10^4 entries on memory.New in pages
// of the maxcount the client sent in knfsd's capture, asking owner,
// owner_group and mounted_on_fileid: the measure the markers on one Spell per
// owner, on a page's ask, on the verifier's GetAttr and on one StatFS per
// share name as their trigger. It reports the time per entry, the
// allocations per listing, and from one listing outside the timer the pages
// a listing takes and the service calls each page makes. Run by hand:
//
//	go test ./internal/adapter/nfs/ops/v4 -run '^$' -bench BenchmarkReadDir -benchtime 5x
func BenchmarkReadDir(b *testing.B) {
	const entries, maxcount = 10_000, 65448
	mem := memory.WithKeytab(b, nil)
	faults := vfstest.Faults(mem)
	rn := &adaptertest.Runner{Mem: mem, Faults: faults, Rec: vfstest.RecordMutations(faults)}
	admin := mem.Admin()
	d, err := mem.Create(b.Context(), admin, mem.Store.Root, []byte("d"), vfs.CreateArgs{Kind: vfs.CreateDir})
	if err != nil {
		b.Fatal(err)
	}
	numbered(b, rn, d.Handle, entries)
	// owner, owner_group, mounted_on_fileid.
	asked := []int{36, 37, 55}
	members := Table(&Handlers{VFS: rn.Rec}).Ops[wire.ProcCompound].Members
	page := func(cookie uint64) *compound {
		c := &compound{t: b, rn: rn, members: members, r: &core.Request{Call: admin, Version: 1, State: &protocol.State{}}}
		c.state().Cur.FH = d.Handle
		return c
	}
	// One listing outside the timer, its calls counted, gives each page's
	// cookie, which the timed listings send again.
	calls := map[vfs.Op]int{}
	var cookies []uint64
	for cookie, listed := uint64(0), 0; ; {
		got, made := page(cookie).counted(codeReadDir, readdirCall(cookie, 0, maxcount, asked...), vfs.OpGetAttr, vfs.OpReadDir, vfs.OpStatFS, vfs.OpSpell)
		for op, n := range made {
			calls[op] += n
		}
		r := readDir(b, got, 1)
		if r.status != statusOK {
			b.Fatalf("page %d answered %d", len(cookies)+1, r.status)
		}
		cookies, listed = append(cookies, cookie), listed+len(r.entries)
		if r.eof {
			if listed != entries {
				b.Fatalf("%d pages listed %d entries, want %d", len(cookies), listed, entries)
			}
			break
		}
		cookie = r.entries[len(r.entries)-1].cookie
	}
	b.ReportAllocs()
	start := time.Now()
	for b.Loop() {
		for _, cookie := range cookies {
			if got := page(cookie).do(codeReadDir, readdirCall(cookie, 0, maxcount, asked...)); status(got) != statusOK {
				b.Fatalf("the page from %#x answered %d", cookie, status(got))
			}
		}
	}
	b.ReportMetric(float64(time.Since(start).Nanoseconds())/float64(b.N*entries), "ns/entry")
	b.ReportMetric(float64(len(cookies)), "pages/listing")
	for op, name := range map[vfs.Op]string{vfs.OpGetAttr: "getattr", vfs.OpReadDir: "readdir", vfs.OpStatFS: "statfs", vfs.OpSpell: "spell"} {
		b.ReportMetric(float64(calls[op])/float64(len(cookies)), name+"/page")
	}
}
