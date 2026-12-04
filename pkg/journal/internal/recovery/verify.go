package recovery

import (
	"context"
	"errors"
	"math"
	"slices"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/durability"
)

// FoldResult is the fold's answer: the index it re-derived, with the two
// flags naming a pass whose fold raced what the running journal does.
// Either flag makes a caller that diffs its index against the live one
// withhold the comparison — Verify's own markers name the rules.
//
// decision: a fold's answer is sound for every purpose but the diff
// Verify draws, in the two shapes it hands the caller a flag for. A
// segment answered gone: the rebuild's withhold set is global — a loss or
// forget record anywhere cancels records everywhere — and reclamation
// carries those header-only records to new places before retiring their
// old homes, so a carry landing in a segment the fold never listed drops
// the cancel and feeds cancelled records as held; the open itself never
// meets the race, for the attach pass is its directory's only linker. An
// aside record would not read: its body carries the cancellation other
// records answer to, and a fold that missed it missed the cancel, the
// same loss of the answer a carry drops. The caller that diffs the fold
// against a live index draws no Unindexed half from either pass. Overturned
// by a carry that leaves its loss or forget record at a place the fold's
// own listing still names, and by a fold that reads an unread aside's
// effects through the journal's own runtime state rather than its body.
type FoldResult struct {
	Rebuilt rebuilt

	// Gone names whether any segment of the list answered gone while the
	// fold ran.
	Gone bool

	// Held names whether the fold held any record — an aside whose body
	// read a device fault refused, a content read the open's unread rules
	// held, anything the fold's readers answer errHeldUnread by, whatever
	// the class: a held record's effect is undecided until it reads, and
	// a fold that missed any one of them missed the cancellation another
	// record answers to, so a diff over it could report records the
	// journal rightly lacks. The fold does not sort the held by what
	// their effect would have been — it could not, over bytes nobody
	// returned — so the caller withholds the comparison whenever any
	// record is held, erring toward the quiet half; the withholds that
	// name nothing the journal could have reported are the cost of the
	// rule, paid only until the held record reads.
	Held bool
}

// Fold re-derives the placement index the records on the named segments
// make, without running any of recovery's changing phases. It is the
// read-only half of Run: the same scans, aside decoding, verification and
// tail classing, over the segments the caller names rather than a
// directory listing — so the journal's Verify (RFC 1 section 4.4) can
// hold the fold's answer beside the index the running journal serves and
// report what the two disagree on.
//
// segs names one SegmentInfo per segment of the live set, its header
// verified; the caller reads the headers itself, as the owner of the set its
// segments come from. failed is the failed list the open hands the rebuild —
// the records whose loss record could not be appended, which stay failed so
// their placements take no index entry; a fold without them would count
// every such record the index lacks. nil is none.
//
// floor is the rebuild's Finish floor. Verify passes a zero floor: the
// records' admission was decided when the journal wrote them, and the fold
// re-derives placement, never admission, so no live share floor must be
// reproduced; the floor's one other reach — a fill a recovery would refuse —
// names no record the running journal ever appended.
//
// Fold reads the segments through the same bound the open's reads take and
// touches no byte it does not read. It mutates nothing: not the storage it
// reads, not the caller's failed list, and none of the state a running
// journal serves. A read the bound did not clear answers as an
// UnreadableRangesError, the open's word for "the device must clear this
// before the answer counts"; a cancellation or deadline answers as itself.
//
// decision: the calls beneath the fold — the scans, decodeAsides, the
// remainder and rotten proofs, classifyTails, the feed and Finish — write
// only what they return: the one scratch index, its counters and the tails.
// The phases that change the directory (the seal, the reconcile, the spares,
// the emptying) are Run's, none reachable from this call, so the diff Verify
// draws cannot re-run them by accident. Overturned by a fold-side cache or
// registry, which must stay out of these calls.
//
// A read the callers' answers race — a segment gone under the fold, an
// aside held — does not fail the call: the answer names it in FoldResult,
// so the caller withholds what a raced answer would mislead.
func Fold(ctx context.Context, deps Deps, identity core.JournalID, segs []SegmentInfo, floor core.Version, failed []durability.Failed) (FoldResult, error) {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return FoldResult{}, ctxErr
	}
	if deps.FS == nil {
		return FoldResult{}, errors.New("recovery: the fold needs the filesystem it reads")
	}
	rd := newReader(ctx, deps.FS, deps.Clock, deps.Log)
	defer func() { _ = rd.Close() }()

	// No extent limit: a bound is a write-time refusal, and the fold compares
	// placements the records already made; no caller's bound may hide a record
	// behind the same refusal its index answers by. One reader at a time, for
	// the same reason the operator's single pass reads one at a time: the
	// descriptor budget bounds what the journal itself opens.
	out, _, _, err := rebuildIndex(ctx, rd, identity, segs, successorSet(segs), floor,
		math.MaxInt64, 1, nil, nil, false, failed, Attached{Own: segs}, nil, nil, nil)
	if err != nil {
		if len(rd.unread) > 0 && !isContextErr(err) {
			return FoldResult{}, &core.UnreadableRangesError{Ranges: rd.Unreadable()}
		}
		return FoldResult{}, err
	}
	return FoldResult{Rebuilt: out, Gone: goneAny(out.Scans), Held: len(rd.held) > 0}, nil
}

// goneAny answers whether any scan the fold built marks its segment gone.
func goneAny(scs []segmentScan) bool {
	return slices.ContainsFunc(scs, func(sc segmentScan) bool { return sc.Gone })
}
