package capacity

import (
	"testing"

	"github.com/cubbit/dittofs/pkg/journal/internal/format"
)

func TestWriteChargesIncludeVersion3ChecksumTable(t *testing.T) {
	const (
		cap     = 4 << 20
		payload = 1 << 20
	)
	legacy := WriteChargeFor(format.MinFormatVersion, payload, cap)
	v3 := WriteChargeFor(format.FormatVersion, payload, cap)
	if got := v3 - legacy; got != 64 {
		t.Fatalf("format 3 write charge differs from legacy by %d bytes, want 64 for 16 pieces", got)
	}
	if got := recordSplitFor(format.FormatVersion, payload, 0, cap); got != format.RecordSizeFor(format.FormatVersion, format.KindWrite, payload) {
		t.Fatalf("recordSplitFor = %d, want %d", got, format.RecordSizeFor(format.FormatVersion, format.KindWrite, payload))
	}
	wantTail := format.RecordSizeFor(format.FormatVersion, format.KindWrite, payload) + format.CatalogEntrySize
	if got := tailRoomChargeFor(format.FormatVersion, payload, cap); got != wantTail {
		t.Fatalf("tailRoomChargeFor = %d, want %d", got, wantTail)
	}
	if got, want := WriteChargeFor(format.FormatVersion, 4096, cap), WriteChargeFor(format.MinFormatVersion, 4096, cap); got != want {
		t.Fatalf("single-piece write charge = %d, want the legacy %d", got, want)
	}
}
