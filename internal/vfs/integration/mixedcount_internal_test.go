package integration

import (
	"slices"
	"testing"
)

// mixedTally counts, of a window's transactions, the existence commits, the
// appenders' file records and the fsync rounds, and leaves out a marks write,
// a fold and a commit begun before the window.
func TestMixedTallyCountsTheWindowsExistenceCommits(t *testing.T) {
	txns := []txnKeys{
		{size: true, other: true, files: 3},                  // appenders only
		{existence: true, other: true},                       // an fsync round alone
		{existence: true, size: true, other: true, files: 2}, // an fsync round that swept appenders
		{marks: true, other: true},                           // a marks write
		{other: true},                                        // a fold
		{size: true, other: true, files: 5, straddled: true}, // begun before the window
		{size: true, other: true, files: 7},                  // appenders only
	}

	got := mixedTally(txns)

	if got.txns != 4 {
		t.Errorf("existence commits %d, want 4", got.txns)
	}

	if got.records != 12 {
		t.Errorf("appender records %d, want 12", got.records)
	}

	if got.rounds != 2 {
		t.Errorf("fsync rounds %d, want 2", got.rounds)
	}

	if got.swept != 1 {
		t.Errorf("fsync rounds that wrote an appender %d, want 1", got.swept)
	}

	if got.appenderTxns != 3 {
		t.Errorf("existence commits that wrote an appender %d, want 3", got.appenderTxns)
	}

	if want := []int{3, 2, 7}; !slices.Equal(got.perCommit, want) {
		t.Errorf("appender records per commit %v, want %v", got.perCommit, want)
	}

	median, most := got.filesPerCommit()
	if median != 3 || most != 7 {
		t.Errorf("appender records per commit: median %d and most %d, want 3 and 7", median, most)
	}
}

// filesPerCommit is the median and the most of the appender records per
// commit, the upper median for an even count, zero for none.
func TestMixedFilesPerCommitTakesTheUpperMedian(t *testing.T) {
	tests := []struct {
		name      string
		perCommit []int
		median    int
		most      int
	}{
		{name: "none"},
		{name: "odd count", perCommit: []int{3, 2, 7}, median: 3, most: 7},
		{name: "even count", perCommit: []int{3, 2, 7, 5}, median: 5, most: 7},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			median, most := mixedCounts{perCommit: tt.perCommit}.filesPerCommit()
			if median != tt.median || most != tt.most {
				t.Errorf(
					"filesPerCommit of %v = median %d and most %d, want %d and %d",
					tt.perCommit, median, most, tt.median, tt.most,
				)
			}
		})
	}
}

// mixedError fails a window whose existence commits, splits aside, are as
// many as the files they committed (one transaction per file, which RFC 8
// §5.2 forbids), and a window with no fsync round, which measures no sweep.
func TestMixedErrorFailsOneTransactionPerFile(t *testing.T) {
	tests := []struct {
		name   string
		counts mixedCounts
		splits int
		want   string // the error's text, empty for none
	}{
		{
			name:   "one transaction per file",
			counts: mixedCounts{txns: 4, records: 2, rounds: 2},
			want: "4 existence commits, 0 of them splits, for at least 4 file commits: " +
				"one transaction per file",
		},
		{
			name:   "a round of two batches",
			counts: mixedCounts{txns: 2, records: 64, rounds: 1},
		},
		{
			name:   "splits are extra transactions",
			counts: mixedCounts{txns: 5, records: 2, rounds: 2},
			splits: 2,
		},
		{
			name:   "one split too few",
			counts: mixedCounts{txns: 5, records: 2, rounds: 2},
			splits: 1,
			want: "5 existence commits, 1 of them splits, for at least 4 file commits: " +
				"one transaction per file",
		},
		{
			name:   "no fsync round",
			counts: mixedCounts{txns: 3, records: 64},
			want:   errNoFsyncRound.Error(),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := mixedError(tt.counts, tt.splits)

			got := ""
			if err != nil {
				got = err.Error()
			}

			if got != tt.want {
				t.Errorf("mixedError(%+v, %d) = %q, want %q", tt.counts, tt.splits, got, tt.want)
			}
		})
	}
}
