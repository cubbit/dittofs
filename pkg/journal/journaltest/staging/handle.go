package staging

import (
	"context"
	"fmt"
	"math"
	"sort"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
)

// Handle is one share's view of a Store.
type Handle struct {
	s   *Store
	tag core.ShareTag
}

// Close closes the handle. It records nothing.
func (h *Handle) Close() error {
	h.s.mu.Lock()
	defer h.s.mu.Unlock()
	if h.s.closed {
		return core.ErrClosed
	}
	return nil
}

// checkOpenLocked refuses a closed store, a cancelled call and a file of
// another share. It returns the file state when the file already exists.
func (h *Handle) checkOpenLocked(ctx context.Context, id core.FileID) (*fileState, error) {
	if h.s.closed {
		return nil, core.ErrClosed
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if f := h.s.files[id]; f != nil && f.tag != h.tag {
		return nil, &core.OtherShareError{File: id, Tag: h.tag, Owner: f.tag}
	}
	return h.s.files[id], nil
}

// WriteAt stages p at off of file id and returns the version it drew.
func (h *Handle) WriteAt(ctx context.Context, id core.FileID, off int64, p []byte, mtime int64) (core.Version, error) {
	s := h.s
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := h.checkOpenLocked(ctx, id); err != nil {
		return core.Version{}, err
	}
	if off < 0 || off > math.MaxInt64-int64(len(p)) {
		return core.Version{}, core.ErrInvalidExtent
	}
	if err := s.admitSliceLocked(h.tag, sliceHeaderSize+int64(len(p))); err != nil {
		return core.Version{}, err
	}
	v, err := s.drawVersionLocked()
	if err != nil {
		return core.Version{}, err
	}
	seq := s.nextSeqLocked()
	if len(p) == 0 {
		return v, nil
	}
	sl, err := s.newSliceLocked(format.KindWrite, h.tag, id, off, p, seq, v, 0, mtime)
	if err != nil {
		return core.Version{}, err
	}
	f, err := s.fileLocked(id, h.tag)
	if err != nil {
		return core.Version{}, err
	}
	sl.pending = true
	var removed []interval
	f.tree.root, removed = f.tree.insert(f.tree.root, interval{start: off, end: off + int64(len(p)), sl: sl})
	if v.Compare(f.changeVersion) > 0 {
		f.changeVersion = v
	}
	s.pending = append(s.pending, pendingWrite{
		sl: sl, file: f, added: []interval{{start: off, end: off + int64(len(p)), sl: sl}},
		removed: removed,
	})
	return v, nil
}

// Fill stages bytes for the missing parts of off..off+len(p). It refuses a
// fill older than the file's change version with core.ErrStaleFill.
func (h *Handle) Fill(ctx context.Context, id core.FileID, off int64, p []byte, asOf, v core.Version) error {
	s := h.s
	s.mu.Lock()
	defer s.mu.Unlock()
	f, err := h.checkOpenLocked(ctx, id)
	if err != nil {
		return err
	}
	if f != nil && asOf.Compare(f.changeVersion) < 0 {
		return core.ErrStaleFill
	}
	if off < 0 || off > math.MaxInt64-int64(len(p)) {
		return core.ErrInvalidExtent
	}
	if v.Epoch != 0 {
		return fmt.Errorf("%w: fill version carries non-zero epoch %d", core.ErrUnknownFormat, v.Epoch)
	}
	if f == nil {
		f = &fileState{id: id, tag: h.tag}
		// Validate before creating the state; a zero-gap fill on a missing
		// file is the whole range missing.
	}
	start, end := off, off+int64(len(p))
	gaps := missingRanges(f, start, end)
	if len(gaps) == 0 {
		return nil
	}
	if err := s.admitSliceLocked(h.tag, sliceHeaderSize+int64(len(p))); err != nil {
		return err
	}
	seq := s.nextSeqLocked()
	sl, err := s.newSliceLocked(format.KindFill, h.tag, id, off, p, seq, v, 0, 0)
	if err != nil {
		return err
	}
	if _, ok := s.files[id]; !ok {
		s.files[id] = f
	}
	sl.pending = true
	removedByGap := make([][]interval, 0, len(gaps))
	added := make([]interval, 0, len(gaps))
	for _, g := range gaps {
		var rem []interval
		f.tree.root, rem = f.tree.insert(f.tree.root, interval{start: g.start, end: g.end, sl: sl})
		removedByGap = append(removedByGap, rem)
		added = append(added, interval{start: g.start, end: g.end, sl: sl})
	}
	var removed []interval
	for _, r := range removedByGap {
		removed = append(removed, r...)
	}
	// A fill is older than newer writes: it only fills holes, so no removed
	// interval should exist; put any back defensively.
	if len(removed) > 0 {
		for _, iv := range removed {
			f.tree.root = f.tree.insertRaw(f.tree.root, iv)
		}
		removed = nil
	}
	s.pending = append(s.pending, pendingWrite{sl: sl, file: f, added: added})
	return nil
}

// missingRanges answers the subranges of [start,end) no interval covers.
func missingRanges(f *fileState, start, end int64) []interval {
	var covers []interval
	f.tree.forEach(func(iv interval) {
		if iv.end <= start || iv.start >= end {
			return
		}
		s := max(iv.start, start)
		e := min(iv.end, end)
		if s < e {
			covers = append(covers, interval{start: s, end: e})
		}
	})
	if len(covers) == 0 {
		return []interval{{start: start, end: end}}
	}
	sort.Slice(covers, func(i, j int) bool { return covers[i].start < covers[j].start })
	var gaps []interval
	pos := start
	for _, c := range covers {
		if c.start > pos {
			gaps = append(gaps, interval{start: pos, end: c.start})
		}
		if c.end > pos {
			pos = c.end
		}
	}
	if pos < end {
		gaps = append(gaps, interval{start: pos, end: end})
	}
	return gaps
}

// Sync makes every pending slice durable: one file sync per slice and one
// directory sync per new slice, then drops the slices its writes superseded.
// A failed window drops its unsynced slices, restores the previous view, and
// reports the failure once to each file it covered.
func (h *Handle) Sync(ctx context.Context, ids ...core.FileID) ([]core.SyncMark, error) {
	s := h.s
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, core.ErrClosed
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var reportErr error
	for _, id := range ids {
		if err := s.failed[id]; err != nil {
			delete(s.failed, id)
			if reportErr == nil {
				reportErr = err
			}
		}
	}
	if reportErr != nil {
		return nil, reportErr
	}
	return s.syncPendingLocked(ids)
}

func (s *Store) syncPendingLocked(ids []core.FileID) ([]core.SyncMark, error) {
	if len(s.pending) == 0 {
		return s.syncMarksLocked(ids), nil
	}
	// Every pending slice takes its own file sync; a new directory entry
	// takes its own directory sync, the shape's cost.
	seen := make(map[*sliceFile]bool)
	var slices []*sliceFile
	affected := make(map[core.FileID]bool)
	for i := range s.pending {
		p := &s.pending[i]
		affected[p.file.id] = true
		if !seen[p.sl] {
			seen[p.sl] = true
			slices = append(slices, p.sl)
		}
	}
	sort.Slice(slices, func(i, j int) bool { return slices[i].no < slices[j].no })
	var syncErr error
	for _, sl := range slices {
		fh, err := s.fs.Open(sl.name)
		if err != nil {
			syncErr = err
			break
		}
		serr := fh.Sync()
		cerr := fh.Close()
		if serr != nil {
			syncErr = serr
			break
		}
		if cerr != nil {
			syncErr = cerr
			break
		}
	}
	if syncErr == nil {
		for range slices {
			if err := s.fs.SyncDir(); err != nil {
				syncErr = err
				break
			}
		}
	}
	if syncErr != nil {
		err := s.failWindowLocked(syncErr, ids, affected)
		return nil, err
	}
	for i := range s.pending {
		p := &s.pending[i]
		p.sl.pending = false
		p.sl.synced = true
	}
	// Drop or rewrite the slices the synced writes superseded: a slice with
	// nothing left is unlinked, and one still holding part of its bytes is
	// rewritten whole-record-only into a new slice.
	for i := range s.pending {
		p := &s.pending[i]
		for _, iv := range p.removed {
			sl := iv.sl
			if _, ok := s.slices[sl.name]; !ok {
				continue
			}
			if sl.refs == 0 {
				s.maybeUnlinkLocked(sl)
				continue
			}
			_ = s.rewritePartialLocked(p.file, sl)
		}
	}
	s.pending = nil
	return s.syncMarksLocked(ids), nil
}

// failWindowLocked undoes every pending write in reverse order, removes the
// uncommitted slices, records the failure for each affected file not named by
// the caller, and returns a SyncError naming the window.
func (s *Store) failWindowLocked(cause error, named []core.FileID, affected map[core.FileID]bool) error {
	for i := len(s.pending) - 1; i >= 0; i-- {
		p := &s.pending[i]
		for _, add := range p.added {
			p.file.tree.root, _ = p.file.tree.removeRange(p.file.tree.root, add.start, add.end)
		}
		for _, iv := range p.removed {
			p.file.tree.root = p.file.tree.insertRaw(p.file.tree.root, iv)
		}
		p.sl.pending = false
		s.removeSliceFileLocked(p.sl)
	}
	files := make([]core.FileID, 0, len(affected))
	for id := range affected {
		files = append(files, id)
	}
	sort.Slice(files, func(i, j int) bool { return fmt.Sprint(files[i].Bytes()) < fmt.Sprint(files[j].Bytes()) })
	namedSet := make(map[core.FileID]bool, len(named))
	for _, id := range named {
		namedSet[id] = true
	}
	syncErr := &core.SyncError{Files: files, Err: cause}
	for _, id := range files {
		if !namedSet[id] {
			s.failed[id] = syncErr
		}
		if f := s.files[id]; f != nil {
			s.recomputeChangeVersionLocked(f)
		}
	}
	s.pending = nil
	_ = s.fs.SyncDir()
	return syncErr
}

func (s *Store) recomputeChangeVersionLocked(f *fileState) {
	var v core.Version
	f.tree.forEach(func(iv interval) {
		if iv.sl.hdr.Version.Compare(v) > 0 {
			v = iv.sl.hdr.Version
		}
	})
	f.changeVersion = v
}

// ReadAt fills p from the extents the journal holds, leaving missing ranges
// untouched and reporting them exactly.
func (h *Handle) ReadAt(ctx context.Context, id core.FileID, off int64, p []byte) (n int, missing []core.Extent, held []core.Held, asOf core.Version, err error) {
	s := h.s
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, cerr := h.checkOpenLocked(ctx, id); cerr != nil {
		return 0, nil, nil, core.Version{}, cerr
	}
	f := s.files[id]
	if f == nil {
		if len(p) > 0 {
			missing = []core.Extent{{Off: off, Len: int64(len(p))}}
		}
		return 0, missing, nil, core.Version{}, nil
	}
	if off < 0 {
		return 0, nil, nil, core.Version{}, core.ErrInvalidExtent
	}
	asOf = f.changeVersion
	var cacheName string
	var cacheData []byte
	readFrom := func(sl *sliceFile) ([]byte, error) {
		if cacheName == sl.name && cacheData != nil {
			return cacheData, nil
		}
		data, rerr := s.readSlicePayloadLocked(sl)
		if rerr != nil {
			return nil, rerr
		}
		cacheName, cacheData = sl.name, data
		return data, nil
	}
	for done := 0; done < len(p); {
		cur := off + int64(done)
		iv := f.tree.find(cur)
		if iv == nil {
			// Missing run until the next interval or the end.
			runEnd := off + int64(len(p))
			f.tree.forEach(func(next interval) {
				if next.start > cur && next.start < runEnd {
					runEnd = next.start
				}
			})
			missing = append(missing, core.Extent{Off: cur, Len: runEnd - cur})
			done += int(runEnd - cur)
			continue
		}
		runEnd := min(iv.end, off+int64(len(p)))
		data, rerr := readFrom(iv.sl)
		if rerr != nil {
			return n, missing, held, asOf, rerr
		}
		from := cur - iv.sl.hdr.Off
		to := runEnd - iv.sl.hdr.Off
		if from < 0 || to > int64(len(data)) {
			return n, missing, held, asOf, fmt.Errorf("%w: slice %s does not hold [%d,%d)", core.ErrCorrupt, iv.sl.name, cur, runEnd)
		}
		copy(p[done:done+int(runEnd-cur)], data[from:to])
		held = append(held, core.Held{Extent: core.Extent{Off: cur, Len: runEnd - cur}, Version: iv.sl.hdr.Version})
		n += int(runEnd - cur)
		done += int(runEnd - cur)
	}
	return n, missing, held, asOf, nil
}

// removalVersionError rolls a tree change back to the intervals it dropped.
func restoreDropped(f *fileState, dropped []interval) {
	for _, iv := range dropped {
		f.tree.root = f.tree.insertRaw(f.tree.root, iv)
	}
}

// rewriteCostLocked estimates the bytes a removal's partial-slice rewrites
// will copy for dropped's slices.
func (s *Store) rewriteCostLocked(f *fileState, dropped []interval) int64 {
	var cost int64
	for _, sl := range affectedSlices(dropped) {
		if _, ok := s.slices[sl.name]; !ok || sl.refs == 0 {
			continue
		}
		refs := s.collectSliceRefsLocked(f, sl)
		if len(refs) == 1 && refs[0].start == sl.hdr.Off && refs[0].end == sl.hdr.Off+sl.hdr.Len {
			continue
		}
		for _, iv := range refs {
			cost += sliceHeaderSize + (iv.end - iv.start)
		}
	}
	return cost
}

// removal applies one durable removal record: it removes a range from the
// file's view, appends the header-log entry, then reclaims its slices.
func (h *Handle) removal(ctx context.Context, kind format.Kind, id core.FileID, off, length int64, body []byte, suspend uint8) (core.Version, error) {
	s := h.s
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := h.checkOpenLocked(ctx, id); err != nil {
		return core.Version{}, err
	}
	if len(s.pending) > 0 {
		if _, err := s.syncPendingLocked(nil); err != nil {
			return core.Version{}, err
		}
	}
	v, err := s.drawVersionLocked()
	if err != nil {
		return core.Version{}, err
	}
	f, err := s.fileLocked(id, h.tag)
	if err != nil {
		return core.Version{}, err
	}
	start, end := off, off+length
	switch kind {
	case format.KindTruncate:
		start = off
		end = f.tree.maxEnd()
	case format.KindDelete:
		start = 0
		end = f.tree.maxEnd()
	case format.KindRelease:
		if length == 0 {
			return v, nil
		}
	}
	if start < end {
		dropped := s.dropRangeLocked(f, start, end)
		if cost := s.rewriteCostLocked(f, dropped); cost > s.settings.RepackReserve-s.reserveUsed {
			restoreDropped(f, dropped)
			return core.Version{}, &core.NoSpaceError{Limit: core.LimitJournal, Missing: cost - (s.settings.RepackReserve - s.reserveUsed), Unit: core.UnitBytes}
		}
		e := headerEntry{
			Kind: kind, Suspend: suspend, Tag: h.tag, Version: v, File: id,
			Off: off, Len: length, Body: body,
		}
		if _, aerr := s.appendHeaderLocked(e); aerr != nil {
			restoreDropped(f, dropped)
			return core.Version{}, aerr
		}
		if v.Compare(f.changeVersion) > 0 {
			f.changeVersion = v
		}
		if serr := s.settleDroppedLocked(f, dropped); serr != nil {
			return core.Version{}, serr
		}
		_ = s.fs.SyncDir()
		return v, nil
	}
	e := headerEntry{Kind: kind, Suspend: suspend, Tag: h.tag, Version: v, File: id, Off: off, Len: length, Body: body}
	if _, err := s.appendHeaderLocked(e); err != nil {
		return core.Version{}, err
	}
	if v.Compare(f.changeVersion) > 0 {
		f.changeVersion = v
	}
	return v, nil
}

// Truncate stops holding everything at or beyond size.
func (h *Handle) Truncate(ctx context.Context, id core.FileID, size int64) (core.Version, error) {
	if size < 0 {
		return core.Version{}, core.ErrInvalidExtent
	}
	return h.removal(ctx, format.KindTruncate, id, size, 0, nil, 0)
}

// Deallocate stops holding extent e.
func (h *Handle) Deallocate(ctx context.Context, id core.FileID, e core.Extent) (core.Version, error) {
	if e.Len == 0 {
		return core.Version{}, core.ErrZeroLength
	}
	if e.Off < 0 || e.Len < 0 || e.Off > math.MaxInt64-e.Len {
		return core.Version{}, core.ErrInvalidExtent
	}
	return h.removal(ctx, format.KindDeallocate, id, e.Off, e.Len, nil, 0)
}

// Delete stops holding the whole file.
func (h *Handle) Delete(ctx context.Context, id core.FileID) (core.Version, error) {
	return h.removal(ctx, format.KindDelete, id, 0, 0, nil, 0)
}

// CloneTarget drops the destination range and records the clone spec.
func (h *Handle) CloneTarget(ctx context.Context, id core.FileID, spec core.CloneSpec) (core.Version, error) {
	if spec.Len == 0 {
		return core.Version{}, core.ErrZeroLength
	}
	if spec.DstOff < 0 || spec.Len < 0 || spec.DstOff > math.MaxInt64-spec.Len {
		return core.Version{}, core.ErrInvalidExtent
	}
	return h.removal(ctx, format.KindCloneTarget, id, spec.DstOff, spec.Len, cloneBody(spec), 0)
}

// MarkOffloaded records that extents of file id are offloaded.
func (h *Handle) MarkOffloaded(ctx context.Context, id core.FileID, extents []core.Extent, oldest, newest core.Version) error {
	s := h.s
	s.mu.Lock()
	defer s.mu.Unlock()
	f, err := h.checkOpenLocked(ctx, id)
	if err != nil {
		return err
	}
	if f == nil {
		f = &fileState{id: id, tag: h.tag}
	}
	for _, ext := range extents {
		if ext.Len <= 0 || ext.Off < 0 {
			return core.ErrInvalidExtent
		}
		e := headerEntry{Kind: format.KindOffloaded, Tag: h.tag, Version: newest, File: id, Off: ext.Off, Len: ext.Len}
		if _, err := s.appendHeaderLocked(e); err != nil {
			return err
		}
		f.offloaded = append(f.offloaded, offMark{ext: ext, version: newest})
	}
	if _, ok := s.files[id]; !ok {
		s.files[id] = f
	}
	return nil
}

// Unmark clears offloaded marks over extents.
func (h *Handle) Unmark(ctx context.Context, id core.FileID, extents []core.Extent) error {
	s := h.s
	s.mu.Lock()
	defer s.mu.Unlock()
	f, err := h.checkOpenLocked(ctx, id)
	if err != nil {
		return err
	}
	if f == nil {
		return nil
	}
	for _, ext := range extents {
		if ext.Len <= 0 || ext.Off < 0 {
			return core.ErrInvalidExtent
		}
		e := headerEntry{Kind: format.KindUnmark, Tag: h.tag, File: id, Off: ext.Off, Len: ext.Len}
		v, err := s.drawVersionLocked()
		if err != nil {
			return err
		}
		e.Version = v
		if _, err := s.appendHeaderLocked(e); err != nil {
			return err
		}
		f.offloaded = dropOffMarks(f.offloaded, ext)
	}
	return nil
}

func dropOffMarks(marks []offMark, ext core.Extent) []offMark {
	out := marks[:0]
	for _, m := range marks {
		if m.ext.Off < ext.Off+ext.Len && ext.Off < m.ext.Off+m.ext.Len {
			continue
		}
		out = append(out, m)
	}
	return out
}

func extentCovered(marks []offMark, ext core.Extent) bool {
	if ext.Len == 0 {
		return true
	}
	// Walk the extent in order; a mark must cover the next uncovered byte.
	pos := ext.Off
	end := ext.Off + ext.Len
	for pos < end {
		best := pos
		for _, m := range marks {
			if m.ext.Off <= pos && pos < m.ext.Off+m.ext.Len {
				if r := m.ext.Off + m.ext.Len; r > best {
					best = min(r, end)
				}
			}
		}
		if best == pos {
			return false
		}
		pos = best
	}
	return true
}

// Release stops holding extents of file id. Every extent must be marked
// offloaded, as the journal's contract asks.
func (h *Handle) Release(ctx context.Context, id core.FileID, extents []core.Extent) error {
	s := h.s
	s.mu.Lock()
	defer s.mu.Unlock()
	f, err := h.checkOpenLocked(ctx, id)
	if err != nil {
		return err
	}
	if f == nil {
		return &core.NotOffloadedError{File: id, Extents: extents}
	}
	var missingOff []core.Extent
	for _, ext := range extents {
		if !extentCovered(f.offloaded, ext) {
			missingOff = append(missingOff, ext)
		}
	}
	if len(missingOff) > 0 {
		return &core.NotOffloadedError{File: id, Extents: missingOff}
	}
	for _, ext := range extents {
		if ext.Len <= 0 || ext.Off < 0 {
			return core.ErrInvalidExtent
		}
		if len(s.pending) > 0 {
			if _, serr := s.syncPendingLocked(nil); serr != nil {
				return serr
			}
		}
		v, verr := s.drawVersionLocked()
		if verr != nil {
			return verr
		}
		start, end := ext.Off, ext.Off+ext.Len
		dropped := s.dropRangeLocked(f, start, end)
		if cost := s.rewriteCostLocked(f, dropped); cost > s.settings.RepackReserve-s.reserveUsed {
			restoreDropped(f, dropped)
			return &core.NoSpaceError{Limit: core.LimitJournal, Missing: cost - (s.settings.RepackReserve - s.reserveUsed), Unit: core.UnitBytes}
		}
		e := headerEntry{Kind: format.KindRelease, Tag: h.tag, Version: v, File: id, Off: ext.Off, Len: ext.Len}
		if _, aerr := s.appendHeaderLocked(e); aerr != nil {
			restoreDropped(f, dropped)
			return aerr
		}
		if verr := s.settleDroppedLocked(f, dropped); verr != nil {
			return verr
		}
	}
	_ = s.fs.SyncDir()
	return nil
}

// Hold records a hold mark per file for cut.
func (h *Handle) Hold(ctx context.Context, cut core.SnapshotCut, marks map[core.FileID]core.Version) error {
	s := h.s
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return core.ErrClosed
	}
	if cut == 0 || len(marks) == 0 {
		return core.ErrInvalidSetting
	}
	for id := range marks {
		if f := s.files[id]; f != nil && f.tag != h.tag {
			return &core.OtherShareError{File: id, Tag: h.tag, Owner: f.tag}
		}
	}
	for id, v := range marks {
		if v.Epoch != 0 {
			return fmt.Errorf("%w: hold mark carries non-zero epoch %d", core.ErrUnknownFormat, v.Epoch)
		}
		e := headerEntry{Kind: format.KindHold, Tag: h.tag, Version: v, File: id, Body: cutBody(cut)}
		if _, err := s.appendHeaderLocked(e); err != nil {
			return err
		}
		m := s.holds[cut]
		if m == nil {
			m = make(map[core.FileID]core.Version)
			s.holds[cut] = m
		}
		m[id] = v
	}
	s.refreshRetainedLocked()
	return nil
}

