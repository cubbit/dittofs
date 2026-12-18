package journal

import (
	"slices"
	"time"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/datapath"
)

// Stats returns the journal's statistics: journal-wide, with a per-share
// breakdown. It is served from counters the journal maintains: it walks
// neither the placement index nor the segment set, blocks no write, and is
// safe to call concurrently with every other operation. After Close it
// returns the zero Stats, since it has no error to return.
//
// decision: fields whose source belongs to a later step (the offload and
// release counters) read zero. A zero reads as nothing offered until the
// sources land; PinnedSegments is served from the pin book the offers keep.
// The open's own figures — Recovery, RejectedSegments, TornTails,
// ScanResyncs — the open serves as it counted them, for the running journal
// raises none past its open. UnreclaimedBytes is served, from the set's
// record bytes and overhead and the index's held and retained bytes, clamped
// at zero and off by at most one operation in flight.
func (j *Journal) Stats() Stats {
	// closed is read first: a Close racing this call leaves the core's
	// statistics readable, or this returns the zero Stats, and never both
	// halves.
	if j.closed.Load() || j.core == nil {
		return Stats{}
	}
	s := statsFrom(j.core.Stats())
	// The open's own figures ride beside the core's: the recovery counted
	// them before any layer served, and the running journal raises nothing
	// more into them — save the reconcile's debt, which the running
	// journal's own steps move: a kept piece holds it, a headroom refusal
	// keeps it, and the settling record clears it, each after the open
	// served its figures.
	r := j.opened.reporting
	s.Recovery = RecoveryStats{CatalogSegments: r.CatalogSegments, ScannedSegments: r.ScannedSegments, Duration: j.opened.took,
		Ranges: slices.Clone(r.Ranges), Owed: j.core.ReconcileOwed(),
		Counted: j.core.ReconcileCounted(), OwedReason: j.core.WhyOwed(),
		Unaccounted: r.Unaccounted, UnnamedDebt: r.UnnamedDebt}
	s.RejectedSegments += r.RejectedSegments
	s.Counters.TornTails += uint64(r.TornTails)
	s.Counters.ScanResyncs += uint64(r.ScanResyncs)
	s.Counters.SyncReappendedBytes += uint64(r.ReappendedBytes)
	// The streams' marks, copied per call as every map of the answer is: one
	// entry per stream, read from the figure the durability layer keeps, and
	// never a walk of the placements each one names.
	if marks := j.core.Durability().MarksView(); len(marks) > 0 {
		s.SyncMarks = make(map[uint32]SyncMark, len(marks))
		for _, m := range marks {
			s.SyncMarks[m.Stream] = m
		}
	}
	return s
}

// LossGeneration returns the journal's loss generation without building the
// rest of Stats: the engine's write verifier samples it on every write and
// commit. After Close it returns zero, as Stats returns its zero Stats.
func (j *Journal) LossGeneration() uint64 {
	if j.closed.Load() || j.core == nil {
		return 0
	}
	return j.core.LossGeneration()
}

// SparesReady reports whether the journal's spare pool has reached every
// target at least once since it started. It stays true afterwards, so a
// caller gating startup on it does not see a later take as unready. After
// Close it returns false.
func (j *Journal) SparesReady() bool {
	if j.closed.Load() || j.core == nil {
		return false
	}
	return j.core.SparesReady()
}

// Losses returns the journal's published loss events, oldest first, and is
// the read that takes them away: the drain or poll that consumes them marks
// them served, so an in-process reopen of the journal publishes again the
// losses no genuine read reached — the losses found at open its ring
// re-places, RFC 1 section 3.8's stance inside one process — except that a
// read after a gap of overwritten events can leave an earlier read's
// events to be reported again.
// Stats reports the same events as a figure and marks nothing served, for
// its callers — the metrics export, an engine's startup reads — are not the
// reader the losses belong to. After Close it answers nil, as Stats answers
// its zero Stats.
func (j *Journal) Losses() []LossEvent {
	if j.closed.Load() || j.core == nil {
		return nil
	}
	return j.core.Durability().Losses()
}

