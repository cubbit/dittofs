package staging

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
	"sync"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/internal/platform"
	"github.com/cubbit/dittofs/pkg/journal/internal/storage"
)

const (
	// defaultHeadroomRecords is the candidate's default header-log headroom.
	defaultHeadroomRecords = 4096

	// defaultRepackReserve is the candidate's default space set aside for
	// rewriting a partly released slice before its source is unlinked.
	defaultRepackReserve = 1 << 20

	// sliceNamePrefix and sliceNameSuffix spell a slice file's name.
	sliceNamePrefix = "slice-"
	sliceNameSuffix = ".slc"

	// headerLogName is the append-only header log's file name.
	headerLogName = "header.log"

	// headerLogTempName is the temporary name compaction writes and renames.
	headerLogTempName = "header.log.tmp"
)

// Settings configures a staging-file store.
type Settings struct {
	Identity        core.JournalID
	Installation    core.InstallationID
	MaxBytes        int64 // maximum slice record bytes on disk; 0 is unbounded
	HeadroomRecords int64 // header-log entries reserved beside MaxBytes; 0 uses the default
	RepackReserve   int64 // bytes reserved for partial-slice rewrites; 0 uses the default
}

// Stats is a point-in-time read-out of the store.
type Stats struct {
	Seq            core.Seq
	NextVersion    core.Version
	Slices         int64
	AllocatedBytes int64 // bytes of slice files on disk, headers included
	HeldBytes      int64 // payload bytes currently answering reads
	RetainedBytes  int64 // payload bytes a hold keeps after release
	HeaderEntries  int64 // live entries in the header log
	HeaderBytes    int64 // allocated header-log bytes
	ReserveUsed    int64 // repack reserve currently charged
}

// sliceFile is one slice file on disk and its state in this process.
type sliceFile struct {
	no        uint64
	name      string
	hdr       sliceHeader
	refs      int  // interval nodes pointing at this slice
	retained  bool // a hold keeps the slice after release
	pending   bool // created since the last successful Sync
	synced    bool // a successful Sync covered the slice
	offered   int  // pinned by an active offer
	offloaded bool // every referenced byte is marked offloaded
	dying     bool // superseded and waiting for its superseding sync
}

func (sl *sliceFile) recordBytes() int64 { return sliceHeaderSize + sl.hdr.Len }

func (sl *sliceFile) payloadBytes() int64 { return sl.hdr.Len }

// offMark is one offloaded mark over an extent.
type offMark struct {
	ext     core.Extent
	version core.Version
}

// fileState is one file's content view and marks.
type fileState struct {
	id            core.FileID
	tag           core.ShareTag
	tree          tree
	offloaded     []offMark
	changeVersion core.Version
}

// shareState is one attached share's admission figures.
type shareState struct {
	tag   core.ShareTag
	limit int64
}

// pendingWrite is one unsynced content record, kept so a failed window can
// put the previous view back.
type pendingWrite struct {
	sl      *sliceFile
	file    *fileState
	added   []interval
	removed []interval
}

// pendingSync is the set of slices one Sync window covers.
type pendingSlice struct {
	sl   *sliceFile
	file *fileState
}

// headerLog is the append-only log of fixed-size header-only records.
type headerLog struct {
	file    storage.File
	entries []*headerEntry
	off     int64
}

// Store is one staging-file journal directory.
type Store struct {
	fs       storage.FS
	settings Settings

	// ponytail: one mutex serialises every call; the candidate is measured by
	// J9's small-file and single-writer workloads. Upgrade to per-file and
	// per-slice locking if a concurrent workload joins the shape gate.
	mu       sync.Mutex
	closed   bool
	identity core.JournalID

	versionLimit core.Version
	nextVersion  uint64
	seq          core.Seq
	sliceNo      uint64

	files  map[core.FileID]*fileState
	shares map[core.ShareTag]*shareState
	slices map[string]*sliceFile // by file name
	hlog   *headerLog

	pending     []pendingWrite
	deferredGC  []*sliceFile
	failed      map[core.FileID]error
	holds       map[core.SnapshotCut]map[core.FileID]core.Version
	reserveUsed int64
}

