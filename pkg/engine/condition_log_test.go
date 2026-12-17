package engine_test

import (
	"context"
	"log/slog"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/engine"
	"github.com/cubbit/dittofs/pkg/engine/enginetest"
	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/metadatatest"
)

// conditionLines is the lines logs holds of condition name, its raises and its
// clears, in order.
func conditionLines(logs logRecorder, name string) (out []slog.Record) {
	for _, r := range logs.records() {
		if r.Message == name || r.Message == name+" cleared" {
			out = append(out, r)
		}
	}
	return out
}

// checkLine fails t unless r is condition name's raise, at level, or with
// cleared set its clear, at Info, carrying the fields RFC 25 §3.4 names.
func checkLine(t *testing.T, r slog.Record, name string, level slog.Level, cleared bool, subject string, duration time.Duration) {
	t.Helper()
	msg := name
	if cleared {
		msg, level = name+" cleared", slog.LevelInfo
	}
	if r.Message != msg || r.Level != level {
		t.Errorf("line is %q at %v, want %q at %v", r.Message, r.Level, msg, level)
	}
	if got := attr(r, "condition"); got != name {
		t.Errorf("%q: condition = %q, want %q", r.Message, got, name)
	}
	if got := attr(r, "subject"); got != subject {
		t.Errorf("%q: subject = %q, want %q", r.Message, got, subject)
	}
	if got := attr(r, "cause"); got == "" || got == "<nil>" {
		t.Errorf("%q: cause = %q, want the error that raised it", r.Message, got)
	}
	if got := attr(r, "duration"); got != duration.String() {
		t.Errorf("%q: duration = %q, want %v", r.Message, got, duration)
	}
}

// A file failing alone logs existence_commit_failing at Error for its share,
// naming the file, and its clear at Info with how long it stood.
func TestAFailingFilesConditionIsLogged(t *testing.T) {
	c := &conflicting{}
	logs := newLogRecorder()
	u := newUnit(t, onCommit(c.commit), func(d *engine.Deps) { d.Logger = slog.New(logs) })
	f := committedFile(t, u, "a", 4)
	c.on.Store(true)
	u.write(t, f, 0, []byte("over"))
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	_ = u.e.CommitExistence(ctx, u.share.ID, f)
	if !u.e.Failing(u.rec, f) {
		t.Fatal("existence_commit_failing does not name the failing file")
	}
	c.on.Store(false)
	u.clock.Advance(time.Second) // past the backoff
	if err := u.e.CommitExistence(t.Context(), u.share.ID, f); err != nil {
		t.Fatal(err)
	}

	const name = "existence_commit_failing"
	lines := conditionLines(logs, name)
	if len(lines) != 2 {
		t.Fatalf("%d lines of %s, want its raise and its clear", len(lines), name)
	}
	checkLine(t, lines[0], name, slog.LevelError, false, u.share.ID.String(), 0)
	checkLine(t, lines[1], name, 0, true, u.share.ID.String(), time.Second)
	for _, r := range lines {
		if got := attr(r, "file"); got != f.String() {
			t.Errorf("%q: file = %q, want %v", r.Message, got, f)
		}
	}
}

// A failed sync window logs journal_sync_failed once at Error for its
// journal, a later window while it stands logging nothing, and its clear at
// Info an hour after the latest, timed to that hour however late it is read.
func TestAFailedSyncWindowsConditionIsLogged(t *testing.T) {
	logs := newLogRecorder()
	u := newUnit(t, func(d *engine.Deps) { d.Logger = slog.New(logs) })
	settings := enginetest.Settings
	settings.ExistenceAge = 24 * time.Hour // no commit falls due within the jumps
	if err := u.e.Apply(settings); err != nil {
		t.Fatal(err)
	}
	f := u.create(t, "a")
	failCommit := func() {
		t.Helper()
		u.write(t, f, 0, []byte("lost"))
		u.failWindow(f, 0, 4)
		if _, _, err := u.e.Commit(t.Context(), u.share.ID, f, 0, 0); err != nil {
			t.Fatal(err)
		}
	}
	failCommit()
	u.clock.Advance(30 * time.Minute)
	failCommit()
	u.clock.Advance(3 * time.Hour)
	u.e.Stats()
	u.e.Stats() // a second read logs no second clear

	const name = "journal_sync_failed"
	lines := conditionLines(logs, name)
	if len(lines) != 2 {
		t.Fatalf("%d lines of %s, want one raise and one clear", len(lines), name)
	}
	checkLine(t, lines[0], name, slog.LevelError, false, "unit", 0)
	checkLine(t, lines[1], name, 0, true, "unit", 90*time.Minute)
}