// Unhold ends cut's hold and reclaims what nothing else keeps.
func (h *Handle) Unhold(ctx context.Context, cut core.SnapshotCut) error {
	s := h.s
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return core.ErrClosed
	}
	if cut == 0 {
		return core.ErrInvalidSetting
	}
	e := headerEntry{Kind: format.KindUnhold, Tag: h.tag, Body: cutBody(cut)}
	if _, err := s.appendHeaderLocked(e); err != nil {
		return err
	}
	delete(s.holds, cut)
	s.refreshRetainedLocked()
	for _, sl := range s.slices {
		if sl.refs == 0 && !sl.retained && sl.offered == 0 {
			s.maybeUnlinkLocked(sl)
		}
	}
	_ = s.fs.SyncDir()
	return nil
}

// Stamp records the cut an existence commit read for file id through.
func (h *Handle) Stamp(ctx context.Context, id core.FileID, through core.Version, cut core.SnapshotCut) error {
	s := h.s
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return core.ErrClosed
	}
	e := headerEntry{Kind: format.KindStamp, Tag: h.tag, Version: through, File: id, Body: cutBody(cut)}
	_, err := s.appendHeaderLocked(e)
	return err
}

// Held returns the share's retained payload bytes.
func (h *Handle) Held() int64 {
	s := h.s
	s.mu.Lock()
	defer s.mu.Unlock()
	var retained int64
	for _, sl := range s.slices {
		if sl.hdr.Tag == h.tag && sl.refs == 0 && sl.retained {
			retained += sl.payloadBytes()
		}
	}
	return retained
}