// InitDir creates a new staging-file journal in the existing directory dir
// over the platform storage.
func InitDir(ctx context.Context, dir string, s Settings) error {
	return Init(ctx, platform.NewOS(dir), s)
}

// OpenDir opens a staging-file journal in the existing directory dir over
// the platform storage and rebuilds its state from the directory alone.
func OpenDir(ctx context.Context, dir string, s Settings) (*Store, error) {
	return Open(ctx, platform.NewOS(dir), s)
}

// Init creates a new staging-file journal in fs. The directory must hold no
// format file; other files are refused as an occupied directory.
func Init(ctx context.Context, fs storage.FS, s Settings) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.Identity == (core.JournalID{}) {
		return fmt.Errorf("%w: Init needs a journal identity", core.ErrInvalidSetting)
	}
	names, err := fs.List()
	if err != nil {
		return err
	}
	for _, name := range names {
		if name != "format.tmp" {
			return fmt.Errorf("%w: %s holds %s", core.ErrNotEmpty, "staging", name)
		}
	}
	if err := writeFormat(fs, s.Identity, s.Installation); err != nil {
		return err
	}
	f, err := fs.Create(headerLogName)
	if err != nil {
		return err
	}
	if err := errors.Join(f.Sync(), f.Close(), fs.SyncDir()); err != nil {
		return err
	}
	return nil
}

// Open opens a staging-file journal in fs and rebuilds its state from the
// directory alone.
func Open(ctx context.Context, fs storage.FS, s Settings) (*Store, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ff, err := readFormat(fs)
	if err != nil {
		return nil, err
	}
	if s.Identity == (core.JournalID{}) {
		s.Identity = ff.Identity
	} else if s.Identity != ff.Identity {
		return nil, fmt.Errorf("%w: directory holds journal %x, opened as %x", core.ErrIdentityMismatch, ff.Identity, s.Identity)
	}
	if s.HeadroomRecords == 0 {
		s.HeadroomRecords = defaultHeadroomRecords
	}
	if s.RepackReserve == 0 {
		s.RepackReserve = defaultRepackReserve
	}
	if s.MaxBytes < 0 || s.HeadroomRecords < 0 || s.RepackReserve < 0 {
		return nil, core.ErrInvalidSetting
	}
	st := &Store{
		fs:       fs,
		settings: s,
		identity: s.Identity,
		files:    make(map[core.FileID]*fileState),
		shares:   make(map[core.ShareTag]*shareState),
		slices:   make(map[string]*sliceFile),
		failed:   make(map[core.FileID]error),
		holds:    make(map[core.SnapshotCut]map[core.FileID]core.Version),
	}
	if err := st.recover(ctx); err != nil {
		_ = st.closeFiles()
		return nil, err
	}
	if st.nextVersion == 0 {
		st.nextVersion = 1
	}
	return st, nil
}

func (s *Store) closeFiles() error {
	if s.hlog != nil && s.hlog.file != nil {
		err := s.hlog.file.Close()
		s.hlog.file = nil
		return err
	}
	return nil
}

// Close closes the store. Calling it twice returns core.ErrClosed.
func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return core.ErrClosed
	}
	s.closed = true
	var errs []error
	if s.hlog != nil && s.hlog.file != nil {
		errs = append(errs, s.hlog.file.Close())
		s.hlog.file = nil
	}
	// Pending writes that never synced are removed so a later open does not
	// hold bytes no caller was promised durable.
	for i := range s.pending {
		sl := s.pending[i].sl
		_ = s.fs.Remove(sl.name)
		delete(s.slices, sl.name)
	}
	if len(s.pending) > 0 {
		_ = s.fs.SyncDir()
	}
	s.pending = nil
	return errors.Join(errs...)
}

