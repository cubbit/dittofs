package index

import (
	"encoding/binary"
	"sync"
	"sync/atomic"
	"unsafe"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/lockorder"
)

// fileShards is the number of shards the file map is split into: 1<<6, the
// top six bits of a FileID's hash.
const fileShards = 1 << fileShardBits

// fileShardBits is the count of hash bits that name a shard, log2 of
// fileShards: a FileID's hash reaches its shard as hashID(id) >> (64-fileShardBits).
const fileShardBits = 6

// floorBuckets is the number of floor buckets: 1<<12, the top twelve bits of
// a FileID's hash.
//
// decision: floor buckets, not one journal-wide floor. With one floor, every
// delete in the journal refuses every in-flight fill of every file that holds
// nothing, so a delete-heavy share — a build tree's temporary files — keeps
// every other share's cold reads from filling. A bucket confines that to
// about one file in 4,096. Overturned by a measured refused-fill rate under
// a delete-heavy load that 4,096 buckets do not bring below one refusal per
// thousand fills.
const floorBuckets = 4096

// files maps each FileID to its file entry: the outer level of the placement
// index. It needs no ordering, so it is a hash map, split into shards by a
// hash of the FileID.
//
// A shard's lock guards only which entries the shard holds. It is taken to
// find, add or remove an entry and released before anything else: it is
// never held while waiting for a file's lock, nor across any work on an
// entry. Everything inside an entry is guarded by that entry's own lock, the
// file index domain for one file. So no lock spans the store, and a read of
// one file never waits on a write to another.
//
// decision: the map is split into 64 shards, each with a plain mutex, rather
// than kept behind one lock. One lock, even a read-write one held only for
// the map access, is a store-wide lock taken by every read of every file, and
// its shared counter is a cache line every reader writes. 64 shards spread
// that over 64 locks spaced 64 bytes apart. Revisit if a profile shows shard
// locks contended under many concurrent readers. Each shard lock names the
// file map domain and is Init'ed with its rank under SetRecorder, before
// the index is shared.
//
// decision: the file map and the file entry stay unexported, like most of
// this package. The exported surface is the Index handle, added with its first
// consumer, the durability layer, and it holds only the operations that layer
// calls; the rest are exported with the consumer that needs them.
type files struct {
	// beforeFileLock is a test hook commit runs after it drops the shard
	// lock and before it takes the file's lock, so a test can stage a
	// waiter on the file's lock. It is set before any goroutine uses the
	// index and is nil in production.
	beforeFileLock func()

	shards [fileShards]fileShard

	// rec is the recorder every lock of the index is Init'ed with — each
	// shard's under SetRecorder, and each entry's under the newFile call
	// that makes it, which reads this store — set once before the index is
	// shared. Nil leaves every lock working, unranked and unseen by the
	// recorder's checks.
	rec atomic.Pointer[lockorder.Recorder]
	// count is the journal's placement index entries: held pieces, retained
	// extents and removal markers of every file, plus the entries admitted to
	// content writes not yet applied. In-flight admissions count, so a gauge
	// read mid-write includes them; abandon takes one back.
	//
	// limit is the configured bound on count, set before the index is first
	// used from the journal's settings.
	//
	// decision: refusals counts every refusal naming LimitIndex, splitting
	// removals included, so index_refusals has one meaning: every NoSpaceError
	// that names the index. It counts refusals at admission only: a write the
	// caller never admits is not counted, so it is the engine's count of
	// refusals it was asked to make. Revisit if a refusal is found made
	// outside admission.
	count    atomic.Int64
	limit    atomic.Int64
	refusals atomic.Uint64
	// buckets are the floor buckets, the change-version floor a file with no
	// entry of its own is checked against, one per 1/4096 of the FileIDs.
	// They grow only, by openBuckets and by the drops below, both of which
	// raise them.
	//
	// decision: a bucket keeps only a version's counter half, as Counters
	// does: in this format the epoch half is zero, and the counters refuse a
	// record, floor or draw with any other, so none reaches a bucket. That
	// holds while the format's epoch half stays zero: a format version that
	// raises the epoch must widen a bucket to a full version, or this table
	// needs a second word beside it.
	//
	// decision: retained extents do not keep the change-version entry:
	// retained content is no longer held, and the drop raises the bucket to
	// the entry's version, so a stale fill is still refused; the cost is that
	// the files sharing the bucket are checked against a higher version.
	// Overturned if a measured needless-refusal rate traces to drops of
	// files whose superseded content is still waiting for its offload.
	//
	// decision: an entry not changed since open is checked against its
	// bucket, not its own version — the top of the range openBuckets'
	// contract allows — so a read begun before the open cannot fill a file
	// that has an entry either. The cost is a needless refusal for a fill of
	// such a file racing a delete of another file in its bucket. Overturned
	// by a measured needless-refusal rate for exactly those fills, ones that
	// would otherwise be accepted.
	//
	// A bucket's top six bits are its shard, since both take the hash's top
	// bits: a bucket's files all share one shard lock. That is harmless,
	// since a bucket holds many files and no lock spans them longer than one
	// entry's update.
	buckets [floorBuckets]atomic.Uint64
	// opened is the bucket start set at open: the counter half of the higher
	// of the highest content version on disk and the floor. Zero marks a
	// fresh index, where no version has been opened above and the buckets
	// also stand at zero.
	opened uint64
	// segs is the store-wide table of per-segment bytes: what each segment
	// backs as held and retained extents, maintained incrementally by the
	// sets of every entry, never derived by a walk. Reclamation asks it in
	// O(1); there is no store-wide listing of a segment's extents to walk.
	segs segments

	// dropRanges is the number of drop ranges over every file and segment.
	// It is maintained by apply, under each file's lock, so it stays exact
	// beside whatever an entry's ranges hold.
	dropRanges atomic.Int64

	// filesHeld is the number of files with at least one held extent, and
	// removalMarkers the number of unsettled removal and loss markers over
	// every file. Both are maintained by apply, under each file's lock, from
	// the file's state before and after the update, so a rebuild's replay
	// counts through the same path and no figure is ever derived by a walk.
	filesHeld      atomic.Int64
	removalMarkers atomic.Int64

	// conflicts is the set of rivalled files. TagConflicts' cost is
	// proportional to the set's size and never to the number of files. Each
	// member is told to the set exactly once, under its file's lock, when the
	// update that marked the file rivalled lands, and taken back out when an
	// update clears the marks or the entry's settle removes it. A rebuild's
	// workers feed it as many files in parallel as there are shards, and a
	// reader takes the list without waiting on any file's lock.
	conflicts conflictSet

	// inv maps each segment to the files whose entry names it in segs, kept at
	// the four places a file's segs table changes (recorded, forgetRanges,
	// segmentGone, repointedTo), so segFiles answers from it without walking
	// every file. The zero value works; the map is made on the first
	// registration.
	inv map[core.SegmentID]map[core.FileID]struct{}
	// decision: invMu is a leaf, the inverted registry's own domain: it is
	// taken inside a file's lock, with a shard's never held, nothing is
	// acquired under it, and its readers hold nothing else.
	invMu sync.Mutex

	// shadowed holds, per file, the pieces of records the rebuild found under
	// a copy of the same version and a higher sequence number in another
	// place: a source no loss record withdraws over those pieces.
	// TakeShadowed hands them to the open once.
	//
	// decision: shadowMu is a leaf: replayFile takes it under a file's lock
	// to append, TakeShadowed with nothing else held, and nothing is
	// acquired under it.
	shadowMu sync.Mutex
	shadowed map[core.FileID][]Piece
}

