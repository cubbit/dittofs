package integration

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/cubbit/dittofs/pkg/engine"
)

// engineCommit is one existence commit as the engine's span reported it: when
// the span opened, the cut-off of its group commit, and whether that group
// commit is due by age. A span that does not carry both attributes leaves
// wired false. files is the batch the span committed, which a split of the
// batch may write as several store transactions.
type engineCommit struct {
	opened time.Time
	cutOff time.Time
	byAge  bool
	wired  bool
	files  int
}

// cutOffRecorder keeps the engine's existence commits in the order their
// spans opened.
//
// The engine reports how long ago the cut-off was, so the recorder's clock
// must run with the engine's. It reads that clock just after the engine did,
// so a derived cut-off is never early, and late by the time between the two
// readings.
type cutOffRecorder struct {
	now func() time.Time

	mu      sync.Mutex
	commits []engineCommit
}

// tracer is inner, keeping each engine.existence_commit span as it opens.
func (r *cutOffRecorder) tracer(inner engine.Tracer) engine.Tracer {
	return func(ctx context.Context, op string, attrs ...slog.Attr) (context.Context, func(error)) {
		if op == "engine.existence_commit" {
			r.record(attrs)
		}

		return inner(ctx, op, attrs...)
	}
}

func (r *cutOffRecorder) record(attrs []slog.Attr) {
	c := engineCommit{opened: r.now()}

	var since, age bool

	for _, a := range attrs {
		switch {
		case a.Key == "since_cut_off" && a.Value.Kind() == slog.KindDuration:
			c.cutOff, since = c.opened.Add(-a.Value.Duration()), true
		case a.Key == "due_by_age" && a.Value.Kind() == slog.KindBool:
			c.byAge, age = a.Value.Bool(), true
		case a.Key == "files" && a.Value.Kind() == slog.KindInt64:
			c.files = int(a.Value.Int64())
		}
	}

	c.wired = since && age

	r.mu.Lock()
	r.commits = append(r.commits, c)
	r.mu.Unlock()
}

// take returns the commits kept since the last take.
func (r *cutOffRecorder) take() []engineCommit {
	r.mu.Lock()
	defer r.mu.Unlock()

	commits := r.commits
	r.commits = nil

	return commits
}

// writeSpan is when one write call began and when it returned.
type writeSpan struct {
	begun time.Time
	ended time.Time
}

// intervals is how many pairs of consecutive group commits due by age a run
// had: those whose spacing was judged and those it could not judge.
type intervals struct {
	judged   int
	unjudged int
}

// cutOffLate is the share of the existence age allowed for a cut-off derived
// late: the recorder's clock reading trails the engine's by a scheduling
// delay. The batches of one group commit are told apart without it.
const cutOffLate = 10

var (
	errNoCutOff    = errors.New("the engine reported no cut-off")
	errSecondBatch = errors.New("second batch of one group commit")
	errTooSoon     = errors.New("two group commits due by age in one existence interval")
)

