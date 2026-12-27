package enginetest

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/cubbit/dittofs/internal/node/content"
	"github.com/cubbit/dittofs/pkg/engine"
	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/raw"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/transform/keys"
	"github.com/cubbit/dittofs/pkg/transform/keystest"
)

// SalvageTo turns the salvage rounds on from the next start, exporting
// stranded tags under dir, "" leaving salvage.path unset. Each export is
// sealed by the content wiring's Salvage over one in-memory key provider for
// the fixture's life. The path's check against the journal is skipped, since
// the fixture's journal and a test's directories share one disk; an export
// still fails on a directory that refuses it.
func (f *Fixture) SalvageTo(dir string) {
	f.t.Helper()
	if f.seal == nil {
		mem := keystest.NewMemory()
		f.seal = content.NewSalvage(func(context.Context, journal.JournalID, journal.ShareTag) (keys.SalvageWrapper, func(), error) {
			return mem, func() {}, nil
		})
	}
	f.salvage = &dir
}

// salvageDeps is d with the salvage SalvageTo asked for, if any.
func (f *Fixture) salvageDeps(d *engine.Deps) {
	if f.salvage == nil {
		return
	}
	d.SalvagePath = *f.salvage
	d.Salvage = heldSalvage{f.seal, f}
	d.SalvageCheck = func(string, []string) error { return nil }
}

// heldSalvage is the fixture's Salvage, whose NewSeal waits at the gate
// HoldNextSalvage sets.
type heldSalvage struct {
	engine.Salvage
	f *Fixture
}

func (s heldSalvage) NewSeal(ctx context.Context, j journal.JournalID, tag journal.ShareTag, export []byte) (engine.Seal, error) {
	if err := pass(ctx, &s.f.salvageGate); err != nil {
		return nil, err
	}
	return s.Salvage.NewSeal(ctx, j, tag, export)
}

// HoldNextSalvage holds the next salvage export as it draws its key, until
// release is called; entered is closed once it reaches the hold.
func (f *Fixture) HoldNextSalvage() (entered <-chan struct{}, release func()) {
	return f.holdNext(&f.salvageGate)
}

// FailForget makes every Forget of the running journal, and of one a later
// start opens, fail with err in the journal's place, nil ending the fault.
func (f *Fixture) FailForget(err error) {
	if err == nil {
		f.forgetFault.Store(nil)
		return
	}
	f.forgetFault.Store(&err)
}

// LeaveTag writes p at offset 0 of a new file on the real journal under tag,
// which no share record names, and syncs it, so the next start finds the tag
// stranded holding p.
func (f *Fixture) LeaveTag(tag journal.ShareTag, p []byte) (journal.FileID, journal.Version) {
	f.t.Helper()
	j := f.opened.Load()
	if j == nil {
		f.t.Fatal("fixture: leave a tag: no journal is open")
	}
	h, err := (*j).Share(tag, 0, journal.Version{})
	if err != nil {
		f.t.Fatalf("fixture: leave tag %d: attach: %v", tag, err)
	}
	id := journal.NewFileID(entity.NewFileID())
	v, err := h.WriteAt(f.t.Context(), id, 0, p, 0)
	if err != nil {
		f.t.Fatalf("fixture: leave tag %d: write: %v", tag, err)
	}
	if _, err := h.Sync(f.t.Context(), id); err != nil {
		f.t.Fatalf("fixture: leave tag %d: sync: %v", tag, err)
	}
	if err := h.Close(); err != nil {
		f.t.Fatalf("fixture: leave tag %d: close: %v", tag, err)
	}
	return id, v
}

// LeaveRival plants, in the stopped journal's directory, a sealed segment
// holding one write of p to file id at offset off under tag, one version
// past v: what recovery finds after a clone or a restore skipped its
// re-mint, so the next open rebuilds id under two tags (RFC 1 §3). Call it
// inside RestartAfter, with id and v from a LeaveTag of another tag.
func (f *Fixture) LeaveRival(id journal.FileID, v journal.Version, tag journal.ShareTag, off uint64, p []byte) {
	f.t.Helper()
	image, err := f.Seam.Durable("format")
	if err != nil {
		f.t.Fatalf("fixture: leave a rival: read the format file: %v", err)
	}
	format, err := raw.ParseFormat(image)
	if err != nil {
		f.t.Fatalf("fixture: leave a rival: parse the format file: %v", err)
	}
	names, err := f.Seam.List()
	if err != nil {
		f.t.Fatalf("fixture: leave a rival: list the journal: %v", err)
	}
	var newest uint64
	for _, name := range names {
		if n, err := strconv.ParseUint(strings.TrimSuffix(name, ".seg"), 10, 64); err == nil {
			newest = max(newest, n)
		}
	}
	seg := newest + 1

	const (
		// rivalSeq is past any sequence the fixture's own writes reach.
		rivalSeq = 1 << 40
		// kindWrite is a write record's kind on disk.
		kindWrite = 1
		// layoutVersion is the footer layout a sealed segment carries.
		layoutVersion = 1
	)
	rv := raw.Version{Epoch: v.Epoch, Counter: v.Counter + 1}
	b := raw.SegmentHeader{Identity: format.Identity, ID: seg}.Bytes()
	record := raw.Record{
		Kind: kindWrite, FileID: id.Bytes(), Offset: off, Length: uint64(len(p)),
		Seq: rivalSeq, Version: rv, Tag: uint32(tag), Write: &raw.WriteBody{Payload: p},
		Identity: format.Identity, Segment: seg, RecordOffset: raw.SegmentHeaderSize,
	}
	entry := raw.Entry{
		FileID: id.Bytes(), Offset: off, RecordOffset: raw.SegmentHeaderSize, Length: uint64(len(p)),
		Seq: rivalSeq, Version: rv, Kind: kindWrite, Tag: uint32(tag),
	}
	b = append(b, record.Bytes()...)
	b = append(b, raw.SealMarker{Identity: format.Identity, Segment: seg, Offset: uint64(len(b))}.Bytes()...)
	footer := uint64(len(b))
	eb := entry.Bytes()
	b = append(b, eb[:]...)
	b = append(b, raw.Trailer(layoutVersion, footer, eb)...)

	file, err := f.Seam.Create(fmt.Sprintf("%020d.seg", seg))
	if err != nil {
		f.t.Fatalf("fixture: leave a rival: create the segment: %v", err)
	}
	if _, err := file.WriteAt(b, 0); err != nil {
		f.t.Fatalf("fixture: leave a rival: write the segment: %v", err)
	}
	if err := errors.Join(file.Sync(), file.Close(), f.Seam.SyncDir()); err != nil {
		f.t.Fatalf("fixture: leave a rival: make the segment durable: %v", err)
	}
}
