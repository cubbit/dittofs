package recovery

import (
	"context"
	"errors"
	"syscall"
	"testing"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/internal/segment"
	"github.com/cubbit/dittofs/pkg/journal/internal/storage"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/raw"
)

// faultBodyFS wraps a filesystem so that one read of one file — its aside
// body's own — answers err, faulting nothing else: the kind-3 shape, a
// fault wrapper over a real filesystem, that a row arms when the fold's own
// read of the body is the one read it wants refused.
type faultBodyFS struct {
	inner storage.FS
	name  string
	off   int64
	err   error
}

func (f faultBodyFS) Create(name string) (storage.File, error) { return f.inner.Create(name) }
func (f faultBodyFS) Open(name string) (storage.File, error)   { return f.inner.Open(name) }
func (f faultBodyFS) Rename(old, new string) error             { return f.inner.Rename(old, new) }
func (f faultBodyFS) Remove(name string) error                 { return f.inner.Remove(name) }
func (f faultBodyFS) List() ([]string, error)                  { return f.inner.List() }
func (f faultBodyFS) SyncDir() error                           { return f.inner.SyncDir() }

func (f faultBodyFS) readFile(name string) (storage.File, error) {
	file, err := f.inner.Open(name)
	if err != nil {
		return nil, err
	}
	if name != f.name {
		return file, nil
	}
	return faultFile{File: file, fs: f}, nil
}

// faultOpenFS is faultBodyFS with its Open answered through readFile, since
// the reader opens the file per slot switch.
type faultOpenFS struct{ faultBodyFS }

func (f faultOpenFS) Open(name string) (storage.File, error) { return f.readFile(name) }

// faultFile answers one read — the aside body's at fs.off — with fs.err,
// every other call the wrapped file's own.
type faultFile struct {
	storage.File
	fs faultBodyFS
}

func (f faultFile) ReadAt(p []byte, off int64) (int, error) {
	if off == f.fs.off {
		return 0, f.fs.err
	}
	return f.File.ReadAt(p, off)
}

// TestReadBodyAnswersGoneAndBudgetAsThemselves holds the hold rule's edge
// (RFC 28 section 3.3, on the fold's own scale): a body read the open holds
// unread belongs to a device fault alone, so a segment gone — the
// reclamation beside a running journal — and a descriptor the budget
// refused answer as themselves, never held, never a range the reader
// collects. A fold reading either then fails its caller's own rule rather
// than silently losing the record's cancellation.
func TestReadBodyAnswersGoneAndBudgetAsThemselves(t *testing.T) {
	r := newRig(t)
	r.writeFormat()
	b2, _ := buildSealed(2, tailRec(200, 0))
	r.plantSeg(2, b2)
	name2 := format.SegmentName(2)

	ctx := context.Background()
	for _, c := range []struct {
		name  string
		fault error
	}{
		{"a segment gone", segment.ErrSegmentGone},
		{"a descriptor refused", segment.ErrNoDescriptor},
	} {
		t.Run(c.name, func(t *testing.T) {
			rd := newReader(ctx, faultOpenFS{faultBodyFS{
				inner: r.seam.FS(), name: name2, off: format.SegmentHeaderSize, err: c.fault,
			}}, r.clk, nil)
			defer func() { _ = rd.Close() }()

			body := make([]byte, 16)
			_, err := rd.readBody(name2, body, format.SegmentHeaderSize)
			if !errors.Is(err, c.fault) {
				t.Fatalf("readBody under %v answered %v, want the refusal as itself", c.fault, err)
			}
			_, err = rd.ReadAt(name2, body, format.SegmentHeaderSize)
			if !errors.Is(err, c.fault) {
				t.Fatalf("ReadAt under %v answered %v, want the refusal as itself", c.fault, err)
			}
			if got := rd.Unreadable(); len(got) != 0 {
				t.Fatalf("the reader collected %+v over a caller-side refusal, want no range: no byte of it is the device's answer", got)
			}
			// The hold sites pass a caller-side refusal through — held by
			// nobody, exactly what the carve-out collects nothing of —
			// while a device fault holds the record and the caller's
			// withholder (Fold answering Held) reads that hold.
			_, aerr := asideBody(rd, journalID, format.RecordHeader{
				Kind: format.KindLoss, Segment: 2, Offset: format.SegmentHeaderSize - format.RecordHeaderSize,
			})
			if !errors.Is(aerr, c.fault) {
				t.Fatalf("asideBody under %v answered %v, want the refusal as itself, held by nobody", c.fault, aerr)
			}
			if got := rd.Held(); len(got) != 0 {
				t.Fatalf("the reader held %+v over a caller-side refusal, want the hold sites to pass it through", got)
			}
		})
	}
}