// invAdd enters id under seg in the registry.
func (fs *files) invAdd(seg core.SegmentID, id core.FileID) {
	fs.invMu.Lock()
	defer fs.invMu.Unlock()
	if fs.inv == nil {
		fs.inv = make(map[core.SegmentID]map[core.FileID]struct{})
	}
	m := fs.inv[seg]
	if m == nil {
		m = make(map[core.FileID]struct{})
		fs.inv[seg] = m
	}
	m[id] = struct{}{}
}

// invDel takes id out from under seg, dropping the segment's set once empty.
func (fs *files) invDel(seg core.SegmentID, id core.FileID) {
	fs.invMu.Lock()
	defer fs.invMu.Unlock()
	m := fs.inv[seg]
	delete(m, id)
	if len(m) == 0 {
		delete(fs.inv, seg)
	}
}

type fileShard struct {
	// decision: the shard's lock is ranked file map, the domain of finding,
	// adding or removing one entry of this shard, and covers nothing else:
	// it is released before any other lock is taken, so nothing — above all
	// no file's lock — is ever acquired under it. The recorder reports the
	// first acquisition that breaks this; withdraw the release-before-all
	// rule only with a ranked call that justifies it.
	mu lockorder.Mutex
	m  map[core.FileID]*file
	_  [64 - unsafe.Sizeof(lockorder.Mutex{}) - unsafe.Sizeof(map[core.FileID]*file(nil))]byte
}

