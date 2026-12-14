package segment_test

import (
	"bytes"
	"slices"
	"sync"
	"testing"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/internal/platform"
	"github.com/cubbit/dittofs/pkg/journal/internal/storage"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/kit"
)

// writevLogFS passes every call through to the FS it wraps, and records the
// buffers each vectored write of its files was handed.
type writevLogFS struct {
	storage.FS

	mu     sync.Mutex
	writes [][][]byte
}

func (l *writevLogFS) Create(name string) (storage.File, error) { return l.wrap(l.FS.Create(name)) }
func (l *writevLogFS) Open(name string) (storage.File, error)   { return l.wrap(l.FS.Open(name)) }

func (l *writevLogFS) wrap(f storage.File, err error) (storage.File, error) {
	vw, ok := f.(storage.VectorWriter)
	if !ok {
		return f, err
	}
	return writevLogFile{File: f, vw: vw, log: l}, err
}

// takesVectoredWrites reports whether fs's files offer a vectored write,
// probing a file it creates. fs is a throwaway, so the probe meets no stream.
func takesVectoredWrites(t *testing.T, fs storage.FS) bool {
	t.Helper()
	f, err := fs.Create("probe")
	if err != nil {
		t.Fatalf("Create of the probe file: %v", err)
	}
	defer func() { _ = f.Close() }()
	_, ok := f.(storage.VectorWriter)
	return ok
}

// taken returns the buffers of every vectored write so far.
func (l *writevLogFS) taken() [][][]byte {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.writes)
}

type writevLogFile struct {
	storage.File
	vw  storage.VectorWriter
	log *writevLogFS
}

func (f writevLogFile) WritevAt(bufs [][]byte, off int64) (int, error) {
	f.log.mu.Lock()
	f.log.writes = append(f.log.writes, slices.Clone(bufs))
	f.log.mu.Unlock()
	return f.vw.WritevAt(bufs, off)
}

// TestStreamWritesAContentRecordWithoutCopyingItsPayload checks a content
// record's write on a file that takes vectored writes, on the seam and on the
// platform's storage where its file offers one (not on Windows): each append makes one vectored write whose
// payload buffer is the caller's own bytes, not a copy, and the record reads
// back whole, its payload and its zero padding raw on the segment, its
// header and body verified, for writes and fills of every padding remainder.
func TestStreamWritesAContentRecordWithoutCopyingItsPayload(t *testing.T) {
	prof.Watch(t, prof.Options{})

	seam, err := kit.NewSeam(t.TempDir())
	if err != nil {
		t.Fatalf("the seam could not be made: %v", err)
	}
	type store struct {
		name string
		fs   storage.FS
	}
	stores := []store{{"seam", seam.FS()}}
	if takesVectoredWrites(t, platform.NewOS(t.TempDir())) {
		stores = append(stores, store{"platform", platform.NewOS(t.TempDir())})
	} else {
		t.Log("the platform's file offers no vectored write: only the seam runs")
	}
	for _, store := range stores {
		log := &writevLogFS{FS: store.fs}
		e := streamOverFS(t, streamCap, log, func(streamEnv) {}).built(t)
		// Registered after built's cache Shutdown, so it runs first, on a
		// failed check too: the Shutdown waits on the stream's reference.
		t.Cleanup(func() { _ = e.s.Close() })

		for i, c := range []struct {
			n    int
			kind format.Kind
		}{
			{1, format.KindWrite}, {7, format.KindWrite}, {8, format.KindWrite}, {3001, format.KindWrite},
			{1, format.KindFill}, {4096, format.KindFill},
		} {
			payload := streamTestBody(c.n, byte(i))
			h, body := streamWriteHeader(streamFileID(i+1), 0, payload, 7, core.Version{Counter: uint64(i + 1)})
			if c.kind == format.KindFill {
				h.Kind, body.MTime = format.KindFill, 0
			}
			before := len(log.taken())
			p := streamAppendWrite(t, e, h, body)

			taken := log.taken()
			if got := len(taken) - before; got != 1 {
				t.Fatalf("%s, kind %d of %d bytes: %d vectored writes, want 1", store.name, c.kind, c.n, got)
			}
			bufs := taken[len(taken)-1]
			const payloadBuf = 1 // the buffer after the header
			if len(bufs) <= payloadBuf || len(bufs[payloadBuf]) != c.n || &bufs[payloadBuf][0] != &payload[0] {
				t.Errorf("%s, kind %d of %d bytes: the vectored write's payload buffer is not the caller's payload: it was copied", store.name, c.kind, c.n)
			}

			raw := make([]byte, p.Loc.Len)
			if _, err := e.s.ReadAt(p.Loc.Segment, raw, p.Loc.Off); err != nil {
				t.Fatalf("%s: ReadAt of the record: %v", store.name, err)
			}
			// The payload ends the body, after a write's modification time.
			start := format.RecordHeaderSize + int(h.BodySize()) - c.n
			got := raw[start : start+c.n]
			if !bytes.Equal(got, payload) {
				t.Errorf("%s, kind %d of %d bytes: the payload on the segment is not the one appended", store.name, c.kind, c.n)
			}
			if pad := raw[start+c.n:]; !bytes.Equal(pad, make([]byte, len(pad))) {
				t.Errorf("%s, kind %d of %d bytes: the padding on the segment is %x, want %d zero bytes", store.name, c.kind, c.n, pad, len(pad))
			}
			streamReadRecord(t, e, p.Loc)
		}
	}
}
