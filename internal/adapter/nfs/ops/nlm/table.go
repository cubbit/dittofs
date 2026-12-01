// Package nlm is the network lock manager's operations, version 4's, one
// table for its procedures (RFC 21 section 11).
package nlm

//go:generate go run ../../wire/gen -o codec_gen.go -types codec_types_gen_test.go table.go null.go types.go

import (
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
)

// nfs3 is the label of NFSv3 and its auxiliary programs, NLM among them
// (RFC 20 section 10.1).
const nfs3 = "nfs3"

// Table is NLM version 4's table, labelled nfs3: its NULL, procedure 0, its row
// carrying NLM's prefix on its name, since core refuses two tables of one label
// holding one row name, nfs3 covering all four programs. A procedure the table
// lacks is answered PROC_UNAVAIL (RFC 5531 section 9).
//
// Its errors are errorTable's, whose fault is the RPC accept state SYSTEM_ERR
// (RFC 21 section 11.5, "The fault status").
func Table() *core.OpTable {
	nullRow := core.Row[void, void](0, "NLM_NULL", core.NeedsNothing, null)
	nullRow.Versions = core.Range{First: wire.VersNLM4, Last: wire.VersNLM4}
	t := core.NewOpTable(
		errorTable(),
		false,
		nullRow,
	)
	t.Protocol = nfs3

	return t
}
