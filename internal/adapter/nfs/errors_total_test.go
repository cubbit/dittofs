package nfs

import (
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
)

// errorTable is one error table New's adapter answers by: its name in a
// failure, the operations it answers for and the versions it answers with no
// operation.
type errorTable struct {
	name string
	errs *core.ErrorTable
	ops  map[uint32]*core.Op
	none core.Range
}

// nfsErrorTables is every error table New builds: each operation table the
// protocol routes to, each compound row's members' table, and the stages'
// table, which answers with no operation at every version any table serves.
func nfsErrorTables(t *testing.T) []errorTable {
	t.Helper()
	d := leakChecked(t)
	h := handlers(d)
	p := protocol.New(tables(d, h), d.Budgets, h.Sessions, hostClock{})

	var all []errorTable
	var add func(name string, ot *core.OpTable)
	add = func(name string, ot *core.OpTable) {
		all = append(all, errorTable{name, ot.Errors, ot.Ops, span(ot.Ops)})
		for _, op := range ot.Ops {
			if op.Members != nil {
				add(name+" "+op.Name+"'s members", op.Members)
			}
		}
	}
	for _, ot := range p.Tables() {
		add(ot.Protocol+" "+tableOf(ot), ot)
	}
	every := all[0].none
	for _, tb := range all {
		every.First = min(every.First, tb.none.First)
		every.Last = max(every.Last, tb.none.Last)
	}
	return append(all, errorTable{name: "the stages'", errs: p.NewConn(nil).Errors, none: every})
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

// span is the versions ops serve together, from the first any serves to the
// last.
func span(ops map[uint32]*core.Op) core.Range {
	var r core.Range
	first := true
	for _, op := range ops {
		if first {
			r, first = op.Versions, false
			continue
		}
		r.First = min(r.First, op.Versions.First)
		r.Last = max(r.Last, op.Versions.Last)
	}
	return r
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
