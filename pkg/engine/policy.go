package engine

import (
	"bytes"
	"cmp"
	"iter"
	"maps"
	"slices"
	"time"

	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
)

// defaultUploadWorkers is the pass bound, in block targets, an engine takes
// at New: RFC 3's proposed upload_workers, as internal/node/content's
// defaultWorkers is; the node's upload_workers setting replaces this once
// the node hands it in.
const defaultUploadWorkers = 128

// journalStats is what offloadDue, fill, evict and repackDue read of one
// journal.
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

	// MaxBytes, UsedBytes and UnreclaimedBytes are the journal's Stats
	// figures of the same names; MaxBytes is zero for a journal with no
	// maximum.
	MaxBytes, UsedBytes, UnreclaimedBytes int64
	// SegmentCap is the journal's segment cap in bytes, journal.SegmentCapOf
	// of the settings the journal was opened with: it allocates whole
	// segments of it. Always set when MaxBytes is: a zero cap reads a full
	// journal as short of capacity.
	SegmentCap int64
	// RepackThreshold is Settings.RepackThreshold.
	RepackThreshold float64

	// Segments is one inspection's per-segment accounting, every share's
	// bytes counted.
	Segments []journal.SegmentInfo
	// Entries yields the same inspection's index entries of the files in
	// eviction's scope, by file: every file for the journal's own capacity,
	// a share's files for its limit, so no other share's bytes are released
	// for it. The caller leaves out a file it may not release now, one under
	// two tags or of a namespace whose destroy notice it cannot read, so its
	// bytes never count toward the need and no round picks them again. It
	// is read once, a file at a time, so the caller holds no second copy of
	// the index; each file is consistent on its own, not the index as a
	// whole, and Release refuses a file that changed since. Nil yields
	// nothing.
	Entries iter.Seq2[journal.FileID, []journal.IndexEntry]
	// Stranded is the journal's stranded tags, from the engine's own list, whose
	// bytes are never released.
	Stranded []journal.ShareTag
}

// readInfo is what fill reads of one read.
type readInfo struct {
	// Scan is the bytes of the sequential scan the read continues, its own
	// included; zero for a read that continues none.
	Scan int64
	// Window is the share's read-ahead cap in bytes: readahead.max_blocks
	// blocks or readahead.max_bytes, the smaller. The window never passes it,
	// and stops short of it at maxWindowBlocks.
	Window int64
}

// The reasons a fill is declined, as engine_fills_total's reason label names
// them.
const (
	declinedLowWater = "low_water" // the journal's free capacity is below the low-water mark
	declinedScan     = "scan"      // the read is part of a scan longer than the read-ahead cap
	declinedBound    = "bound"     // the share's fills in flight have no room for it
)

// fill decides whether a demanded extent's fetched bytes fill the journal:
// they do unless the journal's free capacity is below the fill low-water
// mark, or the read is part of a sequential scan longer than the read-ahead
// cap. A declined extent answers the reason. It does no I/O and
// keeps no state. A scan's first read is never declined as a scan, however
// long.
func fill(r readInfo, s journalStats) (fills bool, declined string) {
	switch {
	case s.Free < s.FillLowWater:
		return false, declinedLowWater
	case r.Scan > r.Window:
		return false, declinedScan
	}
	return true, ""
}

// windowCap is the share's read-ahead cap: blocks blocks of blockSize bytes,
// or bytes when that is smaller. The product is never formed past bytes, so
// it cannot overflow.
func windowCap(blocks int, bytes, blockSize int64) int64 {
	if int64(blocks) <= bytes/blockSize {
		return int64(blocks) * blockSize
	}
	return bytes
}

// blockTarget is the block target of every share, in bytes: a file holding as
// many dirty bytes is offered without waiting for its age.
//
// ponytail: the engine does not read a share's own block target, so where its
// store cuts blocks of 64 MiB a file is offered long before it fills one, and
// where it cuts blocks of 1 MiB a file with a block ready waits for the age
// tick. Read the store's target once offload passes run, for this test, the
// pass's Widen and its bound together.
const blockTarget = 4 << 20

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

// evictUnit is one Release evict decides: whole index entries of one file,
// offloaded and held in one segment, in offset order, with the tag of the
// share whose handle releases them.
type evictUnit struct {
	segment journal.SegmentID
	file    journal.FileID
	tag     journal.ShareTag
	extents []journal.Extent
}

// evictable reports whether a segment may be evicted from: a sealed or failed
// one, since releasing from an active segment frees nothing until a repack
// seals it, and never a damaged, retired or suspect one.
func evictable(seg journal.SegmentInfo) bool {
	return (seg.Sealed || seg.Failed) && !seg.Damaged && !seg.Retired && !seg.Suspect
}