// file is one FileID's entry in the placement index.
//
// It has two lifetimes. The change-version entry, the file's change version
// and with it the held set, lasts while the file holds anything or a change
// is pending; when it holds nothing and no change is pending, the change
// version is dropped. The tag lasts longer, while
// any segment holds a record of the file, so a file whose every extent was
// released keeps its owner, as recovery would rebuild it from the records on
// disk. The entry leaves the map only when both have ended. Forgetting a
// tag, which drops it whole while its records are still on disk, is the one
// other way a tag ends, and clears it directly.
//
// decision: a file's state is guarded by a read-write lock, not kept in a
// copy-on-write tree that would give readers a stable view without one.
// Readers of other files never touch this lock, and a reader of this file
// waits only for one in-memory change, since no I/O is done holding it.
// Revisit if reads of a file under a heavy stream of writes to that same file
// show lock waits in a latency profile. The lock names the file's own domain,
// the file index, and is Init'ed with its rank by the newFile call that makes
// the entry, from the recorder's store, so every entry is policed from its
// first acquisition; without a recorder its rank stays 0 and it is invisible
// to the checks while working as a plain read-write lock.
type file struct {
	mu lockorder.RWMutex
	// gone is set, under mu, when the entry leaves the map. A caller that
	// finds a gone entry after taking its lock looks the file up again.
	gone bool
	// fs and id name the registry the file's segs table is mirrored in and
	// the key it is mirrored under; set where the entry is made.
	fs *files
	id core.FileID

	tagged bool
	tag    core.ShareTag
	// rival is a second tag the file has a record under, when rivalled. A
	// rivalled file refuses every call through either tag.
	rivalled bool
	rival    core.ShareTag

	held heldSet
	// dirtyAt are the write times of the versions holding dirty bytes, fed
	// by both sets.
	dirtyAt dirtyTimes
	// nranges is the number of drop ranges over all of the file's segments,
	// maintained by recorded and segmentGone.
	nranges int
	// retained is the superseded content the file still keeps. It is never
	// consulted to answer a read.
	retained retainedSet
	// holds are the file's live snapshot hold marks, folded over the hold,
	// unhold and stamp records on disk at rebuild and moved by the hold,
	// unhold and forget calls while the journal runs: content at or below one whose offloaded bit
	// is unset is kept past what supersedes it (RFC 1 §3.11). The consults
	// the runtime makes: the rebuild's fold retains a covered piece (its
	// own decision beside it names the offloaded over-retention); the
	// durable lift skips a covered dirty piece; the failed window HOLDS a
	// covered gap again — the last synced write, what a read serves — and
	// its residual drop keeps a covered piece the window's superseder took
	// over, so the keeping shows as retention there and never as the
	// reconcile's own; DropOlder takes covered dirty pieces as
	// reconcile-retained, the settle's gate; a removal retains a covered
	// dirty piece it cuts. The write path's own retainCut retains every
	// superseded piece until its sync's lift decides, which is the covered
	// piece's own keeping.
	holds []HoldMark
	// stamps are the file's stamps in the order they were recorded, each
	// the cut an existence commit read for the versions up to its Through:
	// what an offer carries as each extent's cut (RFC 1 §3.11).
	stamps []Stamp
	// word is the highest version a report's caller said its existence
	// commit covered (RecordCommitted): committed existence beside the
	// stamps', kept in memory alone.
	word core.Version
	// change is the file's change version. The zero Version means the file
	// has no change version of its own, which is also the case for a file
	// holding only filled content, since a fill changes no version: either
	// way a check against it uses the file's floor bucket, unless a change
	// is pending, when asOfLocked reports change alone.
	change core.Version
	// pending is true while a change of the file is in flight under the
	// file's append domain, from before its version is drawn until its whole
	// effect is applied. pendingChange holds the highest version applied
	// while pending; EndChange raises change to it. While pending, a read's
	// asOf is change, never the floor bucket, and the entry stays in the map
	// so the read finds the pending state.
	pending       bool
	pendingChange core.Version
	// segs are the segments holding a record of the file, in no order, each
	// with its drop ranges.
	//
	// ponytail: a slice scanned on every record appended and on every drop
	// query, O(s) for the s segments holding the file. Upgrade to a map keyed
	// by segment when a profile shows the scan on the append path.
	segs []segRecords
	// markers are the file's unsettled removal markers, in version order.
	markers []marker
	// newest is the newest record a piece of the file was put or kept from,
	// which Newest answers from (see newestRecord).
	newest newestRecord
}

// newFile returns an entry whose held and retained sets feed acct, keeping a
// file created by files.update accounted from its first piece, sharing the
// recorder's store so its lock is Init'ed with the file index rank before the
// entry is published under the shard lock.
func newFile(acct *segments, fs *files) *file {
	f := &file{fs: fs, held: heldSet{acct: acct}, retained: retainedSet{acct: acct}}
	f.held.times, f.retained.times = &f.dirtyAt, &f.dirtyAt
	f.retained.newest = &f.newest
	f.held.of = f
	f.mu.Init(lockorder.FileIndex, fs.recorder())
	return f
}

// entries returns the number of entries of the file the count is of: held
// pieces, retained extents and removal markers.
func (f *file) entries() int64 {
	return int64(f.held.len()) + int64(f.retained.len()) + int64(len(f.markers))
}

// recorder returns the recorder the index's locks report to, nil when none
// was installed. New entries read it to Init their lock with, so an entry
// made after SetRecorder joins the same account.
func (fs *files) recorder() *lockorder.Recorder { return fs.rec.Load() }

// setRecorder installs the recorder the index's locks report to, Init'ing
// every shard lock with the file map rank, and stores it for the entries
// made later, whose own locks the newFile call Inits with the file index
// rank. Call it before the index is shared: Init writes the lock's rank as
// a plain field, so it must precede any concurrent use, and an entry whose
// lock was Init'ed before the recorder arrived stays unranked — a hold
// begun before the recorder saw it is dropped by it on release, never
// reported. A nil rec leaves every lock working, unranked.
func (fs *files) setRecorder(rec *lockorder.Recorder) {
	for i := range fs.shards {
		fs.shards[i].mu.Init(lockorder.FileMap, rec)
	}
	fs.rec.Store(rec)
}

// hashID mixes a FileID into the hash the shard and the floor bucket are
// both taken from. Every byte of the FileID reaches the hash's top bits, so
// identifiers that differ only in a few bytes, such as time-ordered ones,
// still spread.
func hashID(id core.FileID) uint64 {
	b := id.Bytes()
	h := binary.LittleEndian.Uint64(b[:8])*0x9e3779b97f4a7c15 ^ binary.LittleEndian.Uint64(b[8:])
	h *= 0xbf58476d1ce4e5b9
	return h
}

// shard returns the shard holding id.
func (fs *files) shard(id core.FileID) *fileShard {
	return &fs.shards[hashID(id)>>(64-fileShardBits)]
}

// bucketOf returns the index of id's floor bucket.
func bucketOf(id core.FileID) int { return int(hashID(id) >> (64 - 12)) }

// len returns the number of files with an entry.
func (fs *files) len() int {
	n := 0
	for i := range fs.shards {
		s := &fs.shards[i]
		s.mu.Lock()
		n += len(s.m)
		s.mu.Unlock()
	}
	return n
}

// setExtentLimit sets the bound to n. A limit of 0 refuses every content
// write that adds an entry, so the journal never reaches an index no bound
// checks. A negative n refuses every content write as well, by the checks
// that compare against it: the journal's settings must reject one before
// the index is built, since no caller of the index can tell it an unset
// bound from a refusing one. Defaults are the settings' job, before the
// index exists.
//
// decision: the bound has no getter yet. Reading it back is the journal
// stats' job, which reports it as ExtentLimit alongside the count and the
// refusals; add the getter with the reader that needs it.
func (fs *files) setExtentLimit(n int64) { fs.limit.Store(n) }