// statsFrom converts the core's statistics to the public shape. Maps and
// slices are copied or handed over from the core's fresh snapshot, so the
// result is the caller's.
func statsFrom(c datapath.Stats) Stats {
	s := Stats{
		MaxBytes: c.MaxBytes, UsedBytes: c.UsedBytes, ReservedBytes: c.ReservedBytes,
		HeldBytes: c.HeldBytes, DirtyBytes: c.DirtyBytes, OldestDirty: c.OldestDirty,
		Files: c.Files, ExtentCount: c.ExtentCount, DropRanges: c.DropRanges,
		Segments: c.Segments, Sealed: c.Sealed, Spares: c.Spares, AllSpares: c.AllSpares, SparesReady: c.SparesReady, SparesError: c.SparesError, HeadroomSparesShort: c.HeadroomSparesShort, UnreclaimedBytes: c.UnreclaimedBytes,
		SparesTarget: c.SparesTarget, HeadroomSparesTarget: c.HeadroomSparesTarget, ReconcileSparesTarget: c.ReconcileSparesTarget,
		HeadroomBytes: c.HeadroomBytes, RepackReserveBytes: c.RepackReserveBytes, ReconcileSpares: c.ReconcileSpares,
		UnreclaimedEndedBytes: c.UnreclaimedEndedBytes,
		PinnedSegments:        c.PinnedSegments, OpenDescriptors: c.OpenDescriptors, DescriptorLimit: c.DescriptorLimit,
		DamagedSegments: c.DamagedSegments, SuspectSegments: c.SuspectSegments,
		SyncDuration: Histogram{
			Bounds: c.SyncDuration.Bounds, Counts: c.SyncDuration.Counts, Sum: c.SyncDuration.Sum,
		},
		RemovalMarkers: c.RemovalMarkers, VersionLimit: c.VersionLimit, VersionsLeft: c.VersionsLeft,
		NextVersion: c.NextVersion, ExtentLimit: c.ExtentLimit,
		Counters:       Counters(c.Counters),
		Losses:         c.Losses,
		LossGeneration: c.LossGeneration,
		ReadOnly:       c.ReadOnly,
	}
	if c.LastSyncError != nil {
		s.LastSyncError = &SyncFailure{Err: c.LastSyncError.Err, At: c.LastSyncError.At}
	}
	for _, t := range c.TagConflicts {
		s.TagConflicts = append(s.TagConflicts, TagConflict{File: t.File, Tags: t.Tags})
	}
	s.Shares = c.Shares
	return s
}

