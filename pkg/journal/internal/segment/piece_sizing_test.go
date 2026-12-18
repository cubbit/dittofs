package segment_test

import (
	"bytes"
	"testing"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
)

func TestStreamVersion3RecordSizesIncludeChecksumTable(t *testing.T) {
	const cap = 4 << 20
	e := streamOver(t, cap, func(e streamEnv) { e.set.SetFormatVersion(format.FormatVersion) }).built(t)
	defer func() { _ = e.s.Close() }()

	payload := make([]byte, 1<<20)
	h, body := streamWriteHeader(streamFileID(1), 0, payload, 7, core.Version{Counter: 1})
	p := streamAppendWrite(t, e, h, body)
	if p.N != int64(len(payload)) {
		t.Fatalf("placed %d bytes, want the whole %d", p.N, len(payload))
	}
	want := format.RecordSizeFor(format.FormatVersion, format.KindWrite, int64(len(payload)))
	if p.Loc.Len != want {
		t.Fatalf("record length = %d, want %d with its checksum table", p.Loc.Len, want)
	}
	legacy := format.RecordSizeFor(format.MinFormatVersion, format.KindWrite, int64(len(payload)))
	if got := want - legacy; got != 64 {
		t.Fatalf("format 3 record is %d bytes larger than the legacy one, want 64 for 16 pieces", got)
	}
	if _, b := streamReadRecord(t, e, p.Loc); !bytes.Equal(b.Payload, payload) {
		t.Fatal("the version-3 record does not read back byte for byte")
	}
}
