package ops

import "github.com/cubbit/dittofs/internal/adapter/core"

// Table is SMB's one table, every dialect's, labelled smb. It does not hold,
// and a command joins it as one core.Row line over h. A command the table
// lacks is answered STATUS_NOT_SUPPORTED, so with no row every command is,
// except a CANCEL, which the router refuses before the table and which is
// answered nothing.
func Table(h *Handlers) *core.OpTable {
	t := core.NewOpTable(errorTable(), false)
	t.Protocol = "smb"
	return t
}