// evict decides which offloaded extents are released so that need bytes are
// freed: only held entries with the offloaded bit set, of evictable segments,
// of a tag not stranded, each entry whole. It takes whole segments, ranked by
// the fraction of their allocation still held after eviction (dirty, retained
// and out-of-scope bytes), lowest first so the repack that follows copies
// least, then by ID, oldest first, until the bytes released reach need; a
// need of zero or less releases nothing. For an occupancy refusal the
// caller computes need from UsedBytes less UnreclaimedBytes less the
// target, so bytes already released and awaiting repack count as freed,
// since Release frees nothing itself. It does no I/O of its own and keeps no
// state; now is unread, an extent's age being its segment's place in the
// append order.
//
// ponytail: eviction by age is first in, first out, with a miss as the second
// chance: a read-only working set is evicted and filled again once per
// journal turnover, and a repack makes the old content it copies look new.
// Keep an in-memory access stamp per segment, updated on hits and never
// persisted, when refetches of a read-mostly hot set show in remote traffic.
//
// ponytail: segment order is the age of a segment's oldest byte, and only
// roughly: a segment's ID is drawn when its spare is made or recycled, not
// when a stream takes it, and a slow stream's open segment holds new bytes
// under a low ID; the per-segment offloaded bytes come from walking the
// whole index once per round. Keep a per-segment last-append time in memory
// when repack bytes per byte freed pass 5.7, and have the journal serve each
// segment's offloaded bytes when the walk shows in a profile.
//
// ponytail: a unit has no size bound, while Release is all-or-nothing and on
// a full journal draws one headroom record per piece, so a file of many small
// writes in one segment can pass the headroom and be refused every round. The
// caller splits a unit between its extents to the headroom it has; bound
// units here if a second caller needs the same split.
//
// decision: the offloaded bit is trusted while bucket-setting drift goes
// undetected, so a drift that lost a committed body loses the held copy too.
// Withdrawn once a recheck of the remote copy runs before a release.
func evict(_ time.Time, s journalStats, need int64) []evictUnit {
	if need <= 0 || s.Entries == nil {
		return nil
	}

	type candidate struct {
		info     journal.SegmentInfo
		released int64
		units    map[journal.FileID]*evictUnit
	}

	cands := map[journal.SegmentID]*candidate{}
	for _, seg := range s.Segments {
		if evictable(seg) {
			cands[seg.ID] = &candidate{info: seg, units: map[journal.FileID]*evictUnit{}}
		}
	}

	for f, es := range s.Entries {
		for _, e := range es {
			c := cands[e.Location.Segment]
			if c == nil || e.Kind != journal.EntryHeld || !e.Offloaded || slices.Contains(s.Stranded, e.Tag) {
				continue
			}
			u := c.units[f]
			if u == nil {
				// decision: the unit takes the tag of the file's first
				// entry, as the index keeps one owner tag per file; a file
				// under two tags is the caller's to leave out, and Release
				// refuses one that reaches it. Check every entry's tag if a
				// caller ever passes such a file.
				u = &evictUnit{segment: c.info.ID, file: f, tag: e.Tag}
				c.units[f] = u
			}
			u.extents = append(u.extents, e.Extent)
			c.released += e.Extent.Len
		}
	}

	ranked := make([]*candidate, 0, len(cands))
	for _, c := range cands {
		if c.released > 0 {
			ranked = append(ranked, c)
		}
	}

	liveAfter := func(c *candidate) float64 {
		if c.info.Allocated <= 0 {
			return 0
		}
		return float64(c.info.HeldBytes+c.info.RetainedBytes-c.released) / float64(c.info.Allocated)
	}
	slices.SortFunc(ranked, func(a, b *candidate) int {
		return cmp.Or(cmp.Compare(liveAfter(a), liveAfter(b)), cmp.Compare(a.info.ID, b.info.ID))
	})

	var (
		units    []evictUnit
		released int64
	)
	for _, c := range ranked {
		if released >= need {
			break
		}
		files := slices.SortedFunc(maps.Keys(c.units), func(a, b journal.FileID) int {
			x, y := a.Bytes(), b.Bytes()
			return bytes.Compare(x[:], y[:])
		})
		for _, f := range files {
			u := c.units[f]
			slices.SortFunc(u.extents, func(a, b journal.Extent) int { return cmp.Compare(a.Off, b.Off) })
			units = append(units, *u)
		}
		released += c.released
	}

	return units
}

// repackDue reports whether the journal asks for a repack: its unreclaimed
// bytes reach RepackThreshold of its maximum, or it is at capacity, whatever
// is unreclaimed. At capacity is the journal's own refusal of a segment: one
// more SegmentCap would pass the maximum, so a maximum that is no multiple of
// the cap is reached short of it. Spares the pool has made count in
// UsedBytes, so a journal with spares ready may be due early, which only
// repacks sooner.
//
// decision: a journal with no maximum is never due, since a threshold of no
// capacity names no figure; it repacks only when a write is refused. Settle
// a figure for it when an unbounded journal's unreclaimed bytes are seen
// filling its device.
func repackDue(s journalStats) bool {
	if s.MaxBytes <= 0 {
		return false
	}
	// UsedBytes+SegmentCap > MaxBytes, the journal headroom's at-limit check,
	// moved so it cannot overflow: MaxBytes is positive here.
	full := s.UsedBytes > s.MaxBytes-s.SegmentCap
	return full || float64(s.UnreclaimedBytes) >= s.RepackThreshold*float64(s.MaxBytes)
}