// SetVersionLimit sets the exclusive upper bound on issued content versions.
func (s *Store) SetVersionLimit(mark core.Version) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return core.ErrClosed
	}
	if mark.Epoch != 0 {
		return fmt.Errorf("%w: version limit carries non-zero epoch %d", core.ErrUnknownFormat, mark.Epoch)
	}
	s.versionLimit = mark
	return nil
}

// NextVersion returns the next version the store would issue.
func (s *Store) NextVersion() core.Version {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return core.Version{}
	}
	return core.Version{Counter: s.nextVersion}
}

// Draw issues the next content version and appends nothing.
func (s *Store) Draw() (core.Version, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return core.Version{}, core.ErrClosed
	}
	return s.drawVersionLocked()
}

func (s *Store) drawVersionLocked() (core.Version, error) {
	if s.versionLimit.Counter == 0 && s.versionLimit.Epoch == 0 {
		return core.Version{}, &core.NoSpaceError{Limit: core.LimitVersion, Missing: 1, Unit: core.UnitVersions}
	}
	if s.nextVersion == math.MaxUint64 {
		return core.Version{}, &core.NoSpaceError{Limit: core.LimitVersion, Missing: 1, Unit: core.UnitVersions}
	}
	v := core.Version{Counter: s.nextVersion}
	if v.Compare(s.versionLimit) >= 0 {
		return core.Version{}, &core.NoSpaceError{Limit: core.LimitVersion, Missing: 1, Unit: core.UnitVersions}
	}
	s.nextVersion++
	return v, nil
}

func (s *Store) nextSeqLocked() core.Seq {
	s.seq++
	return s.seq
}

// Share attaches a share tag with a byte limit and version floor.
func (s *Store) Share(tag core.ShareTag, limit int64, floor core.Version) (*Handle, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, core.ErrClosed
	}
	if tag == 0 {
		return nil, fmt.Errorf("%w: share tag zero", core.ErrInvalidSetting)
	}
	if limit < 0 {
		return nil, core.ErrInvalidSetting
	}
	if floor.Epoch != 0 {
		return nil, fmt.Errorf("%w: version floor carries non-zero epoch %d", core.ErrUnknownFormat, floor.Epoch)
	}
	if floor.Counter >= s.nextVersion {
		s.nextVersion = floor.Counter
	}
	if s.versionLimit == (core.Version{}) {
		// A floor above the limit is the caller's to raise the limit over;
		// keep the floor as the next version.
	}
	sh := s.shares[tag]
	if sh == nil {
		sh = &shareState{tag: tag}
		s.shares[tag] = sh
	}
	sh.limit = limit
	return &Handle{s: s, tag: tag}, nil
}

// Stats returns the store's current figures.
func (s *Store) Stats() Stats {
	s.mu.Lock()
	defer s.mu.Unlock()
	var held, retained, allocated, headerEntries int64
	for _, sl := range s.slices {
		allocated += sl.recordBytes()
		if sl.refs > 0 {
			held += sl.payloadBytes()
		} else if sl.retained {
			retained += sl.payloadBytes()
		}
	}
	if s.hlog != nil {
		for _, e := range s.hlog.entries {
			if !e.dead {
				headerEntries++
			}
		}
	}
	return Stats{
		Seq:            s.seq,
		NextVersion:    core.Version{Counter: s.nextVersion},
		Slices:         int64(len(s.slices)),
		AllocatedBytes: allocated,
		HeldBytes:      held,
		RetainedBytes:  retained,
		HeaderEntries:  headerEntries,
		HeaderBytes:    s.headerLogBytesLocked(),
		ReserveUsed:    s.reserveUsed,
	}
}

func (s *Store) headerLogBytesLocked() int64 {
	if s.hlog == nil {
		return 0
	}
	return s.hlog.off
}

func (s *Store) sliceName(no uint64) string {
	return fmt.Sprintf("%s%016d%s", sliceNamePrefix, no, sliceNameSuffix)
}

