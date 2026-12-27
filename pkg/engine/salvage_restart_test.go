package engine_test

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/pkg/engine"
	"github.com/cubbit/dittofs/pkg/engine/enginetest"
	"github.com/cubbit/dittofs/pkg/journal"
)

// Over the real journal on a real directory: a crash after a tag's export is
// complete and before its Forget, with a later export's temporary file left
// behind, loses nothing. The restart strands the tag again, removes the
// temporary file, exports the tag a second time and forgets it, and the
// Forget is durable: the next start finds the tag gone. A tag forgotten
// before a durable export, or one lost across the crash, fails here.
func TestSalvageAfterACrashExportsAgainAndForgets(t *testing.T) {
	f := enginetest.New(t)
	const tag journal.ShareTag = 0xbee // no share record names it
	left := bytes.Repeat([]byte("left behind "), 1024)
	f.LeaveTag(tag, left)
	dir := t.TempDir()
	f.SalvageTo(dir)
	f.FailForget(errors.New("an injected Forget failure"))
	f.Restart()

	exports := func() []string {
		got, err := filepath.Glob(filepath.Join(dir, "*", "tag-*.salvage"))
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	eventually(t, "the tag exported and its Forget failed", func() bool {
		return len(exports()) == 1 && raisedFor(f, tag)
	})
	if got := heldBytes(f, tag); got != int64(len(left)) {
		t.Fatalf("tag %d holds %d bytes once exported and not forgotten, want %d", tag, got, len(left))
	}
	tmp := filepath.Join(filepath.Dir(exports()[0]), ".tmp-cut-short")
	if err := os.WriteFile(tmp, []byte("a later export cut short"), 0o600); err != nil {
		t.Fatal(err)
	}

	f.FailForget(nil)
	f.Crash()
	eventually(t, "the tag forgotten after the restart", func() bool { return heldBytes(f, tag) == 0 })
	if got := exports(); len(got) != 2 {
		t.Errorf("the salvage path holds the exports %v after the restart, want the first and a second", got)
	}
	if _, err := os.Stat(tmp); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the temporary file a crash left: stat %v, want it removed by the first round", err)
	}
	if raisedFor(f, tag) {
		t.Error("stranded_export_failed raised once the tag was forgotten")
	}

	f.Restart()
	if st := f.E.Stats().Journals[f.Dir].Stats; st == nil {
		t.Fatal("no journal open after the restart")
	} else if _, ok := st.Shares[tag]; ok {
		t.Errorf("tag %d is held again after a restart, want its Forget durable", tag)
	}
}

// heldBytes is the bytes tag holds in the fixture's journal.
func heldBytes(f *enginetest.Fixture, tag journal.ShareTag) int64 {
	st := f.E.Stats().Journals[f.Dir].Stats
	if st == nil {
		return 0
	}
	return st.Shares[tag].HeldBytes
}

