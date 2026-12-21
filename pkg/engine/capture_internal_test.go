package engine

import (
	"testing"

	"github.com/cubbit/dittofs/pkg/journal"
)

// A batch claims a file's writes and grows up to its first removal, whatever
// follows it: a truncate, a deallocate or a clone stops the claim, so no
// batch commits at or above a removal whose phase 1 has not, a guard held or
// not.
func TestABatchClaimsUpToTheFirstRemoval(t *testing.T) {
	write := pendingOp{kind: opWrite}
	grow := pendingOp{kind: opTruncate, grow: true}
	for _, c := range []struct {
		name string
		ops  []pendingOp
		want int
	}{
		{"nothing", nil, 0},
		{"writes and a grow", []pendingOp{write, grow, write}, 3},
		{"a truncate", []pendingOp{write, write, {kind: opTruncate}, write}, 2},
		{"a deallocate", []pendingOp{write, {kind: opDeallocate}, write}, 1},
		{"a clone", []pendingOp{write, {kind: opClone}, write}, 1},
		{"a removal first", []pendingOp{{kind: opTruncate}, write}, 0},
	} {
		if got := claimable(c.ops, journal.Version{}); got != c.want {
			t.Errorf("%s: a batch claims %d operations, want %d", c.name, got, c.want)
		}
	}
}

// A batch capped at a file's first record no sync covers claims only the
// operations below it, and still stops at the first removal: one at or
// above the cap is never claimed, and neither is a removal below it.
func TestACappedBatchClaimsOnlyBelowTheCap(t *testing.T) {
	op := func(c uint64, k opKind) pendingOp {
		return pendingOp{kind: k, version: journal.Version{Counter: c}}
	}
	for _, c := range []struct {
		name string
		ops  []pendingOp
		from uint64
		want int
	}{
		{
			"writes below and above",
			[]pendingOp{op(1, opWrite), op(2, opWrite), op(3, opWrite)},
			2, 1,
		},
		{"every write at or above", []pendingOp{op(2, opWrite), op(3, opWrite)}, 2, 0},
		{
			"a removal above the cap",
			[]pendingOp{op(1, opWrite), op(2, opWrite), op(3, opTruncate)},
			2, 1,
		},
		{
			"a removal below the cap",
			[]pendingOp{op(1, opWrite), op(2, opTruncate), op(3, opWrite)},
			4, 1,
		},
	} {
		if got := claimable(c.ops, journal.Version{Counter: c.from}); got != c.want {
			t.Errorf("%s: capped at %d, claims %d, want %d", c.name, c.from, got, c.want)
		}
	}
}
