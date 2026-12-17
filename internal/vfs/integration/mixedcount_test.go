package integration

import (
	"errors"
	"fmt"
	"slices"
)

// mixedCounts is what one window of B5's mixed case committed: its existence
// commits (txns), the appenders' file records they wrote (records, one per
// appender per commit), the commits that wrote an overwrite record (rounds:
// not the group commits, since take() puts first only the files asked for now,
// so an fsyncing file swept into the second batch makes both batches count), those of
// them that also wrote an appender's record (swept), the existence commits
// that wrote an appender's record (appenderTxns, the commits BenchmarkB5's
// append-interval case counts), and the appender records of each of those
// (perCommit), in commit order.
type mixedCounts struct {
	txns         int
	records      int
	rounds       int
	swept        int
	appenderTxns int
	perCommit    []int
}

// mixedTally counts txns, with only the appenders watched: an existence
// commit wrote an overwrite record, an appender's file record or both. A
// marks write and a fold are none, and a commit begun before the window is
// left out, since some of its files were staged before it.
func mixedTally(txns []txnKeys) mixedCounts {
	var c mixedCounts

	for _, t := range txns {
		if t.straddled || (!t.existence && !t.size) {
			continue
		}

		c.txns++
		c.records += t.files

		if t.existence {
			c.rounds++
		}

		if t.existence && t.size {
			c.swept++
		}

		if t.size {
			c.appenderTxns++
			c.perCommit = append(c.perCommit, t.files)
		}
	}

	return c
}

// filesPerCommit is the median and the most of perCommit, the upper median
// for an even count, zero for none.
func (c mixedCounts) filesPerCommit() (median, most int) {
	if len(c.perCommit) == 0 {
		return 0, 0
	}

	sorted := slices.Sorted(slices.Values(c.perCommit))

	return sorted[len(sorted)/2], sorted[len(sorted)-1]
}

// errNoFsyncRound is a window in which no commit wrote an overwrite record:
// the fsyncs started no group commit, so the window measured no sweep.
var errNoFsyncRound = errors.New(
	"no fsync round committed in the window: the fsyncs overwrote no committed content",
)

// mixedError checks RFC 8 §5.2's one transaction per bounded batch, "not
// one per write or per file", over a window: its existence commits, less
// the splits, each one transaction more, must be fewer than the files they
// committed. Each commit that wrote an overwrite record held at least one
// fsyncing file, and each appender record is one file, so those two are a
// lower bound on the files committed.
//
// decision: the bound counts one fsyncing file per round, since a
// transaction's keys do not say how many overwritten files it holds. With
// batches of one file both sides are equal and the window fails; with 64
// appenders pending at every round, any batching passes it.
func mixedError(c mixedCounts, splits int) error {
	if c.rounds == 0 {
		return errNoFsyncRound
	}

	if files := c.records + c.rounds; c.txns-splits >= files {
		return fmt.Errorf(
			"%d existence commits, %d of them splits, for at least %d file commits: "+
				"one transaction per file",
			c.txns,
			splits,
			files,
		)
	}

	return nil
}
