package engine

import (
	"cmp"
	"slices"
	"time"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
)

// defaultUploadWorkers is the pass bound, in block targets, an engine takes
// at New: RFC 3's proposed upload_workers.
const defaultUploadWorkers = 128

// failingPasses is the consecutive failed passes after which a file is
// offered in passes of its own (RFC 8 §6.3).
//
// decision: five is fixed, not a setting: it only decides when a file's
// failures are reported, never what is retried, and the backoff already
// spaces the passes. Lowered if a stuck file is found to go unreported for
// longer than the oldest-unoffloaded alert would catch it.
const failingPasses = 5

// journalStats is what offloadDue reads of one journal.
type journalStats struct {
	// Workers is the pass bound in block targets: a pass offers at most
	// Workers block targets of dirty bytes across its files.
	Workers int
	// Pressure is set while the journal is under capacity pressure, which
	// makes every dirty file due.
	Pressure bool
}

// shareView is one share's dirty files as offloadDue reads them, with the
// share's settings it needs.
type shareView struct {
	Share  entity.ShareID
	MaxAge time.Duration // offload.max_age, positive as Bind checks it
	Target int64         // the block target, in bytes: positive, a carver block target
	Files  []dirtyFile
}

// dirtyFile is one file holding dirty bytes.
type dirtyFile struct {
	ID entity.FileID
	// Dirty is the file's staged bytes, the engine's estimate of its dirty
	// bytes (see fileEntry.stagedBytes); zero when unknown, as after a
	// restart or once the file's entry was dropped.
	Dirty int64
	// Oldest is the file's oldest dirty write; the zero time, as the
	// journal's DirtyFiles answers after a rebuild, is older than any
	// maximum age, so the file is due. A caller without the journal's
	// figure gives the file's oldest pending write, never the zero time.
	Oldest   time.Time
	Failures int // consecutive failed passes
}

// passFile is one file of a pass, with its oldest dirty write, which every
// chunk the pass carves from it takes as its age.
type passFile struct {
	ID     entity.FileID
	Oldest time.Time
}

// offloadPass is one pass offloadDue decides: its share's files, oldest
// first, and the bounds handed to the journal's OffloadMany.
type offloadPass struct {
	Share entity.ShareID
	Files []passFile
	Limit int64 // the dirty bytes offered across the files: Workers block targets
	// Widen is the offloaded neighbour bytes offered on each side of a dirty
	// extent, for Carve to re-tile a ref the extent partly replaces.
	//
	// decision: one block target, so any ref a block carries can be re-tiled
	// whole. Narrowed to the carver's Max once the pass reads the namespace's
	// chunking settings and the neighbours' pinned segments are shown to
	// cost the journal room, under capacity pressure first.
	Widen int64
}

// offloadDue decides which dirty files are offered now, and how they are
// grouped into passes. A file is due when its dirty bytes reach the block
// target, when its oldest dirty write reaches the share's maximum age, and
// every file when the journal is under capacity pressure; nothing else, a
// client's request for durability included, makes it due. Each share's due
// files, oldest first, are gathered into passes of at most Workers block
// targets of dirty bytes, a file of unknown size counted as one target; a
// file failing failingPasses times or more in a row has a pass of its own,
// so no block it fails shares another file's bytes. Passes come share after
// share, and within a share a failing file's pass sits where the file was
// met, so pass order is not age order: a caller wanting the oldest first
// orders the passes by their first file's Oldest. It does no I/O and keeps
// no state.
func offloadDue(now time.Time, s journalStats, shares []shareView) []offloadPass {
	var passes []offloadPass

	for _, sh := range shares {
		bound := int64(max(s.Workers, 1)) * sh.Target
		pass := offloadPass{Share: sh.Share, Limit: bound, Widen: sh.Target}

		var due []dirtyFile

		for _, f := range sh.Files {
			if s.Pressure || f.Dirty >= sh.Target || now.Sub(f.Oldest) >= sh.MaxAge {
				due = append(due, f)
			}
		}

		slices.SortStableFunc(due, func(a, b dirtyFile) int { return a.Oldest.Compare(b.Oldest) })

		open := -1 // the index of the pass healthy files are gathered into

		var bytes int64 // its files' dirty bytes

		for _, f := range due {
			pf := passFile{ID: f.ID, Oldest: f.Oldest}
			if f.Failures >= failingPasses {
				alone := pass
				alone.Files = []passFile{pf}
				passes = append(passes, alone)
				continue
			}

			n := cmp.Or(f.Dirty, sh.Target) // an unknown size packs as a whole target
			if open < 0 || bytes+n > bound {
				passes = append(passes, pass)
				open, bytes = len(passes)-1, 0
			}

			passes[open].Files = append(passes[open].Files, pf)
			bytes += n
		}
	}

	return passes
}