// extentCount returns the number of entries of the journal's placement index
// the count is of: held pieces, retained extents and removal markers of
// every file, plus the entries admitted to content writes not yet applied.
func (fs *files) extentCount() int64 { return fs.count.Load() }

// indexRefusals returns the number of calls refused by the index's bound.
func (fs *files) indexRefusals() uint64 { return fs.refusals.Load() }

// openBuckets starts every bucket at start, the higher of the highest content
// version on disk and the floor, and records it as the version every entry
// not changed since is checked against. It is called once, at open, before
// any reader or writer runs. A start with a non-zero epoch never reaches it:
// the counters refuse one first.
//
// This is the only thing that seeds the buckets at open. Attaching a share
// later raises the counter above that share's floor and calls raiseBuckets
// with it, so an asOf stored in one of its earlier incarnations stays
// refused here; opened is left where open put it.
func (fs *files) openBuckets(start core.Version) {
	for i := range fs.buckets {
		fs.buckets[i].Store(start.Counter)
	}
	fs.opened = start.Counter
}

// raiseBuckets raises every bucket to counter, never lowering one: each
// bucket is raised by compare-and-swap, so a bucket a drop or an earlier
// raise took higher stays there, and it is safe beside readers and drops. It
// leaves opened alone, so an entry changed since open is still checked
// against its own version.
//
// decision: a raise refuses a stale fill for a file with no entry and for an
// entry not changed since open, but not for an entry whose change version c
// satisfies opened < c < the raised counter: that entry is checked against
// its own version, not the raised bucket. It holds because a fill is checked
// against the file's own tag first, and a share attaching after open
// normally owns no entry changed before the attach. It fails open only for a
// tag re-attached while this index still holds its entries (a closed handle
// leaves its tag's extents held, so every re-attach is such a case), and only
// for a fill whose asOf, for one of those entries, was not issued by this
// journal and is at least that entry's version. The attach floor rule rules
// that out: an entry under the tag was written after an attach whose floor
// exceeded every version the share held elsewhere, so a foreign asOf is below
// the entry's version and the entry check refuses it. The exception is a
// share moved out, dropped through Close without a Forget, and moved back.
// Withdraw the rule by raising opened, an atomic on the read path, if that
// move-back is reachable with such an asOf.
func (fs *files) raiseBuckets(counter uint64) {
	for i := range fs.buckets {
		raise(&fs.buckets[i], counter)
	}
}

// checkedAgainst returns the version f, id's entry, is checked against: its
// own change version when it has changed since open, and its floor bucket
// otherwise — the top of the range the bucket-start rule allows, which keeps
// a read that began before the open from filling a file that has an entry
// too. The caller holds f's lock. A raise of the buckets after open does not
// move opened, so an entry changed since open keeps answering with its own
// version; see the decision at raiseBuckets.
func (fs *files) checkedAgainst(f *file, id core.FileID) core.Version {
	if c := f.change.Counter; c > fs.opened {
		return f.change
	}
	return core.Version{Counter: fs.buckets[bucketOf(id)].Load()}
}

// asOf returns the change version a read of id reports: its entry's existing
// change version while a change is pending, otherwise its entry's or its
// bucket's when it has none or has not changed since open. It claims nothing
// and creates no entry, and it allocates nothing, so it may run on a read's
// hot path.
//
// decision: while a change of the file is pending, asOf reports the file's
// own change version rather than its floor bucket. Another file's drop can
// raise the shared bucket above the version the pending change drew while
// that change has not applied, and a journal-wide raise at a share's attach
// can do the same, so the bucket would name a change the read did not see.
// The pending entry is made before the version is drawn and stays until the
// change ends, so a read finds it and reports a version no higher than the
// change. Overturned if a floor bucket can answer asOf for a file with a
// change in flight.
func (fs *files) asOf(id core.FileID) core.Version {
	var v core.Version
	if bucket, ok := fs.viewOrBucket(id, func(f *file) { v = fs.asOfLocked(f, id) }); !ok {
		v = bucket
	}
	return v
}

// viewOrBucket is view for an asOf answer: when id has no entry it reports
// false and returns the file's floor bucket, loaded while the shard lock that
// found no entry is still held. A BeginChange that creates the entry is
// ordered after that load, so the bucket returned cannot name a change the
// new pending change draws.
func (fs *files) viewOrBucket(id core.FileID, fn func(*file)) (bucket core.Version, found bool) {
	s := fs.shard(id)
	for {
		s.mu.Lock()
		f := s.m[id]
		if f == nil {
			bucket = core.Version{Counter: fs.buckets[bucketOf(id)].Load()}
			s.mu.Unlock()
			return bucket, false
		}
		s.mu.Unlock()
		f.mu.RLock()
		// A gone entry is no longer the file's: look again.
		if f.gone {
			f.mu.RUnlock()
			continue
		}
		f.read(fn)
		return core.Version{}, true
	}
}

// asOfLocked returns the change version a read of f reports: change while a
// change of the file is pending, checkedAgainst otherwise. The caller holds
// f's lock.
//
// decision: while a change is pending, asOf reports f.change even when it is
// zero, as on a file's first write; zero is a safe lower bound because the
// pending change is not yet applied and a fill carrying it is refused once the
// change applies or by a raised bucket. Reporting the bucket instead could
// name another file's version above this pending change. Overturned if a
// change can apply at version zero.
func (fs *files) asOfLocked(f *file, id core.FileID) core.Version {
	if f.pending {
		return f.change
	}
	return fs.checkedAgainst(f, id)
}