// Over the real journal: a file recovery rebuilt under two stranded tags,
// as a clone or restore that skipped its re-mint leaves it, fails both tags'
// salvage and forgets neither, since the export of the tag the journal does
// not list the file under would miss the file's bytes and its Forget drop
// them (RFC 1 §3). A tag beside them, in no conflict, is exported alone and
// forgotten at a later try after a failed Forget. A round that exports and
// forgets either conflicted tag, or that holds the tag beside them, fails here.
func TestSalvageForgetsNeitherTagOfAFileUnderTwo(t *testing.T) {
	f := enginetest.New(t)
	const first, second, beside journal.ShareTag = 0xbe2, 0xbe1, 0xbe3 // no share record names any
	const rivalOff = 1 << 20
	id, v := f.LeaveTag(first, bytes.Repeat([]byte("first's "), 1536))
	f.LeaveTag(second, bytes.Repeat([]byte("second's"), 768))
	f.LeaveTag(beside, []byte("in no conflict"))
	dir := t.TempDir()
	f.SalvageTo(dir)
	f.FailForget(errors.New("an injected Forget failure"))
	f.RestartAfter(func() {
		f.LeaveRival(id, v, second, rivalOff, bytes.Repeat([]byte("rival's "), 8192))
	})
	if cs := f.E.Stats().Journals[f.Dir].Stats.TagConflicts; len(cs) != 1 {
		t.Fatalf("the restart rebuilt conflicts %+v, want the planted file under two tags", cs)
	}

	eventually(t, "each tag's first try failed", func() bool {
		return raisedFor(f, first) && raisedFor(f, second) && raisedFor(f, beside)
	})
	// The three failed in one round, so they wait out the same backoff, and a
	// round takes them by tag: beside, the highest, is tried last, so once it
	// is forgotten both of the others were tried again.
	f.FailForget(nil)
	eventually(t, "the tag in no conflict forgotten at a later try", func() bool {
		f.Clock.Advance(engine.SalvageRetry)
		return heldBytes(f, beside) == 0
	})
	if got, err := filepath.Glob(filepath.Join(dir, "*", "tag-*.salvage")); err != nil || len(got) != 1 {
		t.Errorf("the salvage path holds the exports %v (%v), want the tag in no conflict's alone", got, err)
	}
	for _, tag := range []journal.ShareTag{first, second} {
		if got := heldBytes(f, tag); got == 0 {
			t.Errorf("tag %d holds nothing after the rounds, want its bytes kept while its file is under two tags", tag)
		}
	}

	// A new process refuses both again rather than forgetting either.
	f.Restart()
	eventually(t, "both tags' salvage refused again after a restart, or a tag forgotten", func() bool {
		return raisedFor(f, first) && raisedFor(f, second) || heldBytes(f, first) == 0 || heldBytes(f, second) == 0
	})
	for _, tag := range []journal.ShareTag{first, second} {
		if got := heldBytes(f, tag); got == 0 {
			t.Errorf("tag %d holds nothing after a restart's rounds, want it never forgotten", tag)
		}
	}
}

// raisedFor reports whether Stats raises stranded_export_failed naming tag.
func raisedFor(f *enginetest.Fixture, tag journal.ShareTag) bool {
	for _, c := range f.E.Stats().Node.Conditions {
		if c.Name == "stranded_export_failed" && strings.HasSuffix(c.Subject.Name, fmt.Sprintf(" tag %d", tag)) {
			return true
		}
	}
	return false
}

// Over the real journal: a stranded tag whose held range does not read fails
// its export, raising stranded_export_failed with its bytes held and Forget
// never called while the gap stands, and once the reads heal the next try
// exports it and forgets it. An export that skips the unread range, or a
// Forget after a failed export, fails here.
func TestSalvageWaitsForAnUnreadableRange(t *testing.T) {
	f := enginetest.New(t)
	const tag journal.ShareTag = 0xbed // no share record names it
	left := bytes.Repeat([]byte("unread  "), 1024)
	f.LeaveTag(tag, left)
	dir := t.TempDir()
	f.SalvageTo(dir)
	f.FailReadsAfterOpen(f.SegmentHolding(left[:512]))
	f.Restart()

	eventually(t, "the export over the unread range failed, or the tag forgotten", func() bool {
		return raisedFor(f, tag) || heldBytes(f, tag) == 0
	})
	if got := heldBytes(f, tag); got != int64(len(left)) {
		t.Errorf("tag %d holds %d bytes while its range does not read, want %d", tag, got, len(left))
	}
	if got, err := filepath.Glob(filepath.Join(dir, "*", "tag-*.salvage")); err != nil || len(got) != 0 {
		t.Errorf("the salvage path holds the exports %v (%v) while the range does not read, want none", got, err)
	}

	f.HealReads()
	eventually(t, "the tag exported and forgotten once its reads heal", func() bool {
		f.Clock.Advance(engine.SalvageRetry)
		return heldBytes(f, tag) == 0 && !raisedFor(f, tag)
	})
}