// Stats is the journal's statistics. It is not a consistent snapshot of the
// journal. It guarantees only these inequalities, each kept by the order in
// which the counters are updated:
//
//   - DirtyBytes <= HeldBytes;
//   - UsedBytes >= the storage the segments allocate;
//   - ReservedBytes >= 0.
//
// Any other relation between two fields may be momentarily off by one
// in-flight operation.
//
// Each field's comment names its kind: a gauge is a level that rises and
// falls, a counter only rises and restarts at zero on open, a histogram is a
// distribution, and a value is reported as it is rather than charted.
//
// Every map and slice in a Stats belongs to the caller: Stats returns copies
// and never keeps them.
//
// SuspectSegments is served from the unread set's maintained count of
// segments holding a record no read returned.
type Stats struct {
	// MaxBytes is the configured capacity. Kind: gauge.
	MaxBytes int64

	// UsedBytes is the local storage allocated: the segments, each at its
	// accounted size. Clean held bytes, dirty bytes and unreclaimed bytes all
	// count here. Kind: gauge.
	UsedBytes int64

	// ReservedBytes is the record bytes reserved by in-flight writes inside
	// allocated segments, not yet written. Kind: gauge.
	ReservedBytes int64

	// HeldBytes is the sum of held extent lengths. Kind: gauge.
	HeldBytes int64

	// DirtyBytes is the held bytes whose offloaded bit is unset. Kind: gauge.
	DirtyBytes int64

	// OldestDirty is when the oldest held extent whose offloaded bit is unset
	// was written: the age of the upload backlog. Zero when nothing is dirty;
	// a rebuilt dirty file's missing write time counts at the journal's open
	// time. Kind: value.
	OldestDirty time.Time

	// Files is the number of files with at least one held extent. Kind: gauge.
	Files int

	// ExtentCount is the number of placement index entries: held extents,
	// retained extents and removal markers. Kind: gauge.
	ExtentCount int64

	// DropRanges is the number of ranges the removal-drop test keeps per file
	// and segment. Kind: gauge.
	DropRanges int

	// Segments is the number of segments in total, and Sealed the number of
	// them sealed. Both are gauges.
	Segments, Sealed int

	// Spares is the number of content spare segments the pool holds, made or
	// recycled and taken by no stream yet, each counted in UsedBytes at the
	// segment cap. The headroom, repack reserve and reconcile spares are not
	// counted here. Kind: gauge.
	Spares int

	// AllSpares is the number of spare segments the ledger holds in every
	// class — content, headroom, repack reserve and reconcile — ready or held
	// for an open hold, each in UsedBytes at the segment cap. It counts every
	// spare file the journal's directory holds, where Spares counts only the
	// content class. Kind: gauge.
	AllSpares int

	// SparesTarget is the number of content spare segments the pool is
	// configured to keep ready. Kind: gauge.
	SparesTarget int

	// SparesReady reports whether the pool has reached every target at least
	// once since the journal opened, or stopped short of them for good: a make
	// a full device or the journal's maximum refused, or a journal that is
	// read-only, which makes no more spares until it is reopened. It stays
	// true afterwards, so it answers the startup gate, not the pool's level
	// now: a caller that needs the pool at its goal now reads Spares and the
	// other class gauges. Kind: value.
	SparesReady bool

	// SparesError is the error of the most recent failed spare make, nil once
	// a make has succeeded. While SparesReady is false it names why the pool
	// cannot reach its targets, which the engine raises as
	// journal_spares_unready. Kind: value.
	SparesError error

	// HeadroomSparesShort is how many of the headroom spares an open's
	// re-appends borrowed are still to be made again: the open took one when
	// the directory held no repack reserve spare, and the refill, or a
	// retirement's recycle, makes it again. Zero once every one is made, and
	// zero for an open that borrowed none, whatever the headroom holds later;
	// on a full device it stays above zero until a retirement frees the
	// space. Kind: gauge.
	HeadroomSparesShort int

	// HeadroomSparesTarget is the number of headroom spare segments the pool
	// is configured to keep ready. Kind: gauge.
	HeadroomSparesTarget int

	// UnreclaimedBytes is the storage in segments not yet unlinked that backs
	// no held or retained extent and no live record: what repack can recover.
	// It is the sum of the shares' figures, and a share's own is the bytes of
	// its records in those segments less its held and retained payload and its
	// records' non-payload bytes, never below zero. A release raises it by
	// the bytes released, and a journal of clean held content reads zero. It
	// leaves out segment headers, trailers and footers, and a dead record's
	// header and padding count as backed until its segment is unlinked.
	// Kind: gauge.
	UnreclaimedBytes int64

	// UnreclaimedEndedBytes is the part of UnreclaimedBytes in segments that
	// take no further append: sealed ones, and ones a failed sync or append
	// ended, whether or not their window has resolved; a segment a running
	// repack has selected counts until it is retired. It is served from
	// figures maintained at the events that move them — the set's counts of
	// the segments' accounted bytes at each state change, less the live
	// bytes the index still backs in them — with the pair off by at most
	// one operation in flight, clamped so the bias never answers below
	// zero. Kind: gauge.
	UnreclaimedEndedBytes int64

	// HeadroomBytes is the headroom's unused reservation for records without
	// bytes: the records the admission may still draw at the limit, without
	// the open reserve, at the 224-byte charge each record draws. It names no
	// allocated storage: the headroom's spare segments are counted in
	// UsedBytes with every other segment. RepackReserveBytes is the
	// repack reserve's ready spares at the segment cap, as allocated now.
	// Both are gauges.
	HeadroomBytes, RepackReserveBytes int64

	// ReconcileSpares is the reconcile spare class's ready spares: the one
	// spare only an open's reconcile record takes, its replacement made as
	// soon as it is taken, accounted to the journal like the pool's other
	// classes and not counted in Spares. Zero where a full device left
	// none made, since an open then falls back to a headroom spare.
	//
	// decision: the field is served though the RFC's stats table names no
	// reconcile gauge, because the spare's accounting says the journal
	// holds it and its fallback (a headroom borrow the gauge
	// HeadroomSparesShort counts once served without) is a figure an
	// operator needs beside it. Withdrawn the day the table's owner rules
	// it out or amends it in.
	// Kind: gauge.
	ReconcileSpares int

	// ReconcileSparesTarget is the number of reconcile spare segments the
	// pool is configured to keep ready. Kind: gauge.
	ReconcileSparesTarget int

	// PinnedSegments is the number of segments held by running offers. Kind:
	// gauge.
	PinnedSegments int

	// OpenDescriptors is the number of open segment descriptors, and
	// DescriptorLimit the bound they are held under. Both are gauges.
	OpenDescriptors, DescriptorLimit int

	// DamagedSegments is the number of segments holding records that do not
	// verify. Kind: gauge.
	DamagedSegments int

	// SyncMarks holds, per append stream, the mark of the last Sync that
	// named a file of it: its synced-through offset, and the end and sequence
	// number of the record it covered. Until the stream's next such Sync after
	// an open it is what that open recovered of it, a copy the open
	// re-appended counted at where that copy verifies now. It only rises: a
	// failed sync raises nothing, nor does a sync no caller named a file for,
	// and a Sync's mark replaces the entry only when the stream's own order
	// puts it later (see the durability layer's figure). Kind: value.
	SyncMarks map[uint32]SyncMark

	// LastSyncError is the most recent sync failure; nil when no sync has
	// failed since open. Kind: value.
	LastSyncError *SyncFailure

	// SyncDuration is the time per sync. Kind: histogram.
	SyncDuration Histogram

	// RemovalMarkers is the number of removal markers not yet settled. Kind:
	// gauge.
	RemovalMarkers int

	// VersionLimit is the version limit, VersionsLeft how many versions remain
	// below it, and NextVersion the next version the counter issues. Kinds:
	// value, gauge, value.
	VersionLimit Version
	VersionsLeft uint64
	NextVersion  Version

	// ExtentLimit is the configured index entry bound. Kind: gauge.
	ExtentLimit int64

	// Counters are the cumulative counts since open. Kind: counters.
	Counters Counters

	// RejectedSegments is the number of segments not attached at open. Kind:
	// gauge.
	RejectedSegments int

	// SuspectSegments is the number of segments holding a record no read could
	// read. Kind: gauge.
	SuspectSegments int

	// Recovery is how the last open rebuilt the journal. Kind: value.
	Recovery RecoveryStats

	// Losses are the most recent loss events, oldest first. The journal keeps
	// a bounded number of them; a poller that sees a gap in their sequence
	// numbers knows how many it missed. Kind: value.
	Losses []LossEvent

	// LossGeneration is raised on every loss of content not yet offloaded and
	// every failed sync window. It is never lower than any value this process
	// has exposed for this journal directory. Kind: value.
	LossGeneration uint64

	// TagConflicts are the files recovery rebuilt under two tags. Every call on
	// such a file is refused until one of the tags is forgotten. Kind: value.
	TagConflicts []TagConflict

	// Shares holds, for every tag that holds a record, attached or not, that
	// share's statistics. Kind: per share.
	Shares map[ShareTag]ShareStats

	// ReadOnly is whether the journal refuses writes, and why. Kind: value.
	ReadOnly ReadOnlyState
}

