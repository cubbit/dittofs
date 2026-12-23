package integration

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"testing"
	"time"
)

func TestCutOffRecorder(t *testing.T) {
	opened := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	r := &cutOffRecorder{now: func() time.Time { return opened }}

	var passed []string

	trace := r.tracer(
		func(ctx context.Context, op string, _ ...slog.Attr) (context.Context, func(error)) {
			passed = append(passed, op)

			return ctx, func(error) {}
		},
	)

	since := slog.Duration("since_cut_off", 40*time.Millisecond)
	byAge := slog.Bool("due_by_age", true)

	trace(t.Context(), "engine.sync", since, byAge)
	trace(t.Context(), "engine.existence_commit", slog.Int("files", 2), since, byAge)
	trace(t.Context(), "engine.existence_commit", since, slog.Bool("due_by_age", false))
	trace(t.Context(), "engine.existence_commit", since)
	trace(t.Context(), "engine.existence_commit", byAge)

	cutOff := opened.Add(-40 * time.Millisecond)
	want := []engineCommit{
		{opened: opened, cutOff: cutOff, byAge: true, wired: true, files: 2},
		{opened: opened, cutOff: cutOff, wired: true},
		{opened: opened, cutOff: cutOff},
		{opened: opened, byAge: true},
	}

	if got := r.take(); !slices.Equal(got, want) {
		t.Errorf("commits = %v, want %v", got, want)
	}

	if got := r.take(); len(got) != 0 {
		t.Errorf("commits after a take = %v, want none", got)
	}

	ops := []string{
		"engine.sync",
		"engine.existence_commit",
		"engine.existence_commit",
		"engine.existence_commit",
		"engine.existence_commit",
	}
	if !slices.Equal(passed, ops) {
		t.Errorf("spans passed on = %v, want %v", passed, ops)
	}
}

// Times are milliseconds from one origin, the age is 1000 and a cut-off may be
// derived 100 late.
func TestIntervalsOf(t *testing.T) {
	at := func(ms int) time.Time {
		return time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).Add(time.Duration(ms) * time.Millisecond)
	}
	due := func(cutOff, opened int) engineCommit {
		return engineCommit{opened: at(opened), cutOff: at(cutOff), byAge: true, wired: true}
	}
	retry := func(cutOff, opened int) engineCommit {
		return engineCommit{opened: at(opened), cutOff: at(cutOff), wired: true}
	}
	write := func(begun, ended int) writeSpan {
		return writeSpan{begun: at(begun), ended: at(ended)}
	}

	for _, tc := range []struct {
		name    string
		commits []engineCommit
		writes  []writeSpan
		want    intervals
		err     error
	}{
		{name: "nothing committed"},
		{name: "one commit", commits: []engineCommit{due(1000, 1300)}},
		{
			name:    "an age apart, the span opening late",
			commits: []engineCommit{due(1000, 1900), due(2000, 2010), due(3000, 3010)},
			want:    intervals{judged: 2},
		},
		{
			name:    "short of an age by all a cut-off may be late",
			commits: []engineCommit{due(1000, 1010), due(1900, 1910)},
			want:    intervals{judged: 1},
		},
		{
			name:    "short of an age by more",
			commits: []engineCommit{due(1000, 1010), due(1899, 1910)},
			want:    intervals{judged: 1},
			err:     errTooSoon,
		},
		{
			name:    "short by the time of a write in flight at the first cut-off",
			commits: []engineCommit{due(1000, 1010), due(1500, 1510)},
			writes:  []writeSpan{write(700, 1050), write(600, 1100), write(900, 1001)},
			want:    intervals{judged: 1},
		},
		{
			name:    "short by more than the write in flight",
			commits: []engineCommit{due(1000, 1010), due(1499, 1510)},
			writes:  []writeSpan{write(600, 1100)},
			want:    intervals{judged: 1},
			err:     errTooSoon,
		},
		{
			name:    "a write that ended when the cut-off may have been read",
			commits: []engineCommit{due(1000, 1010), due(1500, 1510)},
			writes:  []writeSpan{write(600, 900)},
			want:    intervals{judged: 1},
		},
		{
			name:    "a write that ended before the first cut-off",
			commits: []engineCommit{due(1000, 1010), due(1500, 1510)},
			writes:  []writeSpan{write(600, 899)},
			want:    intervals{judged: 1},
			err:     errTooSoon,
		},
		{
			name:    "a write that began after the first cut-off",
			commits: []engineCommit{due(1000, 1010), due(1500, 1510)},
			writes:  []writeSpan{write(1001, 1200)},
			want:    intervals{judged: 1},
			err:     errTooSoon,
		},
		{
			name:    "a write in flight for as long as proves nothing",
			commits: []engineCommit{due(1000, 1010), due(1200, 1210), due(2200, 2210)},
			writes:  []writeSpan{write(100, 1005)},
			want:    intervals{judged: 1, unjudged: 1},
		},
		{
			name:    "a write in flight for just under that",
			commits: []engineCommit{due(1000, 1010), due(1020, 1030)},
			writes:  []writeSpan{write(101, 1005)},
			want:    intervals{judged: 1},
		},
		{
			name:    "a second batch, whatever is in flight",
			commits: []engineCommit{due(1000, 1010), due(1010, 1030)},
			writes:  []writeSpan{write(0, 5000)},
			err:     errSecondBatch,
		},
		{
			name:    "a retry in the run",
			commits: []engineCommit{due(1000, 1010), retry(1110, 1120), due(1200, 1210)},
			want:    intervals{unjudged: 2},
		},
		{
			name:    "a commit with no cut-off",
			commits: []engineCommit{due(1000, 1010), {opened: at(2010), byAge: true}},
			err:     errNoCutOff,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := intervalsOf(tc.commits, tc.writes, time.Second)
			if got != tc.want || !errors.Is(err, tc.err) {
				t.Errorf("intervalsOf = %+v, %v, want %+v, %v", got, err, tc.want, tc.err)
			}
		})
	}
}