// beginChange marks id's entry as having a change in flight: the caller holds
// the file's append domain from before its version is drawn until endChange.
// The entry is created when the file has none, so a read of it finds the
// pending state instead of falling back to a bucket another file raised.
func (fs *files) beginChange(id core.FileID) {
	_, _ = fs.update(id, func(f *file) error {
		f.pending = true
		f.pendingChange = core.Version{}
		return nil
	})
}

// endChange clears id's pending change and raises the file's change version
// to the highest version the change applied, then settles the entry. It is a
// no-op when the file has no entry or no pending change.
func (fs *files) endChange(id core.FileID) {
	_ = fs.note(id, func(f *file) error {
		if !f.pending {
			return nil
		}
		f.pending = false
		if f.pendingChange.Compare(f.change) > 0 {
			f.change = f.pendingChange
		}
		f.pendingChange = core.Version{}
		return nil
	})
}

// raiseChange raises the file's change version to v, or holds v in
// pendingChange while a change is pending: a pending change's version is not
// visible to a read until endChange, after every piece of the change is
// applied.
func (f *file) raiseChange(v core.Version) {
	if f.pending {
		if v.Compare(f.pendingChange) > 0 {
			f.pendingChange = v
		}
		return
	}
	if v.Compare(f.change) > 0 {
		f.change = v
	}
}

// view runs fn on id's entry holding the file's lock for reading, so it runs
// beside other readers of the file and sees no write half made. It reports
// false, and runs nothing, when the file has no entry: a read claims nothing,
// so it never creates one. It can find an empty entry an update has just
// created and may yet drop, which fn sees holding nothing and owned by no
// tag. fn must not keep the entry past its return.
func (fs *files) view(id core.FileID, fn func(*file)) bool {
	s := fs.shard(id)
	for {
		s.mu.Lock()
		f := s.m[id]
		s.mu.Unlock()
		if f == nil {
			return false
		}
		f.mu.RLock()
		// A gone entry is no longer the file's: look again.
		if f.gone {
			f.mu.RUnlock()
			continue
		}
		f.read(fn)
		return true
	}
}

// read runs fn and releases the file's read lock, which the caller took, even
// if fn panics.
func (f *file) read(fn func(*file)) {
	defer f.mu.RUnlock()
	fn(f)
}

// note is update over no creation: fn runs on id's entry only when the map
// holds one, and a file no entry names — one a forget's drop removed whole,
// one never built — answers nil having noted nothing and claimed no tag. The
// guard is the drop's own shape: the shard lock names the entry and comes
// down, and the f.mu take that follows re-checks `gone`, so a settle that
// removes the entry between the two is retried against the empty shard the
// removal left — no second take ever creates an entry, which is what `update`
// would do — and the carry's note of a piece whose file a forget dropped
// reaches nobody. The interleaving itself needs a hook inside the index to be
// driven in a test; the contract test pins the no-recreation half, and the
// two-lock shape is what closes the race. fn runs holding the file's lock
// exclusively, and the unlock is apply's, whatever fn returns.
func (fs *files) note(id core.FileID, fn func(*file) error) error {
	_, err := fs.noted(id, fn)
	return err
}

// noted is note returning the held-state delta of the update, whatever fn
// returned: the answer a marking on a file the index holds needs to keep the
// counters and the dirty-file list current. A file the map holds no entry of
// answers the zero delta, which the marking of nothing describes.
func (fs *files) noted(id core.FileID, fn func(*file) error) (HeldDelta, error) {
	s := fs.shard(id)
	for {
		s.mu.Lock()
		f := s.m[id]
		s.mu.Unlock()
		if f == nil {
			return HeldDelta{}, nil
		}
		f.mu.Lock()
		if f.gone {
			f.mu.Unlock()
			continue
		}
		before := f.entries()
		return f.apply(fs, s, id, before, 0, fn)
	}
}

// update runs fn on id's entry holding the file's lock exclusively, creating
// the entry when the file has none. Once fn returns, whatever it returned,
// the entry's lifetimes are applied under the same lock: a file holding
// nothing loses its change version, and one that also has no record on disk
// leaves the map. So an update that leaves nothing behind leaves no entry.
// It returns the change the update made to the file's held state, whatever fn
// returned.
func (fs *files) update(id core.FileID, fn func(*file) error) (HeldDelta, error) {
	return fs.commit(id, 0, fn)
}

// commit is update for an admitted op: admitted is the amount its admission
// reserved in the count, which the commit's entry delta instead of adding
// on top of. Everything else is as update, the delta included.
//
// commit consumes the admission whether or not fn returns an error: the
// admitted amount is already taken out of the delta. A caller whose I/O fails
// before commit abandons the admission; one that commits must not abandon it
// as well, or the count stands too low.
func (fs *files) commit(id core.FileID, admitted int64, fn func(*file) error) (HeldDelta, error) {
	s := fs.shard(id)
	for {
		s.mu.Lock()
		f := s.m[id]
		if f == nil {
			if s.m == nil {
				s.m = make(map[core.FileID]*file)
			}
			f = newFile(&fs.segs, fs)
			f.id = id
			s.m[id] = f
		}
		s.mu.Unlock()
		if fs.beforeFileLock != nil {
			fs.beforeFileLock()
		}
		f.mu.Lock()
		if f.gone {
			f.mu.Unlock()
			continue
		}
		before := f.entries()
		return f.apply(fs, s, id, before, admitted, fn)
	}
}

