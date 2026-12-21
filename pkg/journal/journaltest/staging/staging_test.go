package staging

import (
	"context"
	"errors"
	"os"
	"slices"
	"syscall"
	"testing"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/internal/storage"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/kit"
)

func testSettings() Settings {
	return Settings{
		Identity:     core.JournalID{0x73, 0x74, 0x61, 0x67, 0x65},
		Installation: core.InstallationID{0x69, 0x6e, 0x73, 0x74},
	}
}

func newStore(t *testing.T, set func(*Settings)) (*Store, *kit.Seam, Settings) {
	t.Helper()
	dir := t.TempDir()
	seam, err := kit.NewSeam(dir)
	if err != nil {
		t.Fatalf("seam: %v", err)
	}
	t.Cleanup(seam.Abandon)
	s := testSettings()
	if set != nil {
		set(&s)
	}
	if err := Init(context.Background(), seam.FS(), s); err != nil {
		t.Fatalf("Init: %v", err)
	}
	st, err := Open(context.Background(), seam.FS(), s)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	return st, seam, s
}

func openStore(t *testing.T, fs storage.FS, s Settings) *Store {
	t.Helper()
	st, err := Open(context.Background(), fs, s)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	return st
}

func share(t *testing.T, st *Store, tag core.ShareTag, limit int64) *Handle {
	t.Helper()
	if err := st.SetVersionLimit(core.Version{Counter: 1 << 40}); err != nil {
		t.Fatalf("SetVersionLimit: %v", err)
	}
	h, err := st.Share(tag, limit, core.Version{})
	if err != nil {
		t.Fatalf("Share: %v", err)
	}
	return h
}

func fid(n byte) core.FileID {
	var b [16]byte
	b[0] = n
	return core.NewFileID(b)
}

func put(t *testing.T, h *Handle, id core.FileID, off int64, p []byte) core.Version {
	t.Helper()
	v, err := h.WriteAt(context.Background(), id, off, p, 0)
	if err != nil {
		t.Fatalf("WriteAt(%d): %v", off, err)
	}
	if _, err := h.Sync(context.Background(), id); err != nil {
		t.Fatalf("Sync: %v", err)
	}
	return v
}

func readAll(t *testing.T, h *Handle, id core.FileID, off int64, n int) (string, []core.Extent) {
	t.Helper()
	p := make([]byte, n)
	got, missing, _, _, err := h.ReadAt(context.Background(), id, off, p)
	if err != nil {
		t.Fatalf("ReadAt: %v", err)
	}
	return string(p[:got]), missing
}

func TestHeaderEntryAndSliceHeaderRoundTrip(t *testing.T) {
	id := testSettings().Identity
	body := []byte("0123456789abcdef")
	entries := []headerEntry{
		{Kind: format.KindRelease, Tag: 1, Seq: 1, Version: core.Version{Counter: 1}, File: fid(1), Off: 0, Len: 4},
		{Kind: format.KindTruncate, Tag: 1, Seq: 2, Version: core.Version{Counter: 2}, File: fid(1), Off: 4},
		{Kind: format.KindDeallocate, Tag: 1, Seq: 3, Version: core.Version{Counter: 3}, File: fid(1), Off: 0, Len: 2},
		{Kind: format.KindDelete, Tag: 1, Seq: 4, Version: core.Version{Counter: 4}, File: fid(1)},
		{Kind: format.KindCloneTarget, Tag: 1, Seq: 5, Version: core.Version{Counter: 5}, File: fid(1), Off: 8, Len: 16, Body: cloneBody(core.CloneSpec{Src: fid(2), SrcOff: 4, DstOff: 8, Len: 16})},
		{Kind: format.KindOffloaded, Tag: 1, Seq: 6, Version: core.Version{Counter: 6}, File: fid(1), Off: 0, Len: 4},
		{Kind: format.KindUnmark, Tag: 1, Seq: 7, Version: core.Version{Counter: 7}, File: fid(1), Off: 0, Len: 4},
		{Kind: format.KindLoss, Tag: 1, Seq: 8, Version: core.Version{Counter: 8}, File: fid(1), Off: 0, Len: 4, Body: lossBody(7, 1)},
		{Kind: format.KindHold, Tag: 1, Seq: 9, Version: core.Version{Counter: 9}, File: fid(1), Body: cutBody(3)},
		{Kind: format.KindUnhold, Tag: 1, Seq: 10, Version: core.Version{Counter: 10}, Body: cutBody(3)},
		{Kind: format.KindStamp, Tag: 1, Seq: 11, Version: core.Version{Counter: 11}, File: fid(1), Body: cutBody(3)},
		{Kind: format.KindForget, Tag: 1, Seq: 12},
		{Kind: format.KindReconcile, Tag: 1, Seq: 13, Version: core.Version{Counter: 12}, File: fid(1), Off: 1, Len: 2, Body: body[:0]},
		{Kind: format.KindReconciled, Tag: 1, Seq: 14, Version: core.Version{Counter: 13}, Body: reconciledBody(9, 10, 20)},
	}
	for _, e := range entries {
		buf := make([]byte, headerEntrySize)
		if err := encodeHeaderEntry(buf, id, e); err != nil {
			t.Fatalf("encode kind %d: %v", e.Kind, err)
		}
		got, err := decodeHeaderEntry(buf, id)
		if err != nil {
			t.Fatalf("decode kind %d: %v", e.Kind, err)
		}
		if got.Kind != e.Kind || got.Seq != e.Seq || got.File != e.File || got.Off != e.Off || got.Len != e.Len || !slices.Equal(got.Body, e.Body) {
			t.Errorf("kind %d round-trip got %+v, want %+v", e.Kind, got, e)
		}
	}
	for _, kind := range []format.Kind{format.KindWrite, format.KindFill} {
		h := sliceHeader{Kind: kind, File: fid(1), Off: 5, Len: 3, Seq: 9, Version: core.Version{Counter: 4}, Tag: 1, MTime: 7, Payload: 99}
		buf := make([]byte, sliceHeaderSize)
		if err := encodeSliceHeader(buf, id, h); err != nil {
			t.Fatalf("encode slice %d: %v", kind, err)
		}
		got, err := decodeSliceHeader(buf, id)
		if err != nil {
			t.Fatalf("decode slice %d: %v", kind, err)
		}
		if got != h {
			t.Errorf("slice header %d round-trip got %+v, want %+v", kind, got, h)
		}
	}
}

