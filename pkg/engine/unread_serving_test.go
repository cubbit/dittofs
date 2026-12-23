package engine_test

import (
	"bytes"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/engine"
	"github.com/cubbit/dittofs/pkg/engine/enginetest"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
)

// rereadEvery is the journal's re-read period of a range it reports unread
// (RFC 28 §3.3).
const rereadEvery = 60 * time.Second

// servingFile is one file of the fixture's share whose bytes the journal
// holds, synced, and the segment holding them.
type servingFile struct {
	id  entity.FileID
	p   []byte
	seg string
}

func writeServing(t *testing.T, f *enginetest.Fixture, name string) servingFile {
	t.Helper()
	_, id := f.File(name)
	p := bytes.Repeat([]byte(name), 4096/len(name))
	if _, err := f.E.Write(t.Context(), f.Share.ID, id, 0, p, engine.WriteOpts{Done: func() {}}); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
	if _, _, err := f.E.Commit(t.Context(), f.Share.ID, id, 0, 0); err != nil {
		t.Fatalf("commit %s: %v", name, err)
	}
	return servingFile{id: id, p: p, seg: f.SegmentHolding(p)}
}

func (s servingFile) read(t *testing.T, f *enginetest.Fixture) error {
	t.Helper()
	got := make([]byte, len(s.p))
	n, err := f.E.Read(t.Context(), f.Share.ID, s.id, 0, got)
	if err == nil && (n != len(s.p) || !bytes.Equal(got, s.p)) {
		return fmt.Errorf("read %d bytes other than the file's", n)
	}
	return err
}

// reraiseWindow is how long after clearing a journal's unread condition keeps
// its first raise time (RFC 8 §11.1).
const reraiseWindow = time.Hour

// unreadCondition is the journal_range_unreadable condition naming segment
// seg, if raised.
func unreadCondition(f *enginetest.Fixture, seg string) (engine.Condition, bool) {
	id, _ := strconv.ParseUint(strings.TrimSuffix(seg, ".seg"), 10, 64)
	for _, st := range f.E.Stats().Journals {
		for _, c := range st.Conditions {
			if c.Name == "journal_range_unreadable" && strings.Contains(c.Detail, fmt.Sprintf("segment %d at ", id)) {
				return c, true
			}
		}
	}
	return engine.Condition{}, false
}

