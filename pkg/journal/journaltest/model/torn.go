package model

import (
	"errors"
	"syscall"
)

// WriteTorn applies a write through share tag that an armed fault tore, to
// which the journal returned err: the device's error. A write the fault fired
// on but kept whole, because it keeps at least the bytes of the call it met,
// returns no error and is no tear: it is applied as any write. The write changed
// nothing a read or a crash shows: its record's bytes landed torn in a segment
// the failed append ended, and the index never named it. The version it drew
// is spent, which the target reports through Spent, so the next write's
// version exceeds it.
//
// The write refused first for another share's file, or of nothing, never
// reaches a segment, so a tear fires only on a write that was accepted so far:
// any other answer is not the fault's.
//
// decision: only a tear that fails the write is decided. A tear the device
// reports done, and a write it reports done and loses, leave a hole inside a
// segment the journal later syncs past, and a restart then opens, or refuses
// to open, the segment by what its seal, its later syncs and the roll that
// ended it left, with a loss and a damage count that vary from one run to the
// next. The recovery refuses such a range by design, until the reconcile that
// would handle an interior hole is built. Decide the two when that lands, in
// the trailing and interior cases it can tell apart.
func (m *Model) WriteTorn(tag shareTag, id fileID, n int, err error) error {
	const op = "torn write"
	if mis := m.known(op, id); mis != nil {
		return mis
	}
	if f := m.files[id]; n == 0 || f != nil && f.tag != tag && f.holdsAnything() {
		return m.mismatch(op, id, "an armed tear fired on a write that is refused or appends nothing before it reaches a segment")
	}
	if !errors.Is(err, syscall.EIO) {
		return m.mismatch(op, id, "returned %v, want the device's error: the write was torn and failed", err)
	}
	return nil
}