// Forget drops tag whole: its files, slices and marks.
func (j *Store) Forget(ctx context.Context, tag core.ShareTag) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.closed {
		return core.ErrClosed
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(j.pending) > 0 {
		if _, err := j.syncPendingLocked(nil); err != nil {
			return err
		}
	}
	e := headerEntry{Kind: format.KindForget, Tag: tag}
	if _, err := j.appendHeaderLocked(e); err != nil {
		return err
	}
	return j.forgetTagLocked(tag)
}

func (j *Store) forgetTagLocked(tag core.ShareTag) error {
	for id, f := range j.files {
		if f.tag == tag {
			delete(j.files, id)
		}
	}
	for _, sl := range j.slices {
		if sl.hdr.Tag == tag {
			sl.refs = 0
			sl.retained = false
			j.maybeUnlinkLocked(sl)
		}
	}
	delete(j.shares, tag)
	_ = j.fs.SyncDir()
	return nil
}

// OfferedExtent is one extent an offer hands the caller: its bytes verified
// from the slice file that holds them.
type OfferedExtent struct {
	Extent  core.Extent
	Version core.Version
	MTime   int64
	Data    []byte
}

// Offer is one call's offered extents, in offset order.
type Offer struct {
	File    core.FileID
	Extents []OfferedExtent
}