func parseSliceName(name string) (uint64, bool) {
	if !strings.HasPrefix(name, sliceNamePrefix) || !strings.HasSuffix(name, sliceNameSuffix) {
		return 0, false
	}
	raw := strings.TrimSuffix(strings.TrimPrefix(name, sliceNamePrefix), sliceNameSuffix)
	if len(raw) != 16 {
		return 0, false
	}
	n, err := strconv.ParseUint(raw, 10, 64)
	if err != nil || n == 0 {
		return 0, false
	}
	return n, true
}

func (s *Store) fileLocked(id core.FileID, tag core.ShareTag) (*fileState, error) {
	f := s.files[id]
	if f == nil {
		f = &fileState{id: id, tag: tag}
		s.files[id] = f
		return f, nil
	}
	if f.tag != tag {
		return nil, &core.OtherShareError{File: id, Tag: tag, Owner: f.tag}
	}
	return f, nil
}

func (s *Store) shareBytesLocked(tag core.ShareTag) int64 {
	var total int64
	for _, sl := range s.slices {
		if sl.hdr.Tag == tag {
			total += sl.recordBytes()
		}
	}
	return total
}

func (s *Store) totalSliceBytesLocked() int64 {
	var total int64
	for _, sl := range s.slices {
		total += sl.recordBytes()
	}
	return total
}

// admitSliceLocked checks capacity for a new slice file against the share's
// limit and the journal's maximum.
func (s *Store) admitSliceLocked(tag core.ShareTag, n int64) error {
	if n < 0 {
		return core.ErrInvalidExtent
	}
	if sh := s.shares[tag]; sh != nil && sh.limit > 0 {
		if over := s.shareBytesLocked(tag) + n - sh.limit; over > 0 {
			return &core.NoSpaceError{Limit: core.LimitShare, Missing: over, Unit: core.UnitBytes}
		}
	}
	if s.settings.MaxBytes > 0 {
		if over := s.totalSliceBytesLocked() + n - s.settings.MaxBytes; over > 0 {
			return &core.NoSpaceError{Limit: core.LimitJournal, Missing: over, Unit: core.UnitBytes}
		}
	}
	return nil
}

func (s *Store) writeSliceFileLocked(sl *sliceFile, payload []byte) error {
	f, err := s.fs.Create(sl.name)
	if err != nil {
		return err
	}
	hdr := make([]byte, sliceHeaderSize)
	if err := encodeSliceHeader(hdr, s.identity, sl.hdr); err != nil {
		_ = f.Close()
		_ = s.fs.Remove(sl.name)
		return err
	}
	if _, err := f.WriteAt(hdr, 0); err != nil {
		_ = f.Close()
		_ = s.fs.Remove(sl.name)
		return err
	}
	if len(payload) > 0 {
		if _, err := f.WriteAt(payload, sliceHeaderSize); err != nil {
			_ = f.Close()
			_ = s.fs.Remove(sl.name)
			return err
		}
	}
	if err := f.Close(); err != nil {
		_ = s.fs.Remove(sl.name)
		return err
	}
	return nil
}

func (s *Store) newSliceLocked(kind format.Kind, tag core.ShareTag, id core.FileID, off int64, payload []byte, seq core.Seq, version core.Version, suspend uint8, mtime int64) (*sliceFile, error) {
	if off < 0 || int64(len(payload)) < 0 || off > math.MaxInt64-int64(len(payload)) {
		return nil, core.ErrInvalidExtent
	}
	if version.Epoch != 0 {
		return nil, fmt.Errorf("%w: slice version carries non-zero epoch %d", core.ErrUnknownFormat, version.Epoch)
	}
	if err := s.admitSliceLocked(tag, sliceHeaderSize+int64(len(payload))); err != nil {
		return nil, err
	}
	no := s.sliceNo + 1
	sl := &sliceFile{
		no:   no,
		name: s.sliceName(no),
		hdr: sliceHeader{
			Kind:    kind,
			File:    id,
			Off:     off,
			Len:     int64(len(payload)),
			Seq:     seq,
			Version: version,
			Tag:     tag,
			Suspend: suspend,
			MTime:   mtime,
			Payload: crc32c(payload),
		},
	}
	if err := s.writeSliceFileLocked(sl, payload); err != nil {
		return nil, err
	}
	s.sliceNo = no
	s.slices[sl.name] = sl
	return sl, nil
}

