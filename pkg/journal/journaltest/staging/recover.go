package staging

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sort"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
)

// recover rebuilds a store from the directory alone: the format file names
// the journal, the header log replays its fixed-size entries up to the first
// torn one (which is truncated away), the slice files are verified whole and
// rebuilt into per-file views, then both streams replay in sequence order.
func (s *Store) recover(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	hf, err := s.fs.Open(headerLogName)
	if err != nil {
		if errors.Is(err, core.ErrClosed) {
			return err
		}
		return err
	}
	s.hlog = &headerLog{file: hf}
	buf := make([]byte, headerEntrySize)
	var off int64
	for {
		n, rerr := hf.ReadAt(buf, off)
		if rerr != nil && !errors.Is(rerr, io.EOF) {
			return rerr
		}
		if n == 0 {
			break
		}
		if n < headerEntrySize {
			if err := hf.Truncate(off); err != nil {
				return err
			}
			if err := hf.Sync(); err != nil {
				return err
			}
			break
		}
		e, derr := decodeHeaderEntry(buf, s.identity)
		if derr != nil {
			if err := hf.Truncate(off); err != nil {
				return err
			}
			if err := hf.Sync(); err != nil {
				return err
			}
			break
		}
		cp := e
		s.hlog.entries = append(s.hlog.entries, &cp)
		off += headerEntrySize
		if e.Seq > s.seq {
			s.seq = e.Seq
		}
		if e.Version.Counter >= s.nextVersion {
			s.nextVersion = e.Version.Counter + 1
		}
	}
	s.hlog.off = off

	names, err := s.fs.List()
	if err != nil {
		return err
	}
	for _, name := range names {
		no, ok := parseSliceName(name)
		if !ok {
			continue
		}
		sl, ok, err := s.loadSliceFileLocked(name, no)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		if no > s.sliceNo {
			s.sliceNo = no
		}
		if sl.hdr.Seq > s.seq {
			s.seq = sl.hdr.Seq
		}
		if sl.hdr.Version.Counter >= s.nextVersion {
			s.nextVersion = sl.hdr.Version.Counter + 1
		}
		s.slices[sl.name] = sl
	}

	events := make([]recoverEvent, 0, len(s.hlog.entries)+len(s.slices))
	for _, e := range s.hlog.entries {
		events = append(events, recoverEvent{seq: e.Seq, e: e})
	}
	for _, sl := range s.slices {
		events = append(events, recoverEvent{seq: sl.hdr.Seq, order: sl.no, sl: sl})
	}
	// Sort by sequence; order breaks ties between copies sharing a sequence
	// number, and entries (order zero) precede slices at a tie.
	sort.SliceStable(events, func(i, j int) bool { return eventLess(events[i], events[j]) })
	for _, ev := range events {
		if ev.sl != nil {
			s.applyContentLocked(ev.sl)
			continue
		}
		if err := s.applyEntryLocked(ev.e, false); err != nil {
			return err
		}
	}
	s.refreshRetainedLocked()
	s.markDeadLocked()

	removed := false
	for _, sl := range s.slices {
		if sl.refs == 0 && !sl.retained && sl.offered == 0 {
			s.unlinkSliceLocked(sl)
			removed = true
		}
	}
	if removed {
		_ = s.fs.SyncDir()
	}
	return nil
}

type recoverEvent struct {
	seq   core.Seq
	order uint64
	e     *headerEntry
	sl    *sliceFile
}

func eventLess(a, b recoverEvent) bool {
	if a.seq != b.seq {
		return a.seq < b.seq
	}
	return a.order < b.order
}

// loadSliceFileLocked reads and verifies one slice file. A torn or corrupt
// file is removed from the directory and reported as not loaded; a file whose
// header names another journal is left alone and not loaded.
func (s *Store) loadSliceFileLocked(name string, no uint64) (*sliceFile, bool, error) {
	fh, err := s.fs.Open(name)
	if err != nil {
		if errors.Is(err, core.ErrClosed) {
			return nil, false, err
		}
		return nil, false, err
	}
	size, serr := fh.Size()
	if serr != nil {
		_ = fh.Close()
		return nil, false, serr
	}
	if size < sliceHeaderSize {
		_ = fh.Close()
		_ = s.fs.Remove(name)
		return nil, false, nil
	}
	hdrBuf := make([]byte, sliceHeaderSize)
	n, rerr := fh.ReadAt(hdrBuf, 0)
	if rerr != nil && !errors.Is(rerr, io.EOF) {
		_ = fh.Close()
		return nil, false, rerr
	}
	if n < sliceHeaderSize {
		_ = fh.Close()
		_ = s.fs.Remove(name)
		return nil, false, nil
	}
	hdr, derr := decodeSliceHeader(hdrBuf, s.identity)
	if derr != nil {
		_ = fh.Close()
		if errors.Is(derr, core.ErrUnknownFormat) {
			return nil, false, derr
		}
		_ = s.fs.Remove(name)
		return nil, false, nil
	}
	if size != sliceHeaderSize+hdr.Len {
		_ = fh.Close()
		_ = s.fs.Remove(name)
		return nil, false, nil
	}
	payload := make([]byte, hdr.Len)
	if hdr.Len > 0 {
		pn, perr := fh.ReadAt(payload, sliceHeaderSize)
		if perr != nil && !errors.Is(perr, io.EOF) {
			_ = fh.Close()
			return nil, false, perr
		}
		if int64(pn) != hdr.Len || crc32c(payload) != hdr.Payload {
			_ = fh.Close()
			_ = s.fs.Remove(name)
			return nil, false, nil
		}
	}
	if err := fh.Close(); err != nil {
		return nil, false, err
	}
	return &sliceFile{no: no, name: name, hdr: hdr, synced: true}, true, nil
}