// RFC 8 §15's journal_range_unreadable while serving: a held record whose
// reads fail past the bounded retry raises the condition naming its segment
// and range while the journal's other files serve; it stands until the
// journal's 60 s re-read of the healed device, keeps its first raise time
// when the range fails again within the hour, and clears on an
// acknowledgement. A device that fails 14 min and heals 16 min keeps its
// first raise time; one healed past the hour is raised anew. Seventeen unread
// ranges raise one condition, counting them and listing 16. A read that fails
// once and then reads raises nothing.
func TestRangeUnreadableWhileServing(t *testing.T) {
	// No other wait of the engine's is 60 s, so a 60 s After is the
	// journal's re-read.
	off60 := enginetest.Settings
	off60.ExistenceAge, off60.OffloadRetryMax, off60.RemovalRescan = 2*rereadEvery, 2*rereadEvery, 2*rereadEvery
	t.Run("raised, re-read, raised again and acknowledged", func(t *testing.T) {
		f := enginetest.New(t, enginetest.WithEngineSettings(off60))
		a := writeServing(t, f, "a")
		var other servingFile
		for i := range 16 {
			if other = writeServing(t, f, "other"+strconv.Itoa(i)); other.seg != a.seg {
				break
			}
		}
		if other.seg == a.seg {
			t.Fatalf("no file of 16 landed outside segment %s", a.seg)
		}

		armed := f.Clock.Armed(rereadEvery)
		f.FailReads(a.seg)
		if err := a.read(t, f); err == nil {
			t.Fatalf("a read of a file whose segment fails every read succeeded")
		}
		select {
		case <-armed:
		case <-time.After(5 * time.Second):
			t.Fatalf("the journal armed no %v re-read within 5 s of the failed read", rereadEvery)
		}
		first, ok := unreadCondition(f, a.seg)
		if !ok {
			t.Fatalf("journal_range_unreadable naming segment %s is not raised after its read failed", a.seg)
		}
		if want := ", file " + a.id.String() + ";"; !strings.Contains(first.Detail, want) {
			t.Errorf("journal_range_unreadable detail = %q, want it to name the file with %q", first.Detail, want)
		}
		if err := other.read(t, f); err != nil {
			t.Errorf("a read of a file in another segment = %v, want nil: the journal's other files serve", err)
		}

		f.Clock.Advance(rereadEvery - time.Second)
		if _, ok := unreadCondition(f, a.seg); !ok {
			t.Errorf("journal_range_unreadable cleared %v after the raise with the device still failing", rereadEvery-time.Second)
		}
		if err := a.read(t, f); err == nil {
			t.Errorf("a read with the device still failing succeeded")
		}

		f.HealReads()
		f.Clock.Advance(2 * time.Second)
		eventually(t, "journal_range_unreadable clears once the 60 s re-read reads the healed device", func() bool {
			_, ok := unreadCondition(f, a.seg)
			return !ok
		})
		if err := a.read(t, f); err != nil {
			t.Errorf("a read after the re-read = %v, want nil and the file's bytes", err)
		}

		// The range fails again within the hour of clearing: the condition is
		// raised as of its first raise.
		f.FailReads(a.seg)
		if err := a.read(t, f); err == nil {
			t.Fatalf("a read of a file whose segment fails again succeeded")
		}
		again, ok := unreadCondition(f, a.seg)
		if !ok || !again.Since.Equal(first.Since) {
			t.Errorf("journal_range_unreadable raised again %v since %v, want raised since its first raise %v", ok, again.Since, first.Since)
		}

		// The acknowledgement carries the segment's other records forward, so
		// the device reads again first; nothing reads the unread range before
		// the acknowledgement drops it. The row's acknowledged_extents and
		// corrupt_extents assertions wait until the acknowledged_extents
		// counter exists: only the condition is checked.
		f.HealReads()
		if _, err := f.AcknowledgeUnread(); err != nil {
			t.Fatalf("acknowledge the unread range: %v", err)
		}
		if c, ok := unreadCondition(f, a.seg); ok {
			t.Errorf("journal_range_unreadable %+v stands after the range was acknowledged, want it cleared", c)
		}
		f.Clock.Advance(rereadEvery + time.Second)
		if c, ok := unreadCondition(f, a.seg); ok {
			t.Errorf("journal_range_unreadable %+v raised again %v after the acknowledgement, want nothing", c, rereadEvery+time.Second)
		}
	})

	t.Run("a slow flap keeps its first raise; a heal past the hour does not", func(t *testing.T) {
		f := enginetest.New(t, enginetest.WithEngineSettings(off60))
		a := writeServing(t, f, "a")
		fail := func(what string) engine.Condition {
			t.Helper()
			f.FailReads(a.seg)
			if err := a.read(t, f); err == nil {
				t.Fatalf("%s: a read of a file whose segment fails succeeded", what)
			}
			c, ok := unreadCondition(f, a.seg)
			if !ok {
				t.Fatalf("%s: journal_range_unreadable naming segment %s is not raised after its read failed", what, a.seg)
			}
			return c
		}
		heal := func(what string) {
			t.Helper()
			f.HealReads()
			eventually(t, what, func() bool {
				f.Clock.Advance(time.Second)
				_, ok := unreadCondition(f, a.seg)
				return !ok
			})
		}

		first := fail("the first failure")
		f.Clock.Advance(14 * time.Minute)
		heal("journal_range_unreadable clears once the re-read reads the device healed after 14 min")
		f.Clock.Advance(16 * time.Minute)
		if again := fail("the failure 16 min after healing"); !again.Since.Equal(first.Since) {
			t.Errorf("journal_range_unreadable raised again 16 min after clearing since %v, want since its first raise %v", again.Since, first.Since)
		}

		heal("journal_range_unreadable clears once the re-read reads the healed device")
		f.Clock.Advance(reraiseWindow + time.Minute)
		at := f.Clock.Now()
		if anew := fail("the failure past the hour after healing"); !anew.Since.Equal(at) {
			t.Errorf("journal_range_unreadable raised again %v after clearing since %v, want raised anew at %v", reraiseWindow+time.Minute, anew.Since, at)
		}
		heal("journal_range_unreadable clears before the stop")
	})

	t.Run("seventeen ranges raise one condition", func(t *testing.T) {
		f := enginetest.New(t, enginetest.WithEngineSettings(off60))
		const files = 17
		written := make([]servingFile, files)
		for i := range written {
			name := "f" + strconv.Itoa(i)
			_, id := f.File(name)
			written[i] = servingFile{id: id, p: bytes.Repeat([]byte(name), 4096/len(name))}
			if _, err := f.E.Write(t.Context(), f.Share.ID, id, 0, written[i].p, engine.WriteOpts{Done: func() {}}); err != nil {
				t.Fatalf("write %s: %v", name, err)
			}
			if _, _, err := f.E.Commit(t.Context(), f.Share.ID, id, 0, 0); err != nil {
				t.Fatalf("commit %s: %v", name, err)
			}
		}
		// Every segment fails, so each file's record is left unread.
		names, err := f.Seam.List()
		if err != nil {
			t.Fatalf("list the journal's files: %v", err)
		}
		var segs []string
		for _, name := range names {
			if strings.HasSuffix(name, ".seg") {
				segs = append(segs, name)
			}
		}
		f.FailReads(segs[0], segs[1:]...)
		for _, w := range written {
			if err := w.read(t, f); err == nil {
				t.Fatalf("a read of a file whose segment fails every read succeeded")
			}
		}
		var got []engine.Condition
		for _, st := range f.E.Stats().Journals {
			for _, c := range st.Conditions {
				if c.Name == "journal_range_unreadable" {
					got = append(got, c)
				}
			}
		}
		if len(got) != 1 {
			t.Fatalf("%d journal_range_unreadable conditions for %d unread ranges, want 1", len(got), files)
		}
		if d := got[0].Detail; !strings.HasPrefix(d, "17 unread ranges: ") || !strings.Contains(d, "; 1 more not listed; ") ||
			strings.Count(d, "segment ") != 16 {
			t.Errorf("journal_range_unreadable detail = %q, want it to count 17 ranges, list 16 and give the 1 not listed", d)
		}
		// Healed and re-read, nothing is left unread to refuse the stop's
		// last group commit.
		f.HealReads()
		eventually(t, "journal_range_unreadable clears once the re-read reads the healed device", func() bool {
			f.Clock.Advance(time.Second)
			for _, st := range f.E.Stats().Journals {
				for _, c := range st.Conditions {
					if c.Name == "journal_range_unreadable" {
						return false
					}
				}
			}
			return true
		})
	})

	t.Run("a read that fails once", func(t *testing.T) {
		f := enginetest.New(t, enginetest.WithEngineSettings(off60))
		a := writeServing(t, f, "a")
		f.FailReadOnce(a.seg)
		if err := a.read(t, f); err != nil {
			t.Fatalf("a read whose first attempt failed = %v, want nil: the bounded retry reads it", err)
		}
		f.Clock.Advance(rereadEvery + time.Second)
		for _, st := range f.E.Stats().Journals {
			for _, c := range st.Conditions {
				if c.Name == "journal_range_unreadable" {
					t.Errorf("journal_range_unreadable %+v raised by a read the bounded retry completed", c)
				}
			}
		}
	})
}