// appendHeaderLocked encodes and durably appends one header-log entry. The
// entry's checksum covers its bytes; a torn append leaves a tail recovery
// cuts. It enforces the headroom bound, compacting dead entries first.
func (s *Store) appendHeaderLocked(e headerEntry) (*headerEntry, error) {
	if e.Kind == format.KindWrite || e.Kind == format.KindFill || e.Kind == 0 || e.Kind > format.KindReconciled {
		return nil, fmt.Errorf("staging: kind %d is not a header-log kind", uint8(e.Kind))
	}
	if e.Version.Epoch != 0 {
		return nil, fmt.Errorf("%w: header entry version carries non-zero epoch %d", core.ErrUnknownFormat, e.Version.Epoch)
	}
	if e.Seq == 0 {
		e.Seq = s.nextSeqLocked()
	} else if e.Seq > s.seq {
		s.seq = e.Seq
	}
	if e.Version.Counter > s.nextVersion {
		s.nextVersion = e.Version.Counter
	}
	buf := make([]byte, headerEntrySize)
	if err := encodeHeaderEntry(buf, s.identity, e); err != nil {
		return nil, err
	}
	oldOff := s.hlog.off
	if _, err := s.hlog.file.WriteAt(buf, oldOff); err != nil {
		return nil, err
	}
	if err := s.hlog.file.Sync(); err != nil {
		// A failed header-log sync leaves bytes that may verify; truncate the
		// tail back so a reopen does not attach an append the caller was told
		// failed.
		_ = s.hlog.file.Truncate(oldOff)
		_ = s.hlog.file.Sync()
		return nil, err
	}
	s.hlog.off = oldOff + headerEntrySize
	cp := e
	s.hlog.entries = append(s.hlog.entries, &cp)
	live := 0
	for _, entry := range s.hlog.entries {
		if !entry.dead {
			live++
		}
	}
	if int64(live) > s.settings.HeadroomRecords {
		s.markDeadLocked()
		live = 0
		for _, entry := range s.hlog.entries {
			if !entry.dead {
				live++
			}
		}
		if int64(live) > s.settings.HeadroomRecords {
			s.hlog.entries = s.hlog.entries[:len(s.hlog.entries)-1]
			s.hlog.off = oldOff
			_ = s.hlog.file.Truncate(oldOff)
			_ = s.hlog.file.Sync()
			return nil, &core.NoSpaceError{Limit: core.LimitHeadroom, Missing: 1, Unit: core.UnitEntries}
		}
		if err := s.compactHeaderLogLocked(); err != nil {
			return nil, err
		}
	}
	return &cp, nil
}

// markDeadLocked marks entries whose live effect is gone and reports whether
// it marked any new one.
func (s *Store) markDeadLocked() bool {
	changed := false
	for _, e := range s.hlog.entries {
		if e.dead || !s.entryDeadLocked(e) {
			continue
		}
		e.dead = true
		changed = true
	}
	return changed
}