// ShareStats is one share's statistics. Every field is a gauge.
//
// decision: ShareStats aliases datapath's type so Stats hands the core's
// per-share map over without allocating a second one to translate it;
// datapath owns the public field shape, and its stats tests pin every field.
type ShareStats = datapath.ShareStats

// Counters are the journal's cumulative counts since open. Every field is a
// counter: it only rises, and restarts at zero on open. Each answers something
// only the journal knows.
type Counters struct {
	// WrittenBytes is the client bytes accepted by WriteAt.
	WrittenBytes uint64

	// FilledBytes is the remote bytes placed by Fill.
	FilledBytes uint64

	// FillRefused is the number of fills refused as older than the file.
	FillRefused uint64

	// OfferedBytes is the bytes offered at offload, and MarkedBytes the bytes
	// marked offloaded.
	OfferedBytes, MarkedBytes uint64

	// ReleasedBytes is the bytes released, and FreedBytes the storage actually
	// returned by retiring segments: to the filesystem by an unlink, or to the
	// spare pool by a recycle.
	ReleasedBytes, FreedBytes uint64

	// RepackedBytes is the bytes moved by repack.
	RepackedBytes uint64

	// ReservationRefused is the number of writes refused at capacity.
	ReservationRefused uint64

	// Syncs is the number of syncs issued, and SyncFailures the number failed.
	Syncs, SyncFailures uint64

	// SyncReappendedBytes is the bytes re-appended to a new segment after a
	// failed sync.
	SyncReappendedBytes uint64

	// HeadroomDraws is the number of records without bytes appended from the
	// reserved headroom while the journal was at its limit.
	HeadroomDraws uint64

	// CorruptExtentsDataLoss is the number of extents dropped as corrupt with
	// their offloaded bit unset, and CorruptExtentsRepairable the number with
	// it set.
	CorruptExtentsDataLoss, CorruptExtentsRepairable uint64

	// AcknowledgedExtentsDataLoss is the number of pieces of unread records
	// an operator's acknowledgement dropped with their offloaded bit unset,
	// and AcknowledgedExtentsRepairable the number with it set: each counted
	// once its loss record is appended or deferred, and never the placement
	// or superseded drops that carry the loss to other pieces.
	AcknowledgedExtentsDataLoss, AcknowledgedExtentsRepairable uint64

	// StaleExtents is the number of extents dropped as older than offloaded
	// content.
	StaleExtents uint64

	// SupersededExtents is the number of extents dropped as older than
	// metadata.
	SupersededExtents uint64

	// TornTails is the number of torn tails truncated at open.
	TornTails uint64

	// ScanResyncs is the number of scans that found a record by
	// resynchronising past a bad one.
	ScanResyncs uint64

	// IndexRefusals is the number of calls refused at the index entry
	// bound: content writes and reservations, and releases, deallocates
	// and clone targets that split a held extent.
	IndexRefusals uint64

	// SegmentReopens is the number of reads that had to reopen a closed
	// segment.
	SegmentReopens uint64

	// SpareRefusals is the number of rolls refused at once because no spare
	// was ready.
	SpareRefusals uint64

	// DoubleRetires is the number of retires that subtracted nothing from the
	// accounted footprint.
	DoubleRetires uint64

	// UnlinkFailures is the number of unlink attempts of a retiring segment
	// that failed, one per retry pass while the failure lasts; the segment's
	// bytes stay counted until an attempt succeeds.
	UnlinkFailures uint64

	// The descriptor counters of RFC 1 §7.4, by the kind of open: opens made
	// past the bound because no descriptor under it could be closed, and
	// opens the system refused.
	DescriptorOverrunsRead, DescriptorOverrunsWrite         uint64
	DescriptorOpenFailuresRead, DescriptorOpenFailuresWrite uint64
}