// Offload offers file id's held extents through through, their bytes verified
// against their checksums and pinned so no reclamation unlinks them while fn
// runs.
func (h *Handle) Offload(ctx context.Context, id core.FileID, through core.Version, fn func(Offer) error) error {
	s := h.s
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return core.ErrClosed
	}
	if err := ctx.Err(); err != nil {
		s.mu.Unlock()
		return err
	}
	f := s.files[id]
	if f == nil {
		s.mu.Unlock()
		return fn(Offer{File: id})
	}
	if f.tag != h.tag {
		s.mu.Unlock()
		return &core.OtherShareError{File: id, Tag: h.tag, Owner: f.tag}
	}
	var offer Offer
	offer.File = id
	pinned := make(map[*sliceFile]bool)
	var ints []interval
	f.tree.forEach(func(iv interval) {
		if through == (core.Version{}) || iv.sl.hdr.Version.Compare(through) <= 0 {
			ints = append(ints, iv)
		}
	})
	sort.Slice(ints, func(i, j int) bool { return ints[i].start < ints[j].start })
	for _, iv := range ints {
		data, err := s.readSlicePayloadLocked(iv.sl)
		if err != nil {
			s.mu.Unlock()
			return err
		}
		from := iv.start - iv.sl.hdr.Off
		to := iv.end - iv.sl.hdr.Off
		if from < 0 || to > int64(len(data)) {
			s.mu.Unlock()
			return fmt.Errorf("%w: slice %s does not hold [%d,%d)", core.ErrCorrupt, iv.sl.name, iv.start, iv.end)
		}
		offer.Extents = append(offer.Extents, OfferedExtent{
			Extent:  core.Extent{Off: iv.start, Len: iv.end - iv.start},
			Version: iv.sl.hdr.Version,
			MTime:   iv.sl.hdr.MTime,
			Data:    append([]byte(nil), data[from:to]...),
		})
		if !pinned[iv.sl] {
			pinned[iv.sl] = true
			iv.sl.offered++
		}
	}
	s.mu.Unlock()
	err := fn(offer)
	s.mu.Lock()
	for sl := range pinned {
		sl.offered--
		if sl.offered == 0 {
			if sl.refs == 0 {
				s.maybeUnlinkLocked(sl)
			} else if f := s.files[sl.hdr.File]; f != nil {
				_ = s.rewritePartialLocked(f, sl)
			}
		}
	}
	s.mu.Unlock()
	return err
}