// entryDeadLocked applies the header log's drop rule (RFC 1 §7.2): an entry
// is dead once the state it decides carries no record it could still affect.
func (s *Store) entryDeadLocked(e *headerEntry) bool {
	switch e.Kind {
	case format.KindRelease, format.KindTruncate, format.KindDeallocate, format.KindDelete, format.KindCloneTarget, format.KindLoss:
		// A removal or loss marker is live while any slice of its file with
		// a lower version remains.
		return !s.fileHasSliceBelowLocked(e.File, e.Version, core.Extent{Off: e.Off, Len: e.Len}, e.Kind == format.KindDelete || e.Kind == format.KindTruncate)
	case format.KindOffloaded:
		return !s.fileHasSliceBelowLocked(e.File, e.Version, core.Extent{Off: e.Off, Len: e.Len}, false)
	case format.KindUnmark:
		return !s.fileHasSliceBelowLocked(e.File, e.Version, core.Extent{Off: e.Off, Len: e.Len}, false)
	case format.KindHold:
		if len(e.Body) != 8 {
			return true
		}
		cut, err := decodeCutBody(e.Body)
		if err != nil {
			return true
		}
		_, ok := s.holds[cut]
		return !ok
	case format.KindUnhold:
		if len(e.Body) != 8 {
			return true
		}
		cut, err := decodeCutBody(e.Body)
		if err != nil {
			return true
		}
		for _, o := range s.hlog.entries {
			if o.Kind == format.KindHold && !o.dead && len(o.Body) == 8 {
				if ocut, oerr := decodeCutBody(o.Body); oerr == nil && ocut == cut {
					return false
				}
			}
		}
		return true
	case format.KindStamp:
		return !s.fileHasSliceBelowLocked(e.File, e.Version, core.Extent{Off: e.Off, Len: e.Len}, false)
	case format.KindForget:
		return !s.tagHasSliceLocked(core.ShareTag(e.Tag))
	case format.KindReconcile:
		for _, o := range s.hlog.entries {
			if !o.dead && o.Kind == format.KindReconciled && o.Seq > e.Seq {
				return true
			}
		}
		return false
	case format.KindReconciled:
		for _, o := range s.hlog.entries {
			if !o.dead && o.Kind == format.KindReconcile && o.Seq < e.Seq {
				return false
			}
		}
		return true
	}
	return false
}

func (s *Store) fileHasSliceBelowLocked(id core.FileID, v core.Version, ext core.Extent, wholeFile bool) bool {
	for _, sl := range s.slices {
		if sl.hdr.File != id || sl.hdr.Version.Compare(v) >= 0 {
			continue
		}
		if wholeFile {
			return true
		}
		if ext.Len <= 0 {
			continue
		}
		if sl.hdr.Off < ext.Off+ext.Len && ext.Off < sl.hdr.Off+sl.hdr.Len {
			return true
		}
	}
	return false
}

func (s *Store) tagHasSliceLocked(tag core.ShareTag) bool {
	for _, sl := range s.slices {
		if sl.hdr.Tag == tag {
			return true
		}
	}
	return false
}

// compactHeaderLogLocked rewrites the header log with only its live entries,
// under a temporary name and a durable rename.
//
// ponytail: compaction runs inline under the store lock when the headroom
// bound is reached. Upgrade to a background compaction if a write-heavy
// header-log workload shows the rewrite in its tail latency.
func (s *Store) compactHeaderLogLocked() error {
	live := make([]*headerEntry, 0, len(s.hlog.entries))
	for _, e := range s.hlog.entries {
		if !e.dead {
			live = append(live, e)
		}
	}
	if err := s.hlog.file.Close(); err != nil {
		return err
	}
	s.hlog.file = nil
	tmp, err := s.fs.Create(headerLogTempName)
	if err != nil {
		return err
	}
	buf := make([]byte, headerEntrySize)
	var off int64
	for _, e := range live {
		if err := encodeHeaderEntry(buf, s.identity, *e); err != nil {
			_ = tmp.Close()
			_ = s.fs.Remove(headerLogTempName)
			return err
		}
		if _, err := tmp.WriteAt(buf, off); err != nil {
			_ = tmp.Close()
			_ = s.fs.Remove(headerLogTempName)
			return err
		}
		off += headerEntrySize
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		_ = s.fs.Remove(headerLogTempName)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = s.fs.Remove(headerLogTempName)
		return err
	}
	if err := s.fs.Rename(headerLogTempName, headerLogName); err != nil {
		_ = s.fs.Remove(headerLogTempName)
		return err
	}
	if err := s.fs.SyncDir(); err != nil {
		return err
	}
	f, err := s.fs.Open(headerLogName)
	if err != nil {
		return err
	}
	s.hlog.file = f
	s.hlog.off = off
	s.hlog.entries = live
	return nil
}

// unlinkSliceLocked removes one slice file from the directory and the maps.
// The caller must ensure nothing references it.
func (s *Store) unlinkSliceLocked(sl *sliceFile) {
	_ = s.fs.Remove(sl.name)
	delete(s.slices, sl.name)
	if sl.pending {
		sl.pending = false
	}
}