// apply runs fn, adds the entry change it made to the count and the change
// it made to the drop ranges to their gauge, and settles the entry's
// lifetimes, then releases the file's lock, which the caller took; all of it
// happens even if fn panics. The unlock is deferred first, so it runs last:
// even a panic in settle cannot leave the file locked.
//
// decision: the counts are kept by the delta, not by a walk of the entry after
// fn. A rebuild or an open builds a populated index through one update a
// record, each about a walk of everything so far; the delta is O(1).
//
// It returns the held-state delta of the update, measured from the file's
// byte counters after settle and before the unlock.
//
// decision: the delta is returned whatever fn returned, not zeroed on error.
// A refusal returns the zero delta because every mutator but fill refuses
// before it changes anything (fill notes its record before a stale refusal,
// holding nothing, so its delta is zero too), which the per-mutator table test pins; reporting what the
// update actually did, even beside an error, keeps the caller's counters
// exact if a future fn errs after changing something.
func (f *file) apply(fs *files, s *fileShard, id core.FileID, before, admitted int64, fn func(*file) error) (d HeldDelta, err error) {
	rangesBefore := f.nranges
	wasRivalled := f.rivalled
	was := f.totals()
	heldBefore, markersBefore := f.held.len() > 0, len(f.markers)
	// The unlock is deferred first, so it runs last: even a panic in any of
	// the settling below cannot leave the file locked.
	defer f.mu.Unlock()
	defer func() { f.conflictDiff(fs, id, wasRivalled) }()
	defer func() { d = f.delta(id, was) }()
	defer func() { fs.dropRanges.Add(int64(f.nranges - rangesBefore)) }()
	defer func() {
		fs.removalMarkers.Add(int64(len(f.markers) - markersBefore))
		if held := f.held.len() > 0; held != heldBefore {
			if held {
				fs.filesHeld.Add(1)
			} else {
				fs.filesHeld.Add(-1)
			}
		}
	}()
	defer f.counted(fs, before, admitted)
	defer f.settle(fs, s, id)
	return HeldDelta{}, fn(f)
}

// counted adds to the count the change fn's entries made: the difference of
// the entry's counts, taken after settle, which may drop the change-version
// entry whole, minus the amount its admission had already reserved. The
// result is the true delta whatever the pre-check predicted.
func (f *file) counted(fs *files, before, admitted int64) {
	fs.count.Add(f.entries() - admitted - before)
}

// settle applies the two lifetimes. The shard lock is taken after the file's,
// the one order in which both are ever held, and the entry is marked gone
// before it is removed, so a caller that found it before the removal sees
// the mark once it gets the lock.
//
// A held extent or an unsettled removal marker keeps the change-version
// entry: a file whose content was all removed still has a removal Since must
// yield until the caller settles it. A pending change keeps the entry too: a
// read must find the pending state, and EndChange settles it.
//
// decision: retained extents do not keep the change-version entry; see the
// decision at the bucket table. Retained extents keep the entry itself in
// the map, with its tag. That guard is defensive only: a retained piece's
// record keeps its segment noted, so the segments alone already keep the
// entry, unless a caller notes that segment gone too early. Then this guard
// keeps superseded content an offload has still to offer from being dropped
// with the entry. A live hold mark keeps the entry too: the mark is the
// hold's in-memory word, which only an unhold or the tag's forget ends,
// and a write after the file emptied must still find it.
//
// When the change-version entry drops — while retained content, a segment or
// nothing at all keeps the map entry — the file's bucket is raised to the
// entry's change version before the entry can be found missing and before
// any early return, so a read that began below that version is refused by
// the bucket rather than by the entry. The change version is zeroed only
// after the raise, and a reader that finds the entry gone — or was never
// given one — reads the raised bucket.
func (f *file) settle(fs *files, s *fileShard, id core.FileID) {
	if f.pending || f.held.len() > 0 || len(f.markers) > 0 {
		return
	}
	raise(&fs.buckets[bucketOf(id)], f.change.Counter)
	f.change = core.Version{}
	// Free the empty tree and its scratch for the tag-only life, keeping the
	// accounting and the dirty-time table: a cut in a later update happens to
	// this same set, and a dirty write after it must still be timed. An empty
	// tree holds no bytes, so its byte counters are already zero.
	f.held = heldSet{of: f, acct: f.held.acct, times: f.held.times}
	if len(f.segs) > 0 || f.retained.len() > 0 || len(f.holds) > 0 {
		return
	}
	if f.rivalled {
		// The last of the entry goes with its marks still set, so the set
		// cannot wait for apply's diff to take it back out: this settle drops
		// it here instead. The set's lock is taken last — while this file's
		// lock is still held, and never together with a shard's.
		fs.conflicts.drop(id)
	}
	f.gone = true
	s.mu.Lock()
	delete(s.m, id)
	s.mu.Unlock()
}

// check refuses a call on the file through tag, naming both tags, when
// another tag owns the file, and refuses a call through either tag of a file
// with records under two. It claims nothing, so a read uses it. The caller
// passes the FileID the refusal names.
func (f *file) check(tag core.ShareTag, id core.FileID) error {
	switch {
	case f.rivalled && tag == f.tag:
		return &core.OtherShareError{File: id, Tag: tag, Owner: f.rival}
	case f.tagged && tag != f.tag:
		return &core.OtherShareError{File: id, Tag: tag, Owner: f.tag}
	}
	return nil
}

