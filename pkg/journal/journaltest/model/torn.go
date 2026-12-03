package model

import (
	"errors"
	"slices"
	"syscall"
)

// WriteTorn applies a write through share tag that an armed fault tore, to
// which the journal returned err: the device's error. A write the fault fired
// on but kept whole, because it keeps at least the bytes of the call it met,
// returns no error and is no tear: it is applied as any write.
//
// The torn write changes nothing a read or a count shows, in this process: its
// record never entered the index, for the failed append ended its segment.
// What the record's bytes did on the disk is the crash's question, and the
// fault allows every answer a real device does: it cut the call's write after
// the bytes it landed — a cut inside the record's trailing padding, or none at
// all, leaves a record whole enough that a reopen folds it and serves it at
// the version the call drew — while a cut into the record leaves a torn tail a
// reopen reads as absent. The record is held apart until a crash, where the
// crash states take it or not, decided like any unsynced write from what the
// journal shows.
//
// The write refused first for another share's file, or of nothing, never
// reaches a segment, so a tear fires only on a write that was accepted so far:
// any other answer is not the fault's.
//
// decision: no sync makes a torn write's record durable the way syncs cover
// the records of accepted writes: the failed append ended its segment, and
// the journal owes nothing for a record no call ever reported written. A
// journal that synced such a segment and then lost a whole record the device
// had already landed would therefore diverge nothing here — the crash states
// that keep it are enumerated beside the ones that lose it. Hold the model to
// it once a rule says what a synced record the call reported failed owes.
//
// decision: only a tear that fails the write is decided. A tear the device
// reports done, and a write it reports done and loses, leave a hole inside a
// segment the journal later syncs past, and a restart then opens, or refuses
// to open, the segment by what its seal, its later syncs and the roll that
// ended it left, with a loss and a damage count that vary from one run to the
// next. The recovery refuses such a range by design, until the reconcile that
// would handle an interior hole is built. Decide the two when that lands, in
// the trailing and interior cases it can tell apart.
func (m *Model) WriteTorn(tag shareTag, id fileID, off int64, p []byte, mtime int64, err error) error {
	const op = "torn write"
	if mis := m.known(op, id); mis != nil {
		return mis
	}
	f := m.files[id]
	if len(p) == 0 || f != nil && f.tag != tag && f.holdsAnything() {
		return m.mismatch(op, id, "an armed tear fired on a write that is refused or appends nothing before it reaches a segment")
	}
	if !errors.Is(err, syscall.EIO) {
		return m.mismatch(op, id, "returned %v, want the device's error: the write was torn and failed", err)
	}
	// Spent has taken the issued counter over the version this call drew, so
	// that version is the highest issued, and the record carries it: a
	// reopened journal that folds the record serves it there.
	f = m.claim(f, tag, id)
	m.seq++
	f.torn = append(f.torn, &record{
		kind: kindWrite, ext: extent{Off: off, Len: int64(len(p))},
		ver: m.issued, seq: m.seq, data: slices.Clone(p), mtime: mtime,
	})
	return nil
}
