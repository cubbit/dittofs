package model

import (
	"fmt"
	"math"
)

// Op is the operation a step of the model-based test calls.
type Op uint8

// The operations a step calls. Each names the journal call the runner makes
// and the model operation it applies the answer to.
const (
	// OpWrite writes Len bytes, made from Byte, at Off.
	OpWrite Op = iota + 1
	// OpSync syncs the file.
	OpSync
	// OpRead reads the file and keeps the change version the read reports,
	// which the next fill of the file is made as of.
	OpRead
	// OpFill fills one extent an offload of the file reported, at the version
	// it was offered at, as of the change version the last read of the file
	// reported. When nothing was offloaded from the file, it fills the next
	// file something was, through that file's share, or through the other
	// share when the step names the share that does not have its own file.
	OpFill
	// OpStaleFill is OpFill as of the change version of the read before the
	// last, so a change between the two makes the fill stale.
	OpStaleFill
	// OpOffload offloads the file through every version issued. Pick chooses
	// what the callback reports: everything offered, nothing, part of it, or
	// an extent it was not offered. Its low bit set, the callback first
	// writes Len bytes at Off, so a write lands during the offer. Its higher
	// bits choose the offer's limit and widen, each none, small or larger.
	OpOffload
	// OpRelease releases one extent an offload reported, or Off and Len
	// when none did.
	OpRelease
	// OpTruncate truncates the file to Off.
	OpTruncate
	// OpDeallocate deallocates Len bytes at Off.
	OpDeallocate
	// OpDelete deletes the file.
	OpDelete
	// OpSettle settles the file's removals through a version Pick chooses,
	// as a share of every version issued.
	OpSettle
	// OpRepack runs a repack pass over the whole journal.
	OpRepack
	// OpCrash loses the journal's storage and reopens it. Pick chooses the
	// crash: unsynced writes lost, the last one torn after Off bytes, or a
	// subset of them kept, chosen from Off.
	OpCrash
	// OpReopen closes the journal cleanly and opens it again.
	OpReopen
	// OpForget forgets the share's whole tag: every file the share holds is
	// dropped, with its removal markers, and a later call claims the files
	// afresh. A forget the headroom refuses does nothing.
	OpForget
	// OpReserve reserves Off record bytes for Len writes through the share's
	// handle, after closing the reservation the run holds, if it holds one.
	OpReserve
	// OpReservationWrite writes Len bytes, made from Byte, at Off of the file
	// through the reservation the run holds, whatever share the step names:
	// the reservation is its handle's. It does nothing when none was ever
	// reserved.
	OpReservationWrite
	// OpReservationClose closes the reservation the run holds, which a closed
	// or dropped one refuses, and does nothing when none was ever reserved.
	OpReservationClose

	// OpClone clones into Len bytes at Off of the file: it stops holding them
	// and leaves a marker keeping the spec of the clone, whose source and
	// source offset the runner fixes.
	OpClone

	// OpDraw draws a version from the journal, which appends nothing.
	OpDraw
	// OpSetVersionLimit sets the version limit Off above the highest version
	// the journal has issued: a mark relative to the run, as versions grow
	// without bound. An Off of zero sets it at that version, where every
	// draw is refused.
	OpSetVersionLimit

	// OpMarksRecorded has the caller record sync marks durably, as Pick says:
	// by its remainder over three, nothing at this step (the recorded set only
	// grows, so an earlier recording stands), the marks of the last sync that
	// returned any, or the marks of the one before it, which the run's later
	// writes have outgrown. A crash or reopen clears the marks of those two
	// syncs, so a step after one records none until a new sync returns marks;
	// the marks already recorded stand. A crash or reopen then opens the
	// journal with the marks recorded so far.
	OpMarksRecorded

	// OpSince reads Since of the step's file through the step's share, from
	// the version Pick scales the highest version seen to, and demands what
	// it yields match the model.
	OpSince
	// OpExtents reads Extents of the step's file and demands the model's.
	OpExtents
	// OpFiles reads the share's Files and demands the model's.
	OpFiles
	// OpDirtyFiles reads the share's DirtyFiles and demands the model's set.
	OpDirtyFiles

	// OpFailWindow arms the journal so the sync window of the segment holding
	// the newest write fails at that segment's next fsync, whichever call
	// reaches it. It arms one window at a time, and with no write behind it
	// there is no segment to name, so it does nothing.
	OpFailWindow

	// OpTornWrite arms the journal so the next write a share's handle makes
	// to the segment of the newest write is torn after Off bytes of the
	// segment's file and fails with the device's error: its bytes land torn,
	// the write returns the error and no version, and the segment ends. It
	// arms one write at a time, and with no write behind it there is no
	// segment to name, so it does nothing.
	OpTornWrite
	// OpAdvance moves the journal's clock Off sync bounds forward and waits
	// for the journal's goroutines to stop moving, so the sync its timer runs
	// for records no Sync covered happens at this step.
	OpAdvance
	// OpDropOlder drops the held content of the step's extent strictly
	// below the version Pick scales the highest version issued to, as the
	// engine's metadata reconcile does: markerless, never yielded by Since
	// (RFC 1 section 3.3).
	OpDropOlder
	// OpReconciled runs the journal's own Reconciled. This alphabet counts
	// no range — its crashes lose unsynced writes only, so no mark or seal
	// proves a lost byte — so the journal owes nothing and the call answers
	// nil, changing nothing, unless the journal is read-only.
	OpReconciled

	opEnd
)