// claim checks the file's tag against tag, as check does, and claims the
// file for tag when it has none.
//
// decision: a claim alone does not keep the entry; only a record on disk,
// held content or an unsettled marker does. The check that refuses a call is
// this one, made before the record's I/O, so a refused call appends nothing.
// It holds across the I/O only because the caller keeps the file's appends
// serialised from the claim until recorded notes the record, and recorded
// claims again, since a claim left alone is dropped when its update returns.
// So the lock that serialises a file's appends is not this entry's and does not live in it:
// an entry holding only a claim can be dropped and made again mid-append,
// and a lock inside it would go with it, letting two shares claim one new
// file. Revisit if a call must hold a claim across I/O without that
// serialisation.
func (f *file) claim(tag core.ShareTag, id core.FileID) error {
	if err := f.check(tag, id); err != nil {
		return err
	}
	if !f.tagged {
		f.tagged, f.tag = true, tag
	}
	return nil
}

// owner returns the tag that owns the file, and false when none does.
func (f *file) owner() (core.ShareTag, bool) { return f.tag, f.tagged }

// write holds p as a client write and raises the change version to its
// version, or holds the version in pendingChange until EndChange while a
// change is pending. A file's writes take their versions in order, so the
// raise is a plain maximum and never lowers the change version.
//
// decision: a write consults no removal marker. A write draws its version
// inside the file's serialised append, so it is above every marker the file
// has, and no marker excludes it. A rebuild, which meets records in any
// order, must decide precedence before applying a write below a marker.
func (f *file) write(p Placed) {
	f.held.insert(p)
	f.raiseChange(p.Version)
}

// changeVersion returns the file's change version, and false when the file
// has no change version of its own. It tells only what the entry holds; a
// check of a file goes through checkedAgainst or asOf, which fall to the
// bucket.
func (f *file) changeVersion() (core.Version, bool) {
	return f.change, f.change != core.Version{}
}

// recorded notes that seg holds a record of the file, covering e with pair n,
// appended through tag. It is called for every record appended for the file,
// and notes the record's extent and pair among the segment's drop ranges, so
// a record can never be on disk unnoted. It claims the file for tag, so no
// record is noted without an owner.
//
// The record is on disk by the time it is noted, so the segment is noted
// whatever the tag: a segment dropped here would end the file's tag while a
// record of it remains. A tag that does not own the file is reported with
// OtherShareError. The claim made before the I/O makes that unreachable, so
// reaching it means the file now has records of two tags on disk, which only
// a fault leaves: the file is marked rivalled, and from then on refuses every
// call through either tag, as recovery from those records would.
//
// decision: a rivalled file stays rivalled while its entry lasts. Forgetting
// one of the tags is what clears it, and the index cannot tell which tag's
// records a segment holds, so the last record of one tag going does not.
// Revisit if a fault is ever seen to leave a rivalled file whose second tag
// is never forgotten.
func (f *file) recorded(seg core.SegmentID, e core.Extent, n Numbers, tag core.ShareTag, id core.FileID) error {
	var s *segRecords
	for i := range f.segs {
		if f.segs[i].seg == seg {
			s = &f.segs[i]
			break
		}
	}
	if s == nil {
		f.segs = append(f.segs, segRecords{seg: seg})
		s = &f.segs[len(f.segs)-1]
		f.fs.invAdd(seg, id)
	}
	f.nranges += s.note(e, n)
	err := f.claim(tag, id)
	if err != nil && !f.rivalled {
		f.rivalled, f.rival = true, tag
	}
	return err
}

// segmentBytes returns what seg backs, in O(1), whether or not the table
// holds an entry for it. A segment not written yet, or one retired, reads zero.
func (fs *files) segmentBytes(seg core.SegmentID) SegmentBytes { return fs.segs.bytes(seg) }

// segmentLive returns the bytes seg backs as held and retained extents as one
// figure, in O(1): the reclamation read-out, which must not see a live segment
// count zero while a write is in flight.
func (fs *files) segmentLive(seg core.SegmentID) int64 { return fs.segs.live(seg) }

// retireSegment withdraws seg's counters from the table. It is called when a
// segment is unlinked or recycled — a recycle gives the spare a new id, so the
// old id is retired either way — after the caller has walked the files,
// calling segmentGone for each, so the entry has nothing left to name. The
// return is the leftover the segment still counted, for the caller to log,
// and whether the segment was even there: a second retire reports absent, as
// reclamation needs to be idempotent.
func (fs *files) retireSegment(seg core.SegmentID) (SegmentBytes, bool) { return fs.segs.retire(seg) }

// forgetRanges drops the ranges of the records the forget record covers —
// every range whose lowest pair sits below its sequence number, the only
// ones of the file a durable forget leaves drop queries to keep — and the
// segment entries those ranges leave empty, except over a rivalled file,
// whose entries stay behind as placements the emptying itself explains
// below. The caller holds the file's lock, inside the update whose gauges
// count the change by the f.nranges movement here.
func (f *file) forgetRanges(below core.Seq) {
	kept := f.segs[:0]
	for _, s := range f.segs {
		rs := s.ranges[:0]
		for _, r := range s.ranges {
			if r.low.Seq < below {
				f.nranges--
				continue
			}
			rs = append(rs, r)
		}
		clear(s.ranges[len(rs):])
		s.ranges = rs
		if len(rs) == 0 && !f.rivalled {
			// A segment that no longer holds a covered record of a plain
			// file must not keep the entry alive, or an entry whose tag the
			// forget cleared would stay in the map holding nothing. A
			// rivalled file is not plain: its surviving side can still hold
			// live pieces at the segment the forgotten side's ranges named,
			// so the entry stays as the placement alone — the same rangeless
			// shape a repoint's note makes — and answers the segment-to-files
			// query for pieces the range table can no longer name. The stub
			// leaves with the file's last segment (segmentGone) as any entry
			// does.
			f.fs.invDel(s.seg, f.id)
			continue
		}
		kept = append(kept, s)
	}
	clear(f.segs[len(kept):])
	f.segs = kept
}