// journal_full, raised and cleared again within a minute, logs its first raise
// and that raise's clear alone; the first raise a minute later counts those
// suppressed.
func TestJournalFullsLinesAreLimited(t *testing.T) {
	logs := newLogRecorder()
	u := newUnit(t, func(d *engine.Deps) { d.Logger = slog.New(logs) })
	const flaps = 3
	for range flaps {
		u.e.RaiseFullForTest(u.share.ID)
		u.clock.Advance(time.Second)
		u.e.AcceptedWriteForTest(u.share.ID)
	}

	const name = "journal_full"
	lines := conditionLines(logs, name)
	if len(lines) != 2 {
		t.Fatalf("%d lines of %s after it came and went %d times within a minute, want one raise and its clear", len(lines), name, flaps)
	}
	checkLine(t, lines[0], name, slog.LevelError, false, "unit", 0)
	checkLine(t, lines[1], name, 0, true, "unit", time.Second)
	if got := attr(lines[0], "detail"); !strings.Contains(got, "refused a write") {
		t.Errorf("the raise's detail = %q, want the refusal's figures", got)
	}

	u.clock.Advance(time.Minute)
	u.e.RaiseFullForTest(u.share.ID)
	lines = conditionLines(logs, name)
	if len(lines) != 3 {
		t.Fatalf("%d lines of %s once a minute passed, want a third, the new raise", len(lines), name)
	}
	checkLine(t, lines[2], name, slog.LevelError, false, "unit", 0)
	if got := attr(lines[2], "suppressed"); got != "2" {
		t.Errorf("the raise a minute later: suppressed = %q, want %d", got, flaps-1)
	}
}

// A journal_full that comes back within the minute and stays is logged once
// the minute is up, though no refusal raises it again, and so is its clear.
func TestAJournalFullThatStaysIsLogged(t *testing.T) {
	logs := newLogRecorder()
	u := newUnit(t, func(d *engine.Deps) { d.Logger = slog.New(logs) })
	u.e.RaiseFullForTest(u.share.ID)
	u.e.AcceptedWriteForTest(u.share.ID)
	u.clock.Advance(time.Second)
	u.e.RaiseFullForTest(u.share.ID) // suppressed, and stays

	const name = "journal_full"
	u.clock.Advance(58 * time.Second)
	u.e.Stats()
	if n := len(conditionLines(logs, name)); n != 2 {
		t.Fatalf("%d lines of %s within the minute, want the first raise and its clear", n, name)
	}
	u.clock.Advance(time.Second)
	u.e.Stats()
	u.e.Stats() // a second read logs no second raise
	u.clock.Advance(time.Hour)
	u.e.AcceptedWriteForTest(u.share.ID)

	lines := conditionLines(logs, name)
	if len(lines) != 4 {
		t.Fatalf("%d lines of %s, want the raise that stayed and its clear after the first two", len(lines), name)
	}
	checkLine(t, lines[2], name, slog.LevelError, false, "unit", 59*time.Second)
	if got := attr(lines[2], "suppressed"); got != "" {
		t.Errorf("the late raise: suppressed = %q, want none, as it is the one that waited", got)
	}
	checkLine(t, lines[3], name, 0, true, "unit", time.Hour+59*time.Second)
}

