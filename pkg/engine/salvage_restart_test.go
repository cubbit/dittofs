package engine_test

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"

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
		return len(exports()) == 1 && strandedRaised(f)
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
	if strandedRaised(f) {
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

// strandedRaised reports whether Stats raises stranded_export_failed.
func strandedRaised(f *enginetest.Fixture) bool {
	for _, c := range f.E.Stats().Node.Conditions {
		if c.Name == "stranded_export_failed" {
			return true
		}
	}
	return false
}