// TestFoldWithholdsAnUnreadAside holds the Fold's Held flag: a loss record
// whose body read the device refused — held unread, the cancellation of the
// record it names withheld with it — answers Held, so the caller that diffs
// the fold against a live index holds its Unindexed half back. The row
// plants a sealed, successor-named segment — the catalog feed, whose reads
// are each record's own header and each aside's own body, nothing wider —
// holding a write and a loss naming it, with the fault refusing only the
// loss body's one read; without the withholding the fold feeds the named
// record as held and the diff reports a record the journal rightly lacks.
func TestFoldWithholdsAnUnreadAside(t *testing.T) {
	r := newRig(t)
	r.writeFormat()
	v1 := tailRec(200, 0)
	loss := rec(10, func(rec *raw.Record) {
		rec.Seq = 201
		rec.Version = raw.Version{Counter: 200}
		rec.Loss = &raw.LossBody{Dropped: 200, Flags: 1<<8 | 1<<9}
	})
	b2, _ := buildSealed(2, v1, loss)
	r.plantSeg(2, b2)
	// The successor names segment 2, so the fold offers it the catalog:
	// one header read per entry and one body read per aside, the loss
	// body's own the one read the fault refuses. Its record stamps its own
	// identity and place, and the fold's inputs carry both segments'
	// headers, for the fold reads the named set from them.
	succ := raw.SegmentHeader{Identity: journalID, ID: 3, Predecessor: 2}.Bytes()
	v3 := tailRec(201, 0x100)
	v3.Identity, v3.Segment, v3.RecordOffset = journalID, 3, uint32(len(succ))
	b3 := append(succ, v3.Bytes()...)
	r.plantSeg(3, b3)
	last, err := lastRecordOffset(b2, 1)
	if err != nil {
		t.Fatalf("the loss record's offset: %v", err)
	}
	wrapped := faultOpenFS{faultBodyFS{
		inner: r.seam.FS(), name: format.SegmentName(2),
		off: last + format.RecordHeaderSize, err: syscall.EIO,
	}}

	h2, herr2 := format.DecodeSegmentHeader(b2[:format.SegmentHeaderSize], journalID)
	if herr2 != nil {
		t.Fatalf("segment 2's header: %v", herr2)
	}
	h3, herr3 := format.DecodeSegmentHeader(b3[:format.SegmentHeaderSize], journalID)
	if herr3 != nil {
		t.Fatalf("segment 3's header: %v", herr3)
	}
	segs := []SegmentInfo{{ID: 2, Header: h2}, {ID: 3, Header: h3}}
	res, ferr := Fold(context.Background(), Deps{
		FS: wrapped, Clock: r.clk, SegmentCap: testSegCap,
	}, journalID, segs, core.Version{}, nil)
	if ferr != nil {
		t.Fatalf("the fold over the unread loss: %v", ferr)
	}
	if !res.Held {
		t.Fatalf("the fold answered Held=false over a loss whose body read the device refused, want the comparison withheld")
	}
}

// lastRecordOffset answers the offset of the id-th record's slot in the
// planted bytes of a built sealed segment: the header walk's slot order,
// header then body, one record after another.
func lastRecordOffset(b []byte, id int) (int64, error) {
	off := int64(format.SegmentHeaderSize)
	for i := 0; i < id && off < int64(len(b)); i++ {
		h, err := format.DecodeRecordHeader(b[off:off+format.RecordHeaderSize], journalID, 2, off)
		if err != nil {
			return 0, err
		}
		off += h.Size()
	}
	return off, nil
}