// A journal turned read-only logs journal_read_only once at Error, however
// many writes it refuses, and its clear at Info once its own device's drain
// finds it writable; Stats reports it once, from the journal's own state.
func TestAReadOnlyJournalsConditionIsLogged(t *testing.T) {
	logs := newLogRecorder()
	u := newUnit(t, func(d *engine.Deps) { d.Logger = slog.New(logs) })
	f := u.create(t, "a")
	u.j.ReadOnly(syscall.EIO)
	for range 3 {
		if _, err := u.e.Write(t.Context(), u.share.ID, f, 0, []byte("x"), engine.WriteOpts{Done: func() {}}); err == nil {
			t.Fatal("a write to a read-only journal succeeded")
		}
	}

	const name = "journal_read_only"
	reported := 0
	for _, j := range u.e.Stats().Journals {
		for _, c := range j.Conditions {
			if c.Name == name {
				reported++
			}
		}
	}
	if reported != 1 {
		t.Errorf("Stats reports %s %d times, want once", name, reported)
	}
	u.clock.Advance(time.Minute)
	u.e.NoteWritableForTest("another") // another device's drain clears nothing here
	u.clock.Advance(time.Minute)
	u.e.NoteWritableForTest("unit")
	u.e.NoteWritableForTest("unit") // a later drain logs no second clear

	lines := conditionLines(logs, name)
	if len(lines) != 2 {
		t.Fatalf("%d lines of %s, want its raise and its clear", len(lines), name)
	}
	checkLine(t, lines[0], name, slog.LevelError, false, "unit", 0)
	checkLine(t, lines[1], name, 0, true, "unit", 2*time.Minute)
}

// journal_read_only's line names the device of the share whose write the
// journal refused as read-only, here the second of two, and only that
// device's drain logs its clear.
func TestAReadOnlyRefusalLogsItsDevice(t *testing.T) {
	logs := newLogRecorder()
	spare := enginetest.NewFakeJournal()
	const (
		name  = "journal_read_only"
		first = "spare"
		mine  = "unit" // the unit's journal, on the second device
	)
	u := newUnitWith(t, unitConfig{unstarted: true, deps: []func(*engine.Deps){func(d *engine.Deps) {
		d.Logger = slog.New(logs)
		d.Devices, d.JournalPerDevice = []string{first, mine}, true
		open := d.Open
		d.Open = func(ctx context.Context, dir string, floor journal.Version, expect journal.JournalID, marks []entity.SyncMark) (engine.Journal, error) {
			if dir == first {
				return spare, nil
			}
			return open(ctx, dir, floor, expect, marks)
		}
	}}})
	ids := map[string][16]byte{first: {1}, mine: {2}}
	for dir, id := range ids {
		if err := u.fs.Store.RecordJournal(t.Context(), id, entity.NodeID{1}, entity.JournalDir(dir)); err != nil {
			t.Fatalf("RecordJournal of %s: %v", dir, err)
		}
	}
	if err := metadatatest.PlaceShard(t.Context(), u.fs.Counts, u.fs.Store, u.share.ID, u.share.Shard, ids[mine]); err != nil {
		t.Fatalf("PlaceShard: %v", err)
	}
	if err := u.e.Start(t.Context(), []engine.Share{u.share}); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if err := u.e.Bind(t.Context(), u.share); err != nil {
		t.Fatalf("Bind: %v", err)
	}
	f := u.create(t, "a")
	u.j.ReadOnly(syscall.EIO)
	if _, err := u.e.Write(t.Context(), u.share.ID, f, 0, []byte("x"), engine.WriteOpts{Done: func() {}}); err == nil {
		t.Fatal("a write to a read-only journal succeeded")
	}
	u.clock.Advance(time.Minute)
	u.e.NoteWritableForTest(first) // the first device's drain clears nothing of the second's
	u.e.NoteWritableForTest(mine)

	lines := conditionLines(logs, name)
	if len(lines) != 2 {
		t.Fatalf("%d lines of %s, want its raise and its clear", len(lines), name)
	}
	checkLine(t, lines[0], name, slog.LevelError, false, mine, 0)
	checkLine(t, lines[1], name, 0, true, mine, time.Minute)
}
