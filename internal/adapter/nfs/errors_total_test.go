package nfs

import (
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/ops/mount"
	"github.com/cubbit/dittofs/internal/adapter/nfs/ops/nlm"
	"github.com/cubbit/dittofs/internal/adapter/nfs/ops/nsm"
	v3 "github.com/cubbit/dittofs/internal/adapter/nfs/ops/v3"
	v4 "github.com/cubbit/dittofs/internal/adapter/nfs/ops/v4"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
)

// errorTable is one error table New's adapter answers by: its name in a
// failure, the operations it answers for, the versions it answers with no
// operation, the errors its callers can hand it (nil: none declared), and
// whether its domain leaves out the refusals of a row's versions, needs and
// members, which its rows must then give no cause for.
type errorTable struct {
	name   string
	errs   *core.ErrorTable
	ops    map[uint32]*core.Op
	none   core.Range
	domain []error
	plain  bool
}

// declared is a table's domain as its package declares it beside the table.
type declared struct {
	domain []error
	plain  bool
}

// nfsErrorTables is every error table New builds: each operation table the
// protocol routes to, each compound row's members' table, and the stages'
// table, which answers with no operation at every version any table serves.
// Each carries the domain its package declares beside it; the control table
// is known by its INIT row.
func nfsErrorTables(t *testing.T) []errorTable {
	t.Helper()
	d := leakChecked(t)
	h := handlers(d)
	tabs := tables(d, h)
	p := protocol.New(tabs, d.Budgets, h.Sessions, hostClock{})

	domains := map[*core.OpTable]declared{
		tabs.V3:    {v3.Receives(), true},
		tabs.V4:    {v4.CompoundReceives(), false},
		tabs.Mount: {mount.Receives(), true},
		tabs.NLM:   {nlm.Receives(), true},
		tabs.NSM:   {nsm.Receives(), true},
	}
	if c := tabs.V4.Ops[wire.ProcCompound]; c != nil && c.Members != nil {
		domains[c.Members] = declared{v4.MemberReceives(), false}
	}
	var all []errorTable
	var add func(name string, ot *core.OpTable)
	add = func(name string, ot *core.OpTable) {
		dm, ok := domains[ot]
		if init := ot.Ops[wire.GSSProcInit]; !ok && init != nil && init.Name == "rpcsec_gss_init" {
			dm = declared{protocol.ControlReceives(), true}
		}
		all = append(all, errorTable{name, ot.Errors, ot.Ops, span(ot.Ops), dm.domain, dm.plain})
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
	return append(all, errorTable{name: "the stages'", errs: p.NewConn(nil).Errors, none: every, domain: protocol.StagesReceive()})
}

// Every error table New builds has a row for every error its package declares
// its callers can hand it, sentinels and typed values alike, with no
// operation at every version it answers and for every operation at every
// version it serves. A table with no declared domain fails, and so does a
// table whose domain leaves out the refusals of a row's versions, needs and
// members while a row gives cause for one. A service error added to a domain
// with no NFS row fails here until NFS says what it means on its wire (RFC 20
// section 7.3, RFC 21 sections 11.5 and 11.6).
func TestEveryNFSTableIsTotal(t *testing.T) {
	for _, tb := range nfsErrorTables(t) {
		if tb.domain == nil {
			t.Errorf("%s: no declared domain, want the errors its callers can hand it", tb.name)
			continue
		}
		if tb.plain {
			for _, op := range tb.ops {
				if op.Versions != tb.none || op.Needs != core.NeedsNothing || op.Members != nil {
					t.Errorf("%s: %s serves %v, needs %v, has members %t; want the table's versions %v, no needs and no members, which its domain assumes",
						tb.name, op.Name, op.Versions, op.Needs, op.Members != nil, tb.none)
				}
			}
		}
		for _, g := range tb.errs.Gaps(tb.domain, tb.ops, tb.none) {
			op := "no operation"
			if g.Op != nil {
				op = g.Op.Name
			}
			t.Errorf("%s: %v on %s at version %d has no row, want one", tb.name, g.Err, op, g.Version)
		}
	}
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