// Times are milliseconds from one origin, three files, and a cut-off may be
// derived 100 late. File 0 is written inside each interval, file 1 skips the
// second and its next write returns after the third cut-off could have been
// read, and file 2's writes straddle the cut-offs.
func TestRoundSpans(t *testing.T) {
	const files = 3

	at := func(ms int) time.Time {
		return time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).Add(time.Duration(ms) * time.Millisecond)
	}
	due := func(cutOff int) engineCommit {
		return engineCommit{opened: at(cutOff + 10), cutOff: at(cutOff), byAge: true, wired: true}
	}
	write := func(begun, ended int) writeSpan {
		return writeSpan{begun: at(begun), ended: at(ended)}
	}

	writes := []writeSpan{
		write(1100, 1200), write(300, 400), write(950, 1950),
		write(2100, 2200), write(2500, 2950), write(1950, 3050),
	}
	reported := []engineCommit{due(1000), due(2000), due(3000)}

	for _, tc := range []struct {
		name     string
		window   int
		reported []engineCommit
		want     []roundSpan
	}{
		{
			name:     "the last two commits",
			window:   2,
			reported: reported,
			want:     []roundSpan{{least: 1, most: 2}, {least: 1, most: 3}},
		},
		{
			name:     "the first commit, with no cut-off before it",
			window:   3,
			reported: reported,
			want:     []roundSpan{{least: 1, most: 2}, {least: 1, most: 2}, {least: 1, most: 3}},
		},
		{name: "fewer reported than the window", window: 4, reported: reported},
		{
			name:     "a retry",
			window:   1,
			reported: []engineCommit{due(1000), {opened: at(1110), cutOff: at(1100), wired: true}},
		},
		{
			name:     "a commit with no cut-off",
			window:   1,
			reported: []engineCommit{{opened: at(1010), byAge: true}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := roundSpans(tc.window, tc.reported, writes, files, 100*time.Millisecond)
			if !slices.Equal(got, tc.want) {
				t.Errorf("roundSpans = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// The engine takes its files at the cut-off and captures their writes until
// the commit's span opens, so a write begun just after the cut-off may ride in
// that round: the next round need not carry it. 64 files written once before
// the first cut-off at 1000, then each again, one 5 ms after that cut-off and
// before the span opened, the rest after it.
func TestRoundSpansWriteCapturedAfterTheCutOff(t *testing.T) {
	const files = 64

	at := func(ms int) time.Time {
		return time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).Add(time.Duration(ms) * time.Millisecond)
	}

	writes := make([]writeSpan, 2*files)
	for f := range files {
		writes[f] = writeSpan{begun: at(500), ended: at(600)}
		writes[files+f] = writeSpan{begun: at(1200), ended: at(1300)}
	}

	writes[files] = writeSpan{begun: at(1005), ended: at(1008)}

	reported := []engineCommit{
		{opened: at(1010), cutOff: at(1000), byAge: true, wired: true, files: 64},
		{opened: at(2010), cutOff: at(2000), byAge: true, wired: true, files: 63},
	}
	commits := []existenceCommit{{files: 64}, {files: 63}}

	spans := roundSpans(len(commits), reported, writes, files, 100*time.Millisecond)
	if err := appendIntervalError(commits, files, spans, 2*time.Second, time.Second); err != nil {
		t.Errorf("appendIntervalError over roundSpans %+v = %v, want nil", spans, err)
	}
}
