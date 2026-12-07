package nfs

import (
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
)

// errorTable is one error table New's adapter answers by, and its name in a
// failure.
type errorTable struct {
	name string
	errs *core.ErrorTable
}

// nfsErrorTables is every error table New builds: each operation table the
// protocol routes to, each compound row's members' table, and the stages'
// table.
func nfsErrorTables(t *testing.T) []errorTable {
	t.Helper()
	d := leakChecked(t)
	h := handlers(d)
	p := protocol.New(tables(d, h), d.Budgets, h.Sessions, hostClock{})

	var all []errorTable
	var add func(name string, ot *core.OpTable)
	add = func(name string, ot *core.OpTable) {
		all = append(all, errorTable{name, ot.Errors})
		for _, op := range ot.Ops {
			if op.Members != nil {
				add(name+" "+op.Name+"'s members", op.Members)
			}
		}
	}
	for _, ot := range p.Tables() {
		add(ot.Protocol+" "+tableOf(ot), ot)
	}
	return append(all, errorTable{name: "the stages'", errs: p.NewConn(nil).Errors})
}

// tableOf names ot by one of its rows, the lowest code's, since tables of one
// protocol label share a Protocol.
func tableOf(ot *core.OpTable) string {
	var low *core.Op
	for _, op := range ot.Ops {
		if low == nil || op.Code < low.Code {
			low = op
		}
	}
	if low == nil {
		return "(empty)"
	}
	return "(" + low.Name + "'s table)"
}

// No NFS error table has a NotFailure row: NFS has no status that is not a
// failure, so every failed operation ends its compound (RFC 20 section 7.3,
// RFC 21 section 11.5).
func TestNoNFSTableHasANotFailureRow(t *testing.T) {
	for _, tb := range nfsErrorTables(t) {
		for _, r := range tb.errs.NotFailures() {
			t.Errorf("%s: NotFailure row %v on ops %v answering %d, want none for NFS", tb.name, r.Err, r.Ops, r.Status)
		}
	}
}
