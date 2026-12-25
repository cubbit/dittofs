package engine

import (
	"bytes"
	"cmp"
	"slices"
	"time"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
)

// defaultUploadWorkers is the pass bound, in block targets, an engine takes
// at New: RFC 3's proposed upload_workers, as internal/node/content's
// defaultWorkers is; the node's upload_workers setting replaces this once
// the node hands it in.
const defaultUploadWorkers = 128

// journalStats is what offloadDue and fill read of one journal.
type journalStats struct {
	// Workers is the pass bound in block targets: a pass offers at most
	// Workers block targets of dirty bytes across its files.
	Workers int
	// Pressure is set while the journal is under capacity pressure, which
	// makes every dirty file due.
	Pressure bool
	// Free is the journal's free capacity, the fraction of its maximum
	// footprint neither used nor reserved; 1 for a journal with no maximum.
	Free float64
	// FillLowWater is the fill low-water mark, Settings.FillLowWater.
	FillLowWater float64
}

// readInfo is what fill reads of one read.
type readInfo struct {
	// Scan is the bytes of the sequential scan the read continues, its own
	// included; zero for a read that continues none.
	Scan int64
	// Window is the read-ahead window's cap in bytes, the most the window
	// can be: readahead.max_blocks blocks or readahead.max_bytes, the smaller.
	Window int64
}

// The reasons a fill is declined, as engine_fills_total's reason label names
// them.
const (
	declinedLowWater = "low_water" // the journal's free capacity is below the low-water mark
	declinedScan     = "scan"      // the read is part of a scan longer than the window's cap
	declinedBound    = "bound"     // the share's fills in flight have no room for it
)

// fill decides whether a demanded extent's fetched bytes fill the journal:
// they do unless the journal's free capacity is below the fill low-water
// mark, or the read is part of a sequential scan longer than the read-ahead
// window can be. A declined extent answers the reason. It does no I/O and
// keeps no state. A read that continues no earlier one is no scan, however
// long, so only a later read of a scan is declined as one.
func fill(r readInfo, s journalStats) (fills bool, declined string) {
	switch {
	case s.Free < s.FillLowWater:
		return false, declinedLowWater
	case r.Scan > r.Window:
		return false, declinedScan
	}
	return true, ""
}

// windowCap is the read-ahead window's cap: blocks blocks of blockSize bytes,
// or bytes when that is smaller. The product is never formed past bytes, so
// it cannot overflow.
func windowCap(blocks int, bytes, blockSize int64) int64 {
	if int64(blocks) <= bytes/blockSize {
		return int64(blocks) * blockSize
	}
	return bytes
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
	// restart or once the file's entry was dropped, and below the true
	// figure where the estimate undercounts.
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
// file with a failed pass, one backing off, has a pass of its own, so no
// block it fails shares another file's bytes. Passes come share after
// share; within a share they come in order of their first file's Oldest, a
// failing file's pass appended when the file is met, so only across shares
// is pass order not age order: a caller wanting the oldest first orders the
// passes by their first file's Oldest. It does no I/O and keeps no state.
func offloadDue(now time.Time, s journalStats, shares []shareView) []offloadPass {
	var passes []offloadPass

	for _, sh := range shares {
		bound := int64(max(s.Workers, 1)) * sh.Target
		pass := offloadPass{Share: sh.Share, Limit: bound, Widen: sh.Target}

		due := make([]dirtyFile, 0, len(sh.Files))

		for _, f := range sh.Files {
			if s.Pressure || f.Dirty >= sh.Target || now.Sub(f.Oldest) >= sh.MaxAge {
				due = append(due, f)
			}
		}

		slices.SortFunc(due, func(a, b dirtyFile) int {
			return cmp.Or(a.Oldest.Compare(b.Oldest), bytes.Compare(a.ID[:], b.ID[:]))
		})

		open := -1 // the index of the pass healthy files are gathered into

		var filled int64 // its files' dirty bytes

		for _, f := range due {
			pf := passFile{ID: f.ID, Oldest: f.Oldest}
			if f.Failures > 0 {
				alone := pass
				alone.Files = []passFile{pf}
				passes = append(passes, alone)
				continue
			}

			n := cmp.Or(f.Dirty, sh.Target) // an unknown size packs as a whole target
			if open < 0 || filled+n > bound {
				passes = append(passes, pass)
				open, filled = len(passes)-1, 0
			}

			passes[open].Files = append(passes[open].Files, pf)
			filled += n
		}
	}

	return passes
}