// applyContentLocked inserts one recovered content record into its file's
// view, replacing the range it covers.
func (s *Store) applyContentLocked(sl *sliceFile) {
	f := s.files[sl.hdr.File]
	if f == nil {
		f = &fileState{id: sl.hdr.File, tag: sl.hdr.Tag}
		s.files[sl.hdr.File] = f
	}
	start, end := sl.hdr.Off, sl.hdr.Off+sl.hdr.Len
	if start < end {
		f.tree.root, _ = f.tree.insert(f.tree.root, interval{start: start, end: end, sl: sl})
	}
	if sl.hdr.Version.Compare(f.changeVersion) > 0 {
		f.changeVersion = sl.hdr.Version
	}
}

// applyEntryLocked replays one header-log entry's effect. live is true when a
// running store applies a record appended through another path; recovery
// passes false and reclaims afterwards.
func (s *Store) applyEntryLocked(e *headerEntry, live bool) error {
	switch e.Kind {
	case format.KindRelease:
		if f := s.files[e.File]; f != nil && e.Len > 0 {
			dropped := s.dropRangeLocked(f, e.Off, e.Off+e.Len)
			if live {
				if err := s.settleDroppedLocked(f, dropped); err != nil {
					return err
				}
			}
		}
	case format.KindTruncate:
		if f := s.files[e.File]; f != nil {
			dropped := s.dropRangeLocked(f, e.Off, f.tree.maxEnd())
			if live {
				if err := s.settleDroppedLocked(f, dropped); err != nil {
					return err
				}
			}
		}
	case format.KindDeallocate:
		if f := s.files[e.File]; f != nil && e.Len > 0 {
			dropped := s.dropRangeLocked(f, e.Off, e.Off+e.Len)
			if live {
				if err := s.settleDroppedLocked(f, dropped); err != nil {
					return err
				}
			}
		}
	case format.KindDelete:
		if f := s.files[e.File]; f != nil {
			f.tree.root, _ = f.tree.removeRange(f.tree.root, 0, f.tree.maxEnd()+1)
		}
	case format.KindCloneTarget:
		if f := s.files[e.File]; f != nil && e.Len > 0 {
			dropped := s.dropRangeLocked(f, e.Off, e.Off+e.Len)
			if live {
				if err := s.settleDroppedLocked(f, dropped); err != nil {
					return err
				}
			}
		}
	case format.KindLoss:
		droppedSeq, _, derr := decodeLossBody(e.Body)
		if derr != nil {
			return derr
		}
		if f := s.files[e.File]; f != nil {
			// Drop the named slice's range and mask the extent.
			var dropped []interval
			for _, sl := range s.slices {
				if sl.hdr.File != e.File || sl.hdr.Seq != droppedSeq {
					continue
				}
				if ivs := s.collectSliceRefsLocked(f, sl); len(ivs) > 0 {
					for _, iv := range ivs {
						d := s.dropRangeLocked(f, iv.start, iv.end)
						dropped = append(dropped, d...)
					}
				}
			}
			if live {
				if err := s.settleDroppedLocked(f, dropped); err != nil {
					return err
				}
			}
		}
	case format.KindOffloaded:
		f := s.files[e.File]
		if f == nil {
			f = &fileState{id: e.File, tag: e.Tag}
			s.files[e.File] = f
		}
		f.offloaded = append(f.offloaded, offMark{ext: core.Extent{Off: e.Off, Len: e.Len}, version: e.Version})
	case format.KindUnmark:
		if f := s.files[e.File]; f != nil {
			f.offloaded = dropOffMarks(f.offloaded, core.Extent{Off: e.Off, Len: e.Len})
		}
	case format.KindHold:
		cut, err := decodeCut(e)
		if err != nil {
			return err
		}
		m := s.holds[cut]
		if m == nil {
			m = make(map[core.FileID]core.Version)
			s.holds[cut] = m
		}
		if e.File != (core.FileID{}) {
			m[e.File] = e.Version
		}
		s.refreshRetainedLocked()
	case format.KindUnhold:
		cut, err := decodeCut(e)
		if err != nil {
			return err
		}
		delete(s.holds, cut)
		s.refreshRetainedLocked()
		if live {
			for _, sl := range s.slices {
				if sl.refs == 0 && !sl.retained && sl.offered == 0 {
					s.maybeUnlinkLocked(sl)
				}
			}
		}
	case format.KindStamp, format.KindReconcile, format.KindReconciled:
		// Marker-only kinds: their state is the log entry itself.
	case format.KindForget:
		if live {
			return s.forgetTagLocked(e.Tag)
		}
		s.forgetRecoveredLocked(e.Tag)
	}
	return nil
}

func decodeCut(e *headerEntry) (core.SnapshotCut, error) {
	if len(e.Body) != 8 {
		return 0, fmt.Errorf("%w: %s entry has a %d-byte cut body, want 8", core.ErrCorrupt, "cut", len(e.Body))
	}
	return decodeCutBody(e.Body)
}

func (s *Store) forgetRecoveredLocked(tag core.ShareTag) {
	for id, f := range s.files {
		if f.tag == tag {
			delete(s.files, id)
		}
	}
	for _, sl := range s.slices {
		if sl.hdr.Tag == tag {
			sl.refs = 0
			sl.retained = false
		}
	}
	delete(s.shares, tag)
}