var opNames = [...]string{
	OpWrite: "write", OpSync: "sync", OpRead: "read", OpFill: "fill", OpStaleFill: "stalefill",
	OpOffload: "offload", OpRelease: "release", OpTruncate: "truncate", OpDeallocate: "deallocate",
	OpDelete: "delete", OpSettle: "settle", OpRepack: "repack", OpCrash: "crash", OpReopen: "reopen", OpForget: "forget",
	OpReserve: "reserve", OpReservationWrite: "reservation_write", OpReservationClose: "reservation_close", OpClone: "clone",
	OpDraw: "draw", OpSetVersionLimit: "set_version_limit", OpMarksRecorded: "marks_recorded",
	OpSince: "since", OpExtents: "extents", OpFiles: "files", OpDirtyFiles: "dirty_files",
	OpFailWindow: "fail_window", OpTornWrite: "torn_write", OpAdvance: "advance",
	OpDropOlder: "drop_older", OpReconciled: "reconciled",
}

func (o Op) String() string {
	if o == 0 || o >= opEnd {
		return fmt.Sprintf("op(%d)", uint8(o))
	}
	return opNames[o]
}

// The shares and files a sequence reaches: two shares on one journal, and
// files enough that each share has two of its own on the journal's streams.
const (
	numShares = 2
	numFiles  = 4
)

// CrashKind is the storage loss of a crash step.
type CrashKind uint8

// The three crashes the storage seam simulates.
const (
	// CrashLost loses every write no sync covered.
	CrashLost CrashKind = iota
	// CrashTorn keeps the last unsynced write cut to its first n bytes.
	CrashTorn
	// CrashReordered keeps a subset of the unsynced writes, chosen from a
	// seed, as a device writing them out of order would.
	CrashReordered
)

func (k CrashKind) String() string {
	if k > CrashReordered {
		return fmt.Sprintf("crash(%d)", uint8(k))
	}
	return [...]string{"lost", "torn", "reordered"}[k]
}

// Step is one call of the model-based test. It names a share and a file by
// number, and holds only small values: every choice that depends on what ran
// before, such as which offloaded extent a fill takes or which version a
// settle reaches, is resolved when the step runs. A sequence with steps
// removed therefore still runs, which is what lets a failing one be shrunk.
//
// decision: a step whose choice finds nothing to take, such as a fill before
// anything was offloaded, does nothing. Shrinking removes the steps a choice
// depended on, and a step that failed instead would turn every such removal
// into a different failure. Check logs how many fill, crash and reopen steps
// did nothing, so a sequence that reads as passing because its choices found
// nothing shows it; draw offloads earlier or more often if fewer than ten
// fills of the default sequence fill.
type Step struct {
	Op    Op
	Share int // 0 or 1
	File  int // 0 to numFiles-1
	Off   int64
	Len   int64
	Byte  byte  // the bytes written, and a write's mtime
	Pick  uint8 // the choice the step resolves when it runs
}

// maxAdvance is the most sync bounds one advance step moves the clock.
const maxAdvance = 8

// valid returns why s cannot be run, or "" when it can.
func (s Step) valid() string {
	switch {
	case s.Op == 0 || s.Op >= opEnd:
		return fmt.Sprintf("no operation %d", s.Op)
	case s.Share < 0 || s.Share >= numShares:
		return fmt.Sprintf("no share %d", s.Share)
	case s.File < 0 || s.File >= numFiles:
		return fmt.Sprintf("no file %d", s.File)
	case s.Off < 0 || s.Len < 0:
		return "a negative offset or length"
	case s.Len > math.MaxInt64-s.Off:
		return "an extent past the largest offset"
	case s.Op == OpTornWrite && s.Off < 1:
		return "a torn write that keeps no byte"
	case s.Op == OpAdvance && (s.Off < 1 || s.Off > maxAdvance):
		return "an advance of no sync bound, or of more than the most one step moves"
	}
	return ""
}

// The limits and widens an offload step chooses from, by its pick: none half
// the time, so most offers carry everything dirty, and otherwise a limit
// that cuts an extent to one byte or a few, and a widen within or past the
// short extents a sequence writes.
var (
	offerLimits = [...]int64{0, 0, 1, 16}
	offerWidens = [...]int64{0, 0, 8, 64}
)

// offer returns the limit and widen of an offload step.
func (s Step) offer() (limit, widen int64) {
	return offerLimits[s.Pick>>3%4], offerWidens[s.Pick>>5%4]
}

// CrashStep returns the crash step that simulates kind with arg: the bytes a
// torn write keeps, or the seed of a reordering. It is the one packing of a
// crash into a step, which crash reads back.
func CrashStep(kind CrashKind, arg uint64) Step {
	return Step{Op: OpCrash, Pick: uint8(kind), Off: int64(arg)}
}

// crash returns the crash a crash step simulates, and its argument: the bytes
// a torn write keeps, or the seed of a reordering.
func (s Step) crash() (CrashKind, uint64) {
	return CrashKind(s.Pick % 3), uint64(s.Off)
}