// maybeUnlinkLocked unlinks a slice with no live reference, not retained and
// not offered.
func (s *Store) maybeUnlinkLocked(sl *sliceFile) {
	if sl.refs > 0 || sl.retained || sl.offered > 0 || sl.pending {
		return
	}
	for _, p := range s.pending {
		if p.sl == sl {
			return
		}
	}
	s.unlinkSliceLocked(sl)
}

// updateRetainedLocked recomputes a slice's retained flag from the active
// holds' marks.
func (s *Store) updateRetainedLocked(sl *sliceFile) {
	keep := false
	for _, marks := range s.holds {
		if v, ok := marks[sl.hdr.File]; ok && sl.hdr.Version.Compare(v) <= 0 {
			keep = true
			break
		}
	}
	sl.retained = keep
}

// refreshRetainedLocked recomputes retained flags over every slice.
func (s *Store) refreshRetainedLocked() {
	for _, sl := range s.slices {
		s.updateRetainedLocked(sl)
	}
}

// collectSliceRefsLocked walks one file's tree and returns the intervals
// pointing at sl, in offset order.
func (s *Store) collectSliceRefsLocked(f *fileState, sl *sliceFile) []interval {
	var out []interval
	f.tree.forEach(func(iv interval) {
		if iv.sl == sl {
			out = append(out, iv)
		}
	})
	return out
}

// rewritePartialLocked rewrites the still-referenced parts of sl into new
// slice files and points the tree at them, then unlinks sl. It charges the
// repack reserve for the new bytes until sl is unlinked.
func (s *Store) rewritePartialLocked(f *fileState, sl *sliceFile) error {
	if sl.offered > 0 {
		return nil
	}
	refs := s.collectSliceRefsLocked(f, sl)
	if len(refs) == 0 {
		s.maybeUnlinkLocked(sl)
		return nil
	}
	// Merge adjacent intervals of this slice into runs.
	runs := make([]interval, 0, len(refs))
	for _, iv := range refs {
		if n := len(runs); n > 0 && runs[n-1].end == iv.start {
			runs[n-1].end = iv.end
		} else {
			runs = append(runs, iv)
		}
	}
	// Whole slice still referenced: nothing to rewrite.
	if len(runs) == 1 && runs[0].start == sl.hdr.Off && runs[0].end == sl.hdr.Off+sl.hdr.Len {
		return nil
	}
	// Read the payload once and verify its checksum.
	data, err := s.readSlicePayloadLocked(sl)
	if err != nil {
		return err
	}
	var charge int64
	for _, r := range runs {
		charge += sliceHeaderSize + (r.end - r.start)
	}
	if s.reserveUsed+charge > s.settings.RepackReserve {
		return &core.NoSpaceError{Limit: core.LimitJournal, Missing: charge - (s.settings.RepackReserve - s.reserveUsed), Unit: core.UnitBytes}
	}
	s.reserveUsed += charge
	newSlices := make([]*sliceFile, 0, len(runs))
	for _, r := range runs {
		part := data[r.start-sl.hdr.Off : r.end-sl.hdr.Off]
		hdr := sl.hdr
		hdr.Off = r.start
		hdr.Len = int64(len(part))
		hdr.Payload = crc32c(part)
		no := s.sliceNo + 1
		nsl := &sliceFile{no: no, name: s.sliceName(no), hdr: hdr}
		if err := s.writeSliceFileLocked(nsl, part); err != nil {
			for _, created := range newSlices {
				s.unlinkSliceLocked(created)
			}
			s.reserveUsed -= charge
			return err
		}
		s.sliceNo = no
		s.slices[nsl.name] = nsl
		newSlices = append(newSlices, nsl)
	}
	// Make the new slices and their directory entries durable before the
	// source leaves: the source is the only copy until then.
	for _, nsl := range newSlices {
		fh, err := s.fs.Open(nsl.name)
		if err != nil {
			return err
		}
		serr := fh.Sync()
		cerr := fh.Close()
		if serr != nil {
			return serr
		}
		if cerr != nil {
			return cerr
		}
	}
	if err := s.fs.SyncDir(); err != nil {
		return err
	}
	// Repoint the tree's intervals at the new slices.
	for i, r := range runs {
		f.tree.root, _ = f.tree.removeRange(f.tree.root, r.start, r.end)
		f.tree.root = f.tree.insertRaw(f.tree.root, interval{start: r.start, end: r.end, sl: newSlices[i]})
	}
	s.unlinkSliceLocked(sl)
	s.reserveUsed -= charge
	if s.reserveUsed < 0 {
		s.reserveUsed = 0
	}
	return nil
}