func TestWriteSyncReadReopenAndCounters(t *testing.T) {
	st, seam, settings := newStore(t, nil)
	h := share(t, st, 1, 0)
	id := fid(1)
	payload := []byte("hello staging file")
	v1 := put(t, h, id, 0, payload)
	if v1.Counter == 0 {
		t.Fatalf("first write drew zero version")
	}
	got, missing := readAll(t, h, id, 0, len(payload))
	if got != string(payload) || len(missing) != 0 {
		t.Fatalf("read got %q missing %+v, want the written bytes", got, missing)
	}
	// Reads over unwritten range report missing and leave bytes untouched.
	p := []byte("XXXX")
	n, missing, _, _, err := h.ReadAt(context.Background(), id, int64(len(payload)), p)
	if err != nil || n != 0 || len(missing) != 1 || missing[0] != (core.Extent{Off: int64(len(payload)), Len: 4}) {
		t.Fatalf("missing read got n=%d missing=%+v err=%v, want one missing extent", n, missing, err)
	}
	if string(p) != "XXXX" {
		t.Fatalf("missing read changed p to %q, want it untouched", p)
	}
	// A header-only append takes a later sequence number.
	if err := h.MarkOffloaded(context.Background(), id, []core.Extent{{Off: 0, Len: int64(len(payload))}}, v1, v1); err != nil {
		t.Fatalf("MarkOffloaded: %v", err)
	}
	beforeSeq := st.Stats().Seq
	if beforeSeq <= core.Seq(1) {
		t.Fatalf("seq after slice and header entry = %d, want both counted", beforeSeq)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	st2 := openStore(t, seam.FS(), settings)
	defer func() { _ = st2.Close() }()
	if got := st2.Stats().Seq; got != beforeSeq {
		t.Fatalf("recovered seq = %d, want %d", got, beforeSeq)
	}
	h2 := share(t, st2, 1, 0)
	got, missing = readAll(t, h2, id, 0, len(payload))
	if got != string(payload) || len(missing) != 0 {
		t.Fatalf("after reopen read got %q missing %+v, want %q", got, missing, payload)
	}
	v2, err := h2.WriteAt(context.Background(), id, 0, []byte("new"), 0)
	if err != nil {
		t.Fatalf("WriteAt after reopen: %v", err)
	}
	if v2.Counter <= v1.Counter {
		t.Fatalf("version after reopen = %v, want above %v", v2, v1)
	}
}

func TestHeaderLogCompactionBoundsLiveState(t *testing.T) {
	st, seam, settings := newStore(t, func(s *Settings) { s.HeadroomRecords = 2 })
	h := share(t, st, 1, 0)
	id := fid(1)
	st.mu.Lock()
	for i := 0; i < 2; i++ {
		if _, err := st.appendHeaderLocked(headerEntry{Kind: format.KindReconcile, Tag: 1, Seq: st.nextSeqLocked()}); err != nil {
			st.mu.Unlock()
			t.Fatalf("append reconcile %d: %v", i, err)
		}
	}
	_, err := st.appendHeaderLocked(headerEntry{Kind: format.KindReconcile, Tag: 1, Seq: st.nextSeqLocked()})
	st.mu.Unlock()
	var ns *core.NoSpaceError
	if !errors.As(err, &ns) || ns.Limit != core.LimitHeadroom {
		t.Fatalf("third live entry got %v, want LimitHeadroom refusal", err)
	}
	// Settle the reconciles with a later reconciled record: the dead entries
	// compact away and a new header append fits.
	st.mu.Lock()
	if _, err := st.appendHeaderLocked(headerEntry{Kind: format.KindReconciled, Tag: 1, Seq: st.nextSeqLocked(), Body: reconciledBody(0, 0, 0)}); err != nil {
		st.mu.Unlock()
		t.Fatalf("append reconciled: %v", err)
	}
	_, err = st.appendHeaderLocked(headerEntry{Kind: format.KindReconcile, Tag: 1, Seq: st.nextSeqLocked()})
	st.mu.Unlock()
	if err != nil {
		t.Fatalf("append after settling dead entries: %v", err)
	}
	// A compaction left the live entries on disk and the log readable.
	_ = h
	_ = id
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	st2 := openStore(t, seam.FS(), settings)
	defer func() { _ = st2.Close() }()
	if st2.Stats().HeaderEntries != 1 {
		t.Fatalf("recovered live header entries = %d, want the one new reconcile: the settled pair compacts away", st2.Stats().HeaderEntries)
	}
}

func TestReleaseWholeAndPartialSlice(t *testing.T) {
	st, seam, _ := newStore(t, nil)
	h := share(t, st, 1, 0)
	id := fid(1)
	data := []byte("0123456789abcdef")
	v := put(t, h, id, 0, data)
	st.mu.Lock()
	var sliceName string
	for name := range st.slices {
		sliceName = name
	}
	st.mu.Unlock()
	if sliceName == "" {
		t.Fatalf("no slice file after synced write")
	}
	if err := h.MarkOffloaded(context.Background(), id, []core.Extent{{Off: 0, Len: 16}}, v, v); err != nil {
		t.Fatalf("MarkOffloaded: %v", err)
	}
	// Release the first half: the slice has held bytes left, so it is
	// rewritten into a new slice carrying only [8,16).
	if err := h.Release(context.Background(), id, []core.Extent{{Off: 0, Len: 8}}); err != nil {
		t.Fatalf("partial Release: %v", err)
	}
	if _, err := seam.FS().Open(sliceName); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("old slice %s still opens after partial release, want it replaced and unlinked", sliceName)
	}
	got, missing := readAll(t, h, id, 8, 8)
	if got != "89abcdef" || len(missing) != 0 {
		t.Fatalf("read held half got %q missing %+v, want 89abcdef", got, missing)
	}
	{
		p := make([]byte, 4)
		n, miss, _, _, err := h.ReadAt(context.Background(), id, 0, p)
		if err != nil || n != 0 || len(miss) != 1 || miss[0] != (core.Extent{Off: 0, Len: 4}) {
			t.Fatalf("read released range got n=%d missing=%+v err=%v, want missing", n, miss, err)
		}
	}
	// Releasing the rest leaves no slice files at all.
	if err := h.Release(context.Background(), id, []core.Extent{{Off: 8, Len: 8}}); err != nil {
		t.Fatalf("final Release: %v", err)
	}
	if got := st.Stats().Slices; got != 0 {
		t.Fatalf("slices after releasing all = %d, want none", got)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestPartialReleaseNeedsRepackReserve(t *testing.T) {
	st, _, _ := newStore(t, func(s *Settings) { s.RepackReserve = 32 })
	h := share(t, st, 1, 0)
	id := fid(1)
	data := []byte("0123456789abcdef")
	v := put(t, h, id, 0, data)
	if err := h.MarkOffloaded(context.Background(), id, []core.Extent{{Off: 0, Len: 16}}, v, v); err != nil {
		t.Fatalf("MarkOffloaded: %v", err)
	}
	err := h.Release(context.Background(), id, []core.Extent{{Off: 0, Len: 8}})
	var ns *core.NoSpaceError
	if !errors.As(err, &ns) {
		t.Fatalf("partial release past the reserve got %v, want NoSpaceError", err)
	}
	got, missing := readAll(t, h, id, 0, 16)
	if got != string(data) || len(missing) != 0 {
		t.Fatalf("refused release changed the view: got %q missing %+v", got, missing)
	}
	_ = st.Close()
}

func TestCapacityPerShareAndMaxBytes(t *testing.T) {
	st, _, _ := newStore(t, func(s *Settings) { s.MaxBytes = 2*sliceHeaderSize + 16 })
	h1 := share(t, st, 1, sliceHeaderSize+8)
	h2 := share(t, st, 2, sliceHeaderSize+8)
	if _, err := h1.WriteAt(context.Background(), fid(1), 0, make([]byte, 8), 0); err != nil {
		t.Fatalf("first share write: %v", err)
	}
	if _, err := h1.Sync(context.Background(), fid(1)); err != nil {
		t.Fatalf("sync: %v", err)
	}
	_, err := h1.WriteAt(context.Background(), fid(2), 0, make([]byte, 8), 0)
	var ns *core.NoSpaceError
	if !errors.As(err, &ns) || ns.Limit != core.LimitShare {
		t.Fatalf("write past share limit got %v, want LimitShare", err)
	}
	if _, err := h2.WriteAt(context.Background(), fid(3), 0, make([]byte, 8), 0); err != nil {
		t.Fatalf("second share write: %v", err)
	}
	if _, err := h2.Sync(context.Background(), fid(3)); err != nil {
		t.Fatalf("second share sync: %v", err)
	}
	// The journal maximum is now reached for a third share.
	h3 := share(t, st, 3, 0)
	_, err = h3.WriteAt(context.Background(), fid(4), 0, make([]byte, 8), 0)
	if !errors.As(err, &ns) || ns.Limit != core.LimitJournal {
		t.Fatalf("write past journal maximum got %v, want LimitJournal", err)
	}
	_ = st.Close()
}

func TestHoldRetainsUntilUnhold(t *testing.T) {
	st, _, _ := newStore(t, nil)
	h := share(t, st, 1, 0)
	id := fid(1)
	if err := st.SetVersionLimit(core.Version{Counter: 1 << 40}); err != nil {
		t.Fatalf("SetVersionLimit: %v", err)
	}
	v1 := put(t, h, id, 0, []byte("old"))
	if err := h.Hold(context.Background(), 7, map[core.FileID]core.Version{id: v1}); err != nil {
		t.Fatalf("Hold: %v", err)
	}
	put(t, h, id, 0, []byte("new"))
	if st.Stats().RetainedBytes != 3 {
		t.Fatalf("retained bytes = %d, want the held old slice's 3", st.Stats().RetainedBytes)
	}
	if err := h.Unhold(context.Background(), 7); err != nil {
		t.Fatalf("Unhold: %v", err)
	}
	if st.Stats().RetainedBytes != 0 {
		t.Fatalf("retained bytes after Unhold = %d, want 0", st.Stats().RetainedBytes)
	}
	got, _ := readAll(t, h, id, 0, 3)
	if got != "new" {
		t.Fatalf("read after Unhold got %q, want new", got)
	}
	_ = st.Close()
}

func TestRecoveryTornHeaderLogTailAndSlice(t *testing.T) {
	st, seam, settings := newStore(t, nil)
	h := share(t, st, 1, 0)
	id := fid(1)
	put(t, h, id, 0, []byte("good"))
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	// Append a partial header-log entry the way a crash mid-append leaves.
	f, err := seam.FS().Open(headerLogName)
	if err != nil {
		t.Fatalf("open header log: %v", err)
	}
	if _, err := f.WriteAt([]byte("partial"), mustSize(t, f)); err != nil {
		t.Fatalf("append torn tail: %v", err)
	}
	if err := f.Sync(); err != nil {
		t.Fatalf("sync torn tail: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close header log: %v", err)
	}
	st2 := openStore(t, seam.FS(), settings)
	h2 := share(t, st2, 1, 0)
	got, _ := readAll(t, h2, id, 0, 4)
	if got != "good" {
		t.Fatalf("read after torn header-log tail got %q, want good", got)
	}
	if err := h2.MarkOffloaded(context.Background(), id, []core.Extent{{Off: 0, Len: 4}}, core.Version{Counter: 1}, core.Version{Counter: 1}); err != nil {
		t.Fatalf("append after torn tail truncated: %v", err)
	}
	// Corrupt a slice's payload: recovery drops it, its range reads missing.
	var sliceName string
	st2.mu.Lock()
	for name := range st2.slices {
		sliceName = name
	}
	st2.mu.Unlock()
	if sliceName == "" {
		t.Fatalf("no slice file to corrupt")
	}
	if err := st2.Close(); err != nil {
		t.Fatalf("Close before corrupting slice: %v", err)
	}
	sf, err := seam.FS().Open(sliceName)
	if err != nil {
		t.Fatalf("open slice: %v", err)
	}
	b := make([]byte, 1)
	if _, err := sf.ReadAt(b, sliceHeaderSize); err != nil {
		t.Fatalf("read slice payload: %v", err)
	}
	b[0] ^= 0xff
	if _, err := sf.WriteAt(b, sliceHeaderSize); err != nil {
		t.Fatalf("corrupt slice payload: %v", err)
	}
	_ = sf.Sync()
	_ = sf.Close()
	st3 := openStore(t, seam.FS(), settings)
	defer func() { _ = st3.Close() }()
	h3 := share(t, st3, 1, 0)
	p := make([]byte, 4)
	n, miss, _, _, rerr := h3.ReadAt(context.Background(), id, 0, p)
	if rerr != nil || n != 0 || len(miss) != 1 {
		t.Fatalf("read after corrupt slice got n=%d missing=%+v err=%v, want missing", n, miss, rerr)
	}
	if _, err := seam.FS().Open(sliceName); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("corrupt slice still exists, want recovery to remove it")
	}
}

func mustSize(t *testing.T, f storage.File) int64 {
	t.Helper()
	n, err := f.Size()
	if err != nil {
		t.Fatalf("Size: %v", err)
	}
	return n
}

func TestRecoveryKeepsOldSliceWhenDirectoryEntryNotSynced(t *testing.T) {
	st, seam, settings := newStore(t, nil)
	h := share(t, st, 1, 0)
	id := fid(1)
	put(t, h, id, 0, []byte("old"))
	// Write a new version and never sync; crash drops the unsynced file's
	// directory entry and bytes, leaving the old slice serving.
	if _, err := h.WriteAt(context.Background(), id, 0, []byte("new-longer"), 0); err != nil {
		t.Fatalf("WriteAt: %v", err)
	}
	if err := seam.Crash(); err != nil {
		t.Fatalf("Crash: %v", err)
	}
	st2 := openStore(t, seam.FS(), settings)
	defer func() { _ = st2.Close() }()
	h2 := share(t, st2, 1, 0)
	got, miss := readAll(t, h2, id, 0, 3)
	if got != "old" || len(miss) != 0 {
		t.Fatalf("read after crash before sync got %q missing %+v, want old", got, miss)
	}
}

func TestFailedSyncReportsOncePerFile(t *testing.T) {
	st, seam, _ := newStore(t, nil)
	h := share(t, st, 1, 0)
	a, b := fid(1), fid(2)
	put(t, h, a, 0, []byte("a-old"))
	if _, err := h.WriteAt(context.Background(), a, 0, []byte("a-new"), 0); err != nil {
		t.Fatalf("write a: %v", err)
	}
	if _, err := h.WriteAt(context.Background(), b, 0, []byte("b-new"), 0); err != nil {
		t.Fatalf("write b: %v", err)
	}
	if err := seam.Schedule(kit.Failing(kit.OpSync, "*", 0, syscall.EIO)); err != nil {
		t.Fatalf("schedule: %v", err)
	}
	_, err := h.Sync(context.Background(), a)
	if !errors.Is(err, core.ErrSyncFailed) {
		t.Fatalf("Sync with failing device got %v, want ErrSyncFailed", err)
	}
	seam.SetFault(nil)
	if got, miss := readAll(t, h, a, 0, 5); got != "a-old" || len(miss) != 0 {
		t.Fatalf("after failed sync read a got %q missing %+v, want a-old", got, miss)
	}
	{
		p := make([]byte, 5)
		n, miss, _, _, rerr := h.ReadAt(context.Background(), b, 0, p)
		if rerr != nil || n != 0 || len(miss) != 1 {
			t.Fatalf("after failed sync read b got n=%d missing=%+v err=%v, want missing", n, miss, rerr)
		}
	}
	// b's next Sync reports the window once, and the one after succeeds.
	if _, err := h.Sync(context.Background(), b); !errors.Is(err, core.ErrSyncFailed) {
		t.Fatalf("first Sync(b) after failed window got %v, want ErrSyncFailed", err)
	}
	if _, err := h.Sync(context.Background(), b); err != nil {
		t.Fatalf("second Sync(b) after failed window got %v, want nil", err)
	}
	_ = st.Close()
}

func TestOfferedBytesVerifiedAndPinned(t *testing.T) {
	st, seam, _ := newStore(t, nil)
	h := share(t, st, 1, 0)
	id := fid(1)
	put(t, h, id, 0, []byte("offer me"))
	var offered []byte
	err := h.Offload(context.Background(), id, core.Version{Counter: 1 << 39}, func(o Offer) error {
		if len(o.Extents) != 1 {
			t.Fatalf("offer extents = %d, want 1", len(o.Extents))
		}
		offered = append(offered, o.Extents[0].Data...)
		// Supersede and sync while the offer pins the old slice; it must
		// still be readable from the offered copy and its file pinned.
		v, werr := h.WriteAt(context.Background(), id, 0, []byte("newer"), 0)
		if werr != nil {
			return werr
		}
		if _, serr := h.Sync(context.Background(), id); serr != nil {
			return serr
		}
		_ = v
		return nil
	})
	if err != nil {
		t.Fatalf("Offload: %v", err)
	}
	if string(offered) != "offer me" {
		t.Fatalf("offered bytes = %q, want %q", offered, "offer me")
	}
	// Corrupt the new slice and verify the offer path catches it.
	var newSlice string
	st.mu.Lock()
	for name, sl := range st.slices {
		if sl.hdr.Seq > 1 {
			newSlice = name
		}
	}
	st.mu.Unlock()
	if newSlice == "" {
		t.Fatalf("no superseding slice found")
	}
	sf, err := seam.FS().Open(newSlice)
	if err != nil {
		t.Fatalf("open slice: %v", err)
	}
	b := make([]byte, 1)
	_, _ = sf.ReadAt(b, sliceHeaderSize)
	b[0] ^= 0xff
	_, _ = sf.WriteAt(b, sliceHeaderSize)
	_ = sf.Sync()
	_ = sf.Close()
	err = h.Offload(context.Background(), id, core.Version{Counter: 1 << 39}, func(Offer) error { return nil })
	if !errors.Is(err, core.ErrCorrupt) {
		t.Fatalf("offer over corrupt slice got %v, want ErrCorrupt", err)
	}
	_ = st.Close()
}

func TestRemovalsSurviveReopen(t *testing.T) {
	st, seam, settings := newStore(t, nil)
	h := share(t, st, 1, 0)
	id := fid(1)
	put(t, h, id, 0, []byte("0123456789abcdef"))
	if _, err := h.Truncate(context.Background(), id, 8); err != nil {
		t.Fatalf("Truncate: %v", err)
	}
	if got, _ := readAll(t, h, id, 0, 8); got != "01234567" {
		t.Fatalf("read after truncate got %q, want 01234567", got)
	}
	{
		p := make([]byte, 4)
		n, miss, _, _, err := h.ReadAt(context.Background(), id, 8, p)
		if err != nil || n != 0 || len(miss) != 1 {
			t.Fatalf("read past truncate got n=%d missing=%+v err=%v, want missing", n, miss, err)
		}
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	st2 := openStore(t, seam.FS(), settings)
	defer func() { _ = st2.Close() }()
	h2 := share(t, st2, 1, 0)
	if got, _ := readAll(t, h2, id, 0, 8); got != "01234567" {
		t.Fatalf("after reopen read got %q, want 01234567", got)
	}
	{
		p := make([]byte, 4)
		n, miss, _, _, err := h2.ReadAt(context.Background(), id, 8, p)
		if err != nil || n != 0 || len(miss) != 1 {
			t.Fatalf("after reopen read past truncate got n=%d missing=%+v err=%v, want missing", n, miss, err)
		}
	}
}

func TestFillFillsOnlyMissingAndRefusesStale(t *testing.T) {
	st, _, _ := newStore(t, nil)
	h := share(t, st, 1, 0)
	id := fid(1)
	put(t, h, id, 0, []byte("01234567"))
	_, _, _, asOf, err := h.ReadAt(context.Background(), id, 0, make([]byte, 8))
	if err != nil {
		t.Fatalf("ReadAt: %v", err)
	}
	// A fill for [4,12) only fills the missing [8,12); held bytes stay.
	if err := h.Fill(context.Background(), id, 4, []byte("xxxxYYYY"), asOf, core.Version{Counter: 100}); err != nil {
		t.Fatalf("Fill: %v", err)
	}
	if _, err := h.Sync(context.Background(), id); err != nil {
		t.Fatalf("Sync fill: %v", err)
	}
	got, missing := readAll(t, h, id, 0, 12)
	if got != "01234567YYYY" || len(missing) != 0 {
		t.Fatalf("read after fill got %q missing %+v, want 01234567YYYY", got, missing)
	}
	if err := h.Fill(context.Background(), id, 0, []byte("stale"), core.Version{}, core.Version{Counter: 101}); !errors.Is(err, core.ErrStaleFill) {
		t.Fatalf("stale Fill got %v, want ErrStaleFill", err)
	}
	_ = st.Close()
}

func TestDeallocateDeleteCloneTargetForgetSurviveReopen(t *testing.T) {
	st, seam, settings := newStore(t, nil)
	h := share(t, st, 1, 0)
	id := fid(1)
	put(t, h, id, 0, []byte("0123456789abcdef"))
	if _, err := h.Deallocate(context.Background(), id, core.Extent{Off: 4, Len: 4}); err != nil {
		t.Fatalf("Deallocate: %v", err)
	}
	if _, err := h.CloneTarget(context.Background(), id, core.CloneSpec{Src: fid(2), SrcOff: 0, DstOff: 8, Len: 4}); err != nil {
		t.Fatalf("CloneTarget: %v", err)
	}
	p := make([]byte, 16)
	n, missing, _, _, err := h.ReadAt(context.Background(), id, 0, p)
	if err != nil || n != 8 || len(missing) != 1 || missing[0] != (core.Extent{Off: 4, Len: 8}) {
		t.Fatalf("after removals read got n=%d missing=%+v err=%v, want one gap [4,12)", n, missing, err)
	}
	if string(p[:4]) != "0123" || string(p[12:]) != "cdef" {
		t.Fatalf("after removals held bytes got %q..%q, want 0123..cdef", p[:4], p[12:])
	}
	other := fid(3)
	hOther := share(t, st, 2, 0)
	put(t, hOther, other, 0, []byte("drop me"))
	if err := st.Forget(context.Background(), 2); err != nil {
		t.Fatalf("Forget: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	st2 := openStore(t, seam.FS(), settings)
	defer func() { _ = st2.Close() }()
	h2 := share(t, st2, 1, 0)
	hOther2 := share(t, st2, 2, 0)
	{
		p := make([]byte, 8)
		n, miss, _, _, err := hOther2.ReadAt(context.Background(), other, 0, p)
		if err != nil || n != 0 || len(miss) != 1 {
			t.Fatalf("forgotten file read got n=%d missing=%+v err=%v, want missing", n, miss, err)
		}
	}
	p2 := make([]byte, 4)
	n2, miss2, _, _, err2 := h2.ReadAt(context.Background(), id, 0, p2)
	if err2 != nil || n2 != 4 || len(miss2) != 0 || string(p2) != "0123" {
		t.Fatalf("after reopen held prefix got %q missing=%+v err=%v, want 0123", p2, miss2, err2)
	}
}

func TestSupersededSliceKeptUntilSync(t *testing.T) {
	st, seam, _ := newStore(t, nil)
	h := share(t, st, 1, 0)
	id := fid(1)
	put(t, h, id, 0, []byte("old"))
	var oldSlice string
	st.mu.Lock()
	for name := range st.slices {
		oldSlice = name
	}
	st.mu.Unlock()
	if oldSlice == "" {
		t.Fatalf("no old slice")
	}
	if _, err := h.WriteAt(context.Background(), id, 0, []byte("new"), 0); err != nil {
		t.Fatalf("WriteAt: %v", err)
	}
	if _, err := seam.FS().Open(oldSlice); err != nil {
		t.Fatalf("superseded slice %s was removed before its superseding write synced: %v", oldSlice, err)
	}
	got, _ := readAll(t, h, id, 0, 3)
	if got != "new" {
		t.Fatalf("read before sync got %q, want new", got)
	}
	if _, err := h.Sync(context.Background(), id); err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if _, err := seam.FS().Open(oldSlice); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("superseded slice %s still exists after sync, want it unlinked", oldSlice)
	}
	_ = st.Close()
}

func TestHoldSurvivesReopen(t *testing.T) {
	st, seam, settings := newStore(t, nil)
	h := share(t, st, 1, 0)
	id := fid(1)
	v1 := put(t, h, id, 0, []byte("old"))
	if err := h.Hold(context.Background(), 9, map[core.FileID]core.Version{id: v1}); err != nil {
		t.Fatalf("Hold: %v", err)
	}
	put(t, h, id, 0, []byte("new"))
	if st.Stats().RetainedBytes != 3 {
		t.Fatalf("retained bytes = %d, want 3", st.Stats().RetainedBytes)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	st2 := openStore(t, seam.FS(), settings)
	defer func() { _ = st2.Close() }()
	if got := st2.Stats().RetainedBytes; got != 3 {
		t.Fatalf("after reopen retained bytes = %d, want 3", got)
	}
	h2 := share(t, st2, 1, 0)
	if err := h2.Unhold(context.Background(), 9); err != nil {
		t.Fatalf("Unhold after reopen: %v", err)
	}
	if got := st2.Stats().RetainedBytes; got != 0 {
		t.Fatalf("retained bytes after Unhold = %d, want 0", got)
	}
}

func TestHeaderOnlyAppendAtShareLimit(t *testing.T) {
	st, _, _ := newStore(t, nil)
	limit := int64(sliceHeaderSize + 8)
	h := share(t, st, 1, limit)
	id := fid(1)
	v, err := h.WriteAt(context.Background(), id, 0, make([]byte, 8), 0)
	if err != nil {
		t.Fatalf("WriteAt: %v", err)
	}
	if _, err := h.Sync(context.Background(), id); err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if _, err := h.WriteAt(context.Background(), id, 8, make([]byte, 8), 0); err == nil {
		t.Fatalf("second content write succeeded at the share limit, want refusal")
	}
	if err := h.MarkOffloaded(context.Background(), id, []core.Extent{{Off: 0, Len: 8}}, v, v); err != nil {
		t.Fatalf("header-only MarkOffloaded at the share limit: %v", err)
	}
	if _, err := h.Truncate(context.Background(), id, 0); err != nil {
		t.Fatalf("header-only Truncate at the share limit: %v", err)
	}
	{
		p := make([]byte, 8)
		n, miss, _, _, err := h.ReadAt(context.Background(), id, 0, p)
		if err != nil || n != 0 || len(miss) != 1 {
			t.Fatalf("read after truncate got n=%d missing=%+v err=%v, want missing", n, miss, err)
		}
	}
	if _, err := h.WriteAt(context.Background(), id, 0, make([]byte, 8), 0); err != nil {
		t.Fatalf("write after truncate freed the share: %v", err)
	}
	_ = st.Close()
}

func TestTornHeaderEntryTruncatedAtBadChecksum(t *testing.T) {
	st, seam, settings := newStore(t, nil)
	h := share(t, st, 1, 0)
	id := fid(1)
	v := put(t, h, id, 0, []byte("data"))
	if err := h.MarkOffloaded(context.Background(), id, []core.Extent{{Off: 0, Len: 4}}, v, v); err != nil {
		t.Fatalf("MarkOffloaded: %v", err)
	}
	if err := h.Unmark(context.Background(), id, []core.Extent{{Off: 0, Len: 4}}); err != nil {
		t.Fatalf("Unmark: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	// Corrupt the second entry's kind byte so its checksum fails; the first
	// entry remains and the tail from the bad entry is truncated.
	f, err := seam.FS().Open(headerLogName)
	if err != nil {
		t.Fatalf("open header log: %v", err)
	}
	b := []byte{0xff}
	if _, err := f.WriteAt(b, headerEntrySize+24); err != nil {
		t.Fatalf("corrupt header entry: %v", err)
	}
	_ = f.Sync()
	_ = f.Close()
	st2 := openStore(t, seam.FS(), settings)
	defer func() { _ = st2.Close() }()
	h2 := share(t, st2, 1, 0)
	if got, miss := readAll(t, h2, id, 0, 4); got != "data" || len(miss) != 0 {
		t.Fatalf("content after torn header entry got %q missing %+v, want data", got, miss)
	}
	// The first entry survived: its offloaded mark allows Release.
	if err := h2.Release(context.Background(), id, []core.Extent{{Off: 0, Len: 4}}); err != nil {
		t.Fatalf("Release using the surviving offloaded entry: %v", err)
	}
}

func TestPartialReleaseRewriteSurvivesReopen(t *testing.T) {
	st, seam, settings := newStore(t, nil)
	h := share(t, st, 1, 0)
	id := fid(1)
	v := put(t, h, id, 0, []byte("0123456789abcdef"))
	if err := h.MarkOffloaded(context.Background(), id, []core.Extent{{Off: 0, Len: 16}}, v, v); err != nil {
		t.Fatalf("MarkOffloaded: %v", err)
	}
	if err := h.Release(context.Background(), id, []core.Extent{{Off: 0, Len: 8}}); err != nil {
		t.Fatalf("Release: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	st2 := openStore(t, seam.FS(), settings)
	defer func() { _ = st2.Close() }()
	h2 := share(t, st2, 1, 0)
	got, missing := readAll(t, h2, id, 8, 8)
	if got != "89abcdef" || len(missing) != 0 {
		t.Fatalf("after reopen held half got %q missing %+v, want 89abcdef", got, missing)
	}
	{
		p := make([]byte, 4)
		n, miss, _, _, err := h2.ReadAt(context.Background(), id, 0, p)
		if err != nil || n != 0 || len(miss) != 1 {
			t.Fatalf("after reopen released half got n=%d missing=%+v err=%v, want missing", n, miss, err)
		}
	}
}

func TestReleaseRefusesUnmarkedExtent(t *testing.T) {
	st, _, _ := newStore(t, nil)
	h := share(t, st, 1, 0)
	id := fid(1)
	put(t, h, id, 0, []byte("data"))
	err := h.Release(context.Background(), id, []core.Extent{{Off: 0, Len: 4}})
	var no *core.NotOffloadedError
	if !errors.As(err, &no) {
		t.Fatalf("Release of an unmarked extent got %v, want NotOffloadedError", err)
	}
	if got, miss := readAll(t, h, id, 0, 4); got != "data" || len(miss) != 0 {
		t.Fatalf("refused release changed the view: got %q missing %+v", got, miss)
	}
	_ = st.Close()
}

func TestOffloadPinsSliceAcrossSupersedeAndSync(t *testing.T) {
	st, seam, _ := newStore(t, nil)
	h := share(t, st, 1, 0)
	id := fid(1)
	v := put(t, h, id, 0, []byte("pinned"))
	var oldSlice string
	st.mu.Lock()
	for name := range st.slices {
		oldSlice = name
	}
	st.mu.Unlock()
	if oldSlice == "" {
		t.Fatalf("no slice to pin")
	}
	if err := h.Offload(context.Background(), id, v, func(o Offer) error {
		if _, err := h.WriteAt(context.Background(), id, 0, []byte("newer"), 0); err != nil {
			return err
		}
		if _, err := h.Sync(context.Background(), id); err != nil {
			return err
		}
		if _, err := seam.FS().Open(oldSlice); err != nil {
			t.Fatalf("offered slice %s was unlinked while the offer pinned it: %v", oldSlice, err)
		}
		return nil
	}); err != nil {
		t.Fatalf("Offload: %v", err)
	}
	if _, err := seam.FS().Open(oldSlice); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("offered slice %s still exists after the offer ended, want it reclaimed", oldSlice)
	}
}

func TestLossEntryMasksItsRecordAcrossReopen(t *testing.T) {
	st, seam, settings := newStore(t, nil)
	h := share(t, st, 1, 0)
	id := fid(1)
	v := put(t, h, id, 0, []byte("lost"))
	var droppedSeq core.Seq
	st.mu.Lock()
	for _, sl := range st.slices {
		droppedSeq = sl.hdr.Seq
	}
	e := headerEntry{
		Kind: format.KindLoss, Tag: 1, Version: v, File: id,
		Off: 0, Len: 4, Body: lossBody(droppedSeq, 1),
	}
	appended, err := st.appendHeaderLocked(e)
	if err != nil {
		st.mu.Unlock()
		t.Fatalf("append loss entry: %v", err)
	}
	if err := st.applyEntryLocked(appended, true); err != nil {
		st.mu.Unlock()
		t.Fatalf("apply loss entry: %v", err)
	}
	st.mu.Unlock()
	{
		p := make([]byte, 4)
		n, miss, _, _, err := h.ReadAt(context.Background(), id, 0, p)
		if err != nil || n != 0 || len(miss) != 1 {
			t.Fatalf("read after loss entry got n=%d missing=%+v err=%v, want missing", n, miss, err)
		}
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	st2 := openStore(t, seam.FS(), settings)
	defer func() { _ = st2.Close() }()
	h2 := share(t, st2, 1, 0)
	{
		p := make([]byte, 4)
		n, miss, _, _, err := h2.ReadAt(context.Background(), id, 0, p)
		if err != nil || n != 0 || len(miss) != 1 {
			t.Fatalf("after reopen read after loss got n=%d missing=%+v err=%v, want missing", n, miss, err)
		}
	}
}

func TestCorruptSliceReadReturnsCorruptError(t *testing.T) {
	st, seam, _ := newStore(t, nil)
	h := share(t, st, 1, 0)
	id := fid(1)
	put(t, h, id, 0, []byte("verify me"))
	var name string
	st.mu.Lock()
	for n := range st.slices {
		name = n
	}
	st.mu.Unlock()
	f, err := seam.FS().Open(name)
	if err != nil {
		t.Fatalf("open slice: %v", err)
	}
	one := []byte{0}
	if _, err := f.ReadAt(one, sliceHeaderSize); err != nil {
		t.Fatalf("read payload byte: %v", err)
	}
	one[0] ^= 0xff
	if _, err := f.WriteAt(one, sliceHeaderSize); err != nil {
		t.Fatalf("corrupt payload byte: %v", err)
	}
	_ = f.Sync()
	_ = f.Close()
	_, _, _, _, rerr := h.ReadAt(context.Background(), id, 0, make([]byte, 4))
	if !errors.Is(rerr, core.ErrCorrupt) {
		t.Fatalf("ReadAt over corrupt payload got %v, want ErrCorrupt", rerr)
	}
	_ = st.Close()
}

func TestReopenKeepsRemovalHoles(t *testing.T) {
	st, seam, settings := newStore(t, nil)
	h := share(t, st, 1, 0)
	id := fid(1)
	put(t, h, id, 0, []byte("0123456789abcdef"))
	if _, err := h.Deallocate(context.Background(), id, core.Extent{Off: 4, Len: 4}); err != nil {
		t.Fatalf("Deallocate: %v", err)
	}
	if _, err := h.CloneTarget(context.Background(), id, core.CloneSpec{Src: fid(2), SrcOff: 0, DstOff: 8, Len: 4}); err != nil {
		t.Fatalf("CloneTarget: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	st2 := openStore(t, seam.FS(), settings)
	defer func() { _ = st2.Close() }()
	h2 := share(t, st2, 1, 0)
	p := make([]byte, 16)
	n, miss, _, _, err := h2.ReadAt(context.Background(), id, 0, p)
	if err != nil || n != 8 || len(miss) != 1 || miss[0] != (core.Extent{Off: 4, Len: 8}) {
		t.Fatalf("after reopen read got n=%d missing=%+v err=%v, want one gap [4,12)", n, miss, err)
	}
	if string(p[:4]) != "0123" || string(p[12:]) != "cdef" {
		t.Fatalf("after reopen held bytes got %q..%q, want 0123..cdef", p[:4], p[12:])
	}
}
