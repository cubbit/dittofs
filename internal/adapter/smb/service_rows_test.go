package smb_test

import (
	"encoding/binary"
	"fmt"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// RFC 22 section 18's "§6.3 fence and budget", its budget: a client that holds a lease on
// each of 4,096 files is granted none on another, is sent no break, and is still granted
// what it holds on the first; once it has closed that one, it is granted a lease on the
// other. Catches a budget not kept, one that takes back a lease in use, and one that a
// closed file still counts in.
func TestAClientAtItsGrantBudgetKeepsEachLease(t *testing.T) {
	const (
		budget = 4096 // the grants of one client (RFC 14 §5.5)
		each   = 64   // files of a directory: a create reads every earlier one's change to it
		rh     = leaseRead | leaseHandle
	)
	l := lend(t)
	h := l.holds(t, adminOn(t, l.at))
	files := make([]vfs.Handle, budget+1)
	name := func(k int) string { return fmt.Sprintf(`d%d\f%d`, k/each, k%each) }
	makes := func(dir vfs.Handle, kind vfs.CreateKind, name string, k int) vfs.Handle {
		t.Helper()
		f, err := l.svc.Create(t.Context(), l.svc.Admin(), dir, fmt.Append(nil, name, k), vfs.CreateArgs{Kind: kind, Attrs: vfs.Attrs{}.WithMode(0o755)})
		if err != nil {
			t.Fatal(err)
		}
		return f.Handle
	}
	var dir vfs.Handle
	for k := range files {
		if k%each == 0 {
			dir = makes(l.svc.Store.Root, vfs.CreateDir, "d", k/each)
		}
		files[k] = makes(dir, vfs.CreateRegular, "f", k%each)
	}
	lease := func(k int) (key vfs.LeaseKey) {
		binary.BigEndian.PutUint64(key[:], uint64(k)+1)
		return key
	}
	// grants has the client open the k-th file, asking its lease, which is to be granted.
	grants := func(k int, granted byte, when string) wire.FileID {
		t.Helper()
		key := lease(k)
		asked := append(append(key[:], rh), make([]byte, 15)...)
		r := h.asks(t, cmdCreate, h.tree, creates(name(k), readData, asked))
		if got := grantedLease(t, r, key); got != granted {
			t.Fatalf("%s, a CREATE is granted the lease state %#x, want %#x", when, got, granted)
		}
		return idOf(r)
	}

	const other = budget
	first := []wire.FileID{grants(0, rh, "at first")}
	for k := 1; k < budget-1; k++ { // as the session's own CREATEs do, without a reply for each
		opens(t, l.svc, h.call, files[k], lease(k), nil, vfs.GrantRead|vfs.GrantHandle)
	}
	grants(budget-1, rh, "one short of the budget")
	grants(other, 0, "at the budget")
	first = append(first, grants(0, rh, "at the budget, under a lease it holds"))
	for _, id := range first {
		if r := h.asks(t, cmdClose, h.tree, closes(id)); r.Status != 0 {
			t.Fatalf("a CLOSE was answered %+v, want a success", r)
		}
	}
	grants(other, rh, "one short of the budget again")
}