// readSlicePayloadLocked reads and verifies a slice file's whole payload.
func (s *Store) readSlicePayloadLocked(sl *sliceFile) ([]byte, error) {
	fh, err := s.fs.Open(sl.name)
	if err != nil {
		return nil, err
	}
	defer func() { _ = fh.Close() }()
	data := make([]byte, sl.hdr.Len)
	if sl.hdr.Len > 0 {
		n, rerr := fh.ReadAt(data, sliceHeaderSize)
		if rerr != nil && !errors.Is(rerr, io.EOF) {
			return nil, rerr
		}
		if int64(n) != sl.hdr.Len {
			return nil, fmt.Errorf("%w: slice %s payload is %d bytes, want %d", core.ErrCorrupt, sl.name, n, sl.hdr.Len)
		}
	}
	if crc32c(data) != sl.hdr.Payload {
		return nil, fmt.Errorf("%w: slice %s payload checksum 0x%08x, want 0x%08x", core.ErrCorrupt, sl.name, crc32c(data), sl.hdr.Payload)
	}
	return data, nil
}

// dropRangeLocked removes [start,end) from file f, reporting whether a
// removal is needed to keep order safe. It returns the intervals dropped.
func (s *Store) dropRangeLocked(f *fileState, start, end int64) []interval {
	if start >= end {
		return nil
	}
	root, dropped := f.tree.removeRange(f.tree.root, start, end)
	f.tree.root = root
	return dropped
}

// affectedSlices returns the unique slice files named by dropped intervals.
func affectedSlices(dropped []interval) []*sliceFile {
	seen := make(map[*sliceFile]bool)
	var out []*sliceFile
	for _, iv := range dropped {
		if seen[iv.sl] {
			continue
		}
		seen[iv.sl] = true
		out = append(out, iv.sl)
	}
	return out
}

// settleDroppedLocked reclaims slices a durable removal left unheld: whole
// slices are unlinked, and a slice still holding part of its bytes is
// rewritten whole-record-only into a new slice.
func (s *Store) settleDroppedLocked(f *fileState, dropped []interval) error {
	for _, sl := range affectedSlices(dropped) {
		if _, ok := s.slices[sl.name]; !ok {
			continue
		}
		if sl.refs == 0 {
			s.maybeUnlinkLocked(sl)
			continue
		}
		if err := s.rewritePartialLocked(f, sl); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) syncMarksLocked(ids []core.FileID) []core.SyncMark {
	marks := make([]core.SyncMark, 0, len(ids))
	for _, id := range ids {
		marks = append(marks, core.SyncMark{Sequence: uint64(s.fileLastSeqLocked(id))})
	}
	return marks
}

func (s *Store) fileLastSeqLocked(id core.FileID) core.Seq {
	var seq core.Seq
	for _, sl := range s.slices {
		if sl.hdr.File == id && sl.hdr.Seq > seq {
			seq = sl.hdr.Seq
		}
	}
	for _, e := range s.hlog.entries {
		if e.File == id && e.Seq > seq {
			seq = e.Seq
		}
	}
	return seq
}

// removeSliceFileLocked removes an uncommitted slice file from the directory
// and the maps.
func (s *Store) removeSliceFileLocked(sl *sliceFile) {
	_ = s.fs.Remove(sl.name)
	delete(s.slices, sl.name)
}