// segmentGone notes that seg, unlinked or recycled, no longer holds a record
// of the file — and, with them, forgets the segment's drop ranges, so from
// here on no drop query is answered against seg's records. A segment the file
// does not know is a no-op.
//
// Call it only once the unlink or recycle is durable. A removal the drop
// query keeps only by a record of seg may be dropped the moment seg's ranges
// are gone, so a call made while the unlink could still be lost to a crash
// lets the removal drop while the records it covered can still come back with
// the segment, held again where zeros belong.
func (f *file) segmentGone(seg core.SegmentID) {
	for i := range f.segs {
		if f.segs[i].seg == seg {
			f.nranges -= len(f.segs[i].ranges)
			f.fs.invDel(seg, f.id)
			last := len(f.segs) - 1
			f.segs[i] = f.segs[last]
			// The vacated slot is cleared, not just cut off: the backing
			// array keeps it reachable, and the tail entry it still holds
			// would pin that segment's ranges array for the entry's life.
			f.segs[last] = segRecords{}
			f.segs = f.segs[:last]
			return
		}
	}
}

// mayOutrank reports whether a removal, release or loss record of the file in
// seg, covering e with pair n, may still outrank a record of the file in
// another segment: whether a range of another segment overlaps e with a
// lowest pair below n. False means the record outranks nothing on disk.
// Whether its marker is settled, and whether the unlinks it counted on are
// durable, are the caller's to check. O(s) for the s segments holding the
// file, at most maxDropRanges ranges each.
func (f *file) mayOutrank(seg core.SegmentID, e core.Extent, n Numbers) bool {
	if e.Len == 0 {
		// A zero-length extent covers no byte, so no record overlaps it.
		return false
	}
	lo, hi := e.Off, e.Off+e.Len
	for _, s := range f.segs {
		if s.seg == seg {
			continue
		}
		for _, r := range s.ranges {
			// A strictly lower pair only: an equal one is the record itself
			// or a carried copy of it, never a record it outranks.
			if r.overlaps(lo, hi) && r.low.Compare(n) < 0 {
				return true
			}
		}
	}
	return false
}

// mayOutrank answers the drop query for id on any entry it has. A file with
// no entry has no record on disk, so nothing outranks it and the answer is
// false. This is also how the query stays within one file.
func (fs *files) mayOutrank(id core.FileID, seg core.SegmentID, e core.Extent, n Numbers) bool {
	keep := false
	fs.view(id, func(f *file) { keep = f.mayOutrank(seg, e, n) })
	return keep
}

// dropRangeCount returns the number of drop ranges over every file and
// segment.
func (fs *files) dropRangeCount() int64 { return fs.dropRanges.Load() }

// segFiles returns the ids of the files whose records seg held — every file
// with an entry naming it, content and header-only records alike — in no
// order. It is the list a retirement relays into SegmentGone per file, which
// the callers built from the liveness registry alone cannot name for
// content-only files. It answers from the registry under its own lock alone,
// a copy the caller may keep.
//
// ponytail: the registry is a second copy of each file's segs table, kept at
// the table's four change points (recorded, forgetRanges, segmentGone,
// repointedTo); a change point added without its upkeep shows as a
// disagreement in TestSegmentFilesMatchesTheEntries. Derive the
// answer from the tables again only if that upkeep ever costs more than the
// walk it replaced.
func (fs *files) segFiles(seg core.SegmentID) []core.FileID {
	fs.invMu.Lock()
	defer fs.invMu.Unlock()
	m := fs.inv[seg]
	if len(m) == 0 {
		return nil
	}
	out := make([]core.FileID, 0, len(m))
	for id := range m {
		out = append(out, id)
	}
	return out
}

// walk visits every file entry with its id, a shard's lock released before
// any file's is taken, so neither is held while waiting on the other; the
// visitor runs under each file's own read lock. An entry the walk hands over
// may have gone since the shard let it go, so a visitor that the gone state
// changes names it itself.
func (fs *files) walk(fn func(core.FileID, *file)) {
	for i := range fs.shards {
		s := &fs.shards[i]
		s.mu.Lock()
		ids := make([]core.FileID, 0, len(s.m))
		fl := make([]*file, 0, len(s.m))
		for id, f := range s.m {
			ids, fl = append(ids, id), append(fl, f)
		}
		s.mu.Unlock()
		for j, f := range fl {
			f.mu.RLock()
			fn(ids[j], f)
			f.mu.RUnlock()
		}
	}
}

// list returns the files tagged tag that hold a piece or an unsettled marker,
// in no order.
//
// decision: a file holding no piece and no marker is not listed, whatever
// else its entry keeps (segment records, retained extents, a tag): since
// yields only pieces and markers, and an entry holding neither has had its
// superseded runs cleared with the held set, so none can be waiting on a
// settle. Overturned by an entry that keeps such runs without a piece or a
// marker.
func (fs *files) list(tag core.ShareTag) []core.FileID {
	var out []core.FileID
	fs.walk(func(id core.FileID, f *file) {
		if !f.gone && f.tagged && f.tag == tag && (f.held.len() > 0 || len(f.markers) > 0) {
			out = append(out, id)
		}
	})
	return out
}