// Histogram is a distribution of durations over fixed buckets.
//
// decision: Bounds, Counts and Sum are what a metrics exporter needs to
// publish the distribution, and nothing more is kept.
type Histogram struct {
	// Bounds are the buckets' upper bounds, ascending.
	Bounds []time.Duration

	// Counts holds one more entry than Bounds: Counts[i] is the number of
	// samples at or below Bounds[i] and above the bound before it, and the
	// last entry the number above every bound.
	Counts []uint64

	// Sum is the total of every sample.
	Sum time.Duration
}

// RecoveryStats is how an open rebuilt the journal.
type RecoveryStats struct {
	// CatalogSegments is the number of segments read by their catalog, and
	// ScannedSegments the number read by scan.
	CatalogSegments, ScannedSegments int

	// Duration is how long the rebuild took.
	Duration time.Duration

	// Ranges holds the ranges this open counted: each a byte range that
	// names no record — corruption a seal, a successor, a sync or a mark
	// proved whole, whose catalog does not verify — counted once: the loss
	// generation rose for it and its segment is reported damaged. A range a
	// later open finds again with exactly the same bounds enters no more.
	Ranges []NamedRange

	// Owed says the metadata reconcile is owed: an unsettled reconcile
	// record on disk, this open's own or an earlier one's, or the running
	// journal's own steps keeping it. It stands until the settling record
	// is durable. Nothing gates serves on it in this package; the engine
	// refuses the shares of a journal whose debt is unnamed, or whose
	// start-time settle did not finish, until it runs the reconcile at
	// start (RFC 8 section 2.5).
	Owed bool

	// Unaccounted says this open's recovery leaves something the metadata
	// reconcile must judge: a corrupt record whose effect its replacement
	// loss does not carry — a removal, a loss, a clone, a hold — or bytes
	// no verifying header covers.
	Unaccounted bool

	// UnnamedDebt says the open's recovery leaves something the metadata
	// reconcile must judge: this open's unaccounted findings, or a debt an
	// earlier open left that no per-range reconciled record follows. The
	// engine reads it with Owed to decide whether the journal's own
	// Reconciled can settle the debt before the shares are served. A debt
	// of lost writes alone, whose headers name their extents, is named:
	// the journal's own Reconciled settles it.
	UnnamedDebt bool

	// Counted says every range the debt covers is counted: each has its
	// per-range `reconciled` record on disk, so the debt is cleared by a
	// settle alone. False while any range the open counted has no record
	// of its own.
	Counted bool

	// OwedReason names why an owed reconcile is owed, OwedReasonNone when
	// it owes nothing: a snapshot hold keeps a reconcile-retained piece
	// (OwedReasonHold); an ending that appended no record, such as an
	// offload reported below half the headroom, leaves the piece to no
	// record a later one could outrank (OwedReasonEnding); a settling step
	// the headroom refused (OwedReasonHeadroom); and the reconcile not yet
	// done, before the engine's walk has covered its scope
	// (OwedReasonNotDone).
	OwedReason OwedReason
}

// NamedRange is one byte range that names no record, as an open counts it:
// the segment it lies in and its start and end in it — the bounds a
// reconciled record names a counted range by.
type NamedRange = core.NamedRange

// SyncFailure is a failed sync, and when it failed.
type SyncFailure struct {
	Err error
	At  time.Time
}

// TagConflict is a file recovery rebuilt under two tags.
type TagConflict struct {
	File FileID
	Tags [2]ShareTag
}