// intervalsOf checks RFC 8 §15.4 B5, at most one group commit due by age per
// journal per existence interval, on the existence commits of one journal, in
// order, and the writes that ran beside them. Every file must fit one batch,
// so a group commit is one existence commit.
//
// The interval runs between cut-offs (RFC 8 §5.1). The first group commit
// takes every write staged at or before its cut-off, so the next one's oldest
// write was staged after it, or was in flight at it: its clock was read before
// the cut-off and it was staged after. So the next cut-off is an age or more
// after the earlier of the first cut-off and the start of the oldest write in
// flight at it. A pair where that write had run for about an age proves
// nothing, and counts as unjudged.
//
// A commit whose cut-off is not after the span of the one before it opened is
// of the same group commit, since a group commit starts only once the one
// before it ended.
//
// Nothing asks for a commit in the runs this checks, so a commit not due by
// age is a retry. RFC 8 §5.1 leaves retries out of the interval, and a failed
// batch leaves files to other group commits, so such a run is all unjudged.
func intervalsOf(
	commits []engineCommit,
	writes []writeSpan,
	age time.Duration,
) (intervals, error) {
	var n intervals

	retried := false

	for i, c := range commits {
		if !c.wired {
			return n, fmt.Errorf("existence commit %d: %w", i+1, errNoCutOff)
		}

		retried = retried || !c.byAge
	}

	if retried {
		n.unjudged = max(0, len(commits)-1)

		return n, nil
	}

	late := age / cutOffLate

	for i := 1; i < len(commits); i++ {
		prev, next := commits[i-1], commits[i]
		if !next.cutOff.After(prev.opened) {
			return n, fmt.Errorf("existence commit %d: %w", i+1, errSecondBatch)
		}

		from := oldestInFlight(writes, prev.cutOff, late)
		if prev.cutOff.Sub(from) >= age-late {
			n.unjudged++

			continue
		}

		n.judged++

		if got, want := next.cutOff.Sub(from), age-late; got < want {
			return n, fmt.Errorf(
				"existence commit %d: %w: its cut-off is %v after the one before it, whose "+
					"oldest write in flight began %v before it, want %v or more after that write",
				i+1, errTooSoon, next.cutOff.Sub(prev.cutOff), prev.cutOff.Sub(from), want,
			)
		}
	}

	return n, nil
}

// oldestInFlight is when the oldest of writes in flight at cutOff began, or
// cutOff when none was. The real cut-off may be up to late before cutOff, so a
// write that returned in that time counts as in flight.
func oldestInFlight(writes []writeSpan, cutOff time.Time, late time.Duration) time.Time {
	oldest := cutOff

	for _, w := range writes {
		if w.begun.Before(oldest) && !w.ended.Before(cutOff.Add(-late)) {
			oldest = w.begun
		}
	}

	return oldest
}

// roundSpan is how many files one existence commit must carry, least, and
// how many it may, most, and the batch its group commit's span committed.
type roundSpan struct {
	least int
	most  int
	files int
}

// roundSpans is, for each of the last window existence commits of reported,
// how many of files it must carry and how many it may, from its group commit's
// cut-off, the cut-off of the one before it, and the writes, the write of file
// f at writes[k*files+f]. It is nil when the commits cannot be paired with
// cut-offs: fewer reported than window, one with no cut-off, or a retry, which
// leaves files to other group commits.
//
// A group commit takes every file staged after the cut-off before it and at
// or before its own, and a write is staged between its start and its return.
// So a file must be in the commit when one of its writes began after the
// earlier cut-off and returned before the later one could have been read, and
// may be when one of its writes returned after the earlier cut-off could have
// been read and began at or before the later one. A cut-off may be derived up
// to late after the engine read it. The earlier group commit captures its
// files' writes until its span opens, so a write must be in the later commit
// only when it began after that span opened. The first commit reported has no
// cut-off before it, so every write up to its own counts.
func roundSpans(
	window int,
	reported []engineCommit,
	writes []writeSpan,
	files int,
	late time.Duration,
) []roundSpan {
	if len(reported) < window {
		return nil
	}

	for _, c := range reported {
		if !c.wired || !c.byAge {
			return nil
		}
	}

	spans := make([]roundSpan, window)

	for i := range spans {
		at := len(reported) - window + i
		cutOff := reported[at].cutOff

		var prev, captured time.Time
		if at > 0 {
			prev, captured = reported[at-1].cutOff, reported[at-1].opened
		}

		spans[i].files = reported[at].files

		must, may := make([]bool, files), make([]bool, files)

		for j, w := range writes {
			f := j % files
			must[f] = must[f] || w.begun.After(captured) && !w.ended.After(cutOff.Add(-late))
			may[f] = may[f] || w.ended.After(prev.Add(-late)) && !w.begun.After(cutOff)
		}

		for f := range files {
			if must[f] {
				spans[i].least++
			}

			if may[f] {
				spans[i].most++
			}
		}
	}

	return spans
}
