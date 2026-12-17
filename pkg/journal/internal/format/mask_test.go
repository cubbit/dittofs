package format

import (
	"errors"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
)

// A truncate, deallocate, delete or clone target record's suspended-times
// mask survives encoding and decoding.
func TestARemovalRecordCarriesTheSuspendedMask(t *testing.T) {
	mask := core.TimeModify | core.TimeAccess
	for _, kind := range []Kind{KindTruncate, KindDeallocate, KindDelete, KindCloneTarget} {
		want := wantRecordAt(t, strings.ReplaceAll(kind.String(), " ", "_"))
		want.h.Suspend = mask
		b := AppendRecord(nil, testIdentity, want.h, want.body)
		got, err := DecodeRecordHeader(b[:RecordHeaderSize], testIdentity, testSegment, want.h.Offset)
		if err != nil {
			t.Fatalf("%s with mask %#x: DecodeRecordHeader = %v, want no error", kind, mask, err)
		}
		if got.Suspend != mask {
			t.Errorf("%s: decoded mask %#x, want %#x", kind, got.Suspend, mask)
		}
	}
}

// A catalog entry of the newest layout carries the suspended-times mask; a
// mask on a kind that does not carry one is refused.
func TestACatalogEntryCarriesTheSuspendedMask(t *testing.T) {
	e := testEntryA
	e.Kind = KindTruncate
	e.Suspend = core.TimeModify
	b := AppendCatalogEntry(nil, e)
	got, err := decodeCatalogEntry(b, catalogLayoutVersion)
	if err != nil {
		t.Fatalf("decodeCatalogEntry = %v, want no error", err)
	}
	if got.Suspend != e.Suspend {
		t.Errorf("decoded mask = %#x, want %#x", got.Suspend, e.Suspend)
	}

	bad := testEntryB
	bad.Suspend = core.TimeModify
	func() {
		defer func() {
			if recover() == nil {
				t.Error("AppendCatalogEntry of a non-carrying entry with a mask returned; want a panic")
			}
		}()
		AppendCatalogEntry(nil, bad)
	}()
	badb := AppendCatalogEntry(nil, testEntryB)
	badb[61] = uint8(core.TimeModify)
	if _, err := decodeCatalogEntry(badb, catalogLayoutVersion); !errors.Is(err, ErrNoFooter) {
		t.Errorf("decodeCatalogEntry of a non-carrying entry with a mask = %v, want an error matching ErrNoFooter", err)
	}
}

// A release record and a catalog entry of one carry no suspended-times mask.
func TestAReleaseRecordRefusesASuspendedMask(t *testing.T) {
	w := wantRecordAt(t, "release")
	b := AppendRecord(nil, testIdentity, w.h, w.body)
	b[5] = uint8(core.TimeModify)
	rechecksumRecord(b, testIdentity)
	if _, err := DecodeRecordHeader(b[:RecordHeaderSize], testIdentity, testSegment, w.h.Offset); !errors.Is(err, ErrDamaged) {
		t.Errorf("DecodeRecordHeader of a release with a mask = %v, want an error matching ErrDamaged", err)
	}
	w.h.Suspend = core.TimeModify
	func() {
		defer func() {
			if recover() == nil {
				t.Error("AppendRecord of a release with a mask returned; want a panic")
			}
		}()
		AppendRecord(nil, testIdentity, w.h, w.body)
	}()

	e := testEntryA
	eb := AppendCatalogEntry(nil, e)
	eb[61] = uint8(core.TimeModify)
	if _, err := decodeCatalogEntry(eb, catalogLayoutVersion); !errors.Is(err, ErrNoFooter) {
		t.Errorf("decodeCatalogEntry of a release with a mask = %v, want an error matching ErrNoFooter", err)
	}
	e.Suspend = core.TimeModify
	func() {
		defer func() {
			if recover() == nil {
				t.Error("AppendCatalogEntry of a release with a mask returned; want a panic")
			}
		}()
		AppendCatalogEntry(nil, e)
	}()
}

// A version-1 catalog entry with no mask field still reads, and its reserved
// byte at [61] is refused when set.
func TestALayout1CatalogEntryHasNoMask(t *testing.T) {
	b := AppendCatalogEntry(nil, testEntryA)
	// The newest layout's mask byte is 0 here, so the same bytes read under
	// layout 1.
	got, err := decodeCatalogEntry(b, 1)
	if err != nil || got.Suspend != 0 {
		t.Fatalf("decodeCatalogEntry(layout 1) = (%+v, %v), want no mask and no error", got, err)
	}
	b[61] = uint8(core.TimeModify)
	if _, err := decodeCatalogEntry(b, 1); !errors.Is(err, ErrNoFooter) {
		t.Errorf("decodeCatalogEntry(layout 1) with a non-zero byte at [61] = %v, want an error matching ErrNoFooter", err)
	}
}

// A mask on a write record is a caller bug at the encoder and damage at the
// decoder.
func TestANonCarrierRecordRefusesASuspendedMask(t *testing.T) {
	w := wantRecordAt(t, "write")
	b := AppendRecord(nil, testIdentity, w.h, w.body)
	b[5] = uint8(core.TimeModify)
	rechecksumRecord(b, testIdentity)
	if _, err := DecodeRecordHeader(b[:RecordHeaderSize], testIdentity, testSegment, w.h.Offset); !errors.Is(err, ErrDamaged) {
		t.Errorf("DecodeRecordHeader of a write with a mask = %v, want an error matching ErrDamaged", err)
	}
	w.h.Suspend = core.TimeModify
	defer func() {
		if recover() == nil {
			t.Error("AppendRecord of a write with a mask returned; want a panic")
		}
	}()
	AppendRecord(nil, testIdentity, w.h, w.body)
}

// A mask bit outside the defined times is a caller bug at the encoder and
// damage at the decoders.
func TestAnUnknownSuspendedBitIsRefused(t *testing.T) {
	const unknown = core.TimeMask(0x80)
	w := wantRecordAt(t, "truncate")
	b := AppendRecord(nil, testIdentity, w.h, w.body)
	b[5] = uint8(unknown)
	rechecksumRecord(b, testIdentity)
	if _, err := DecodeRecordHeader(b[:RecordHeaderSize], testIdentity, testSegment, w.h.Offset); !errors.Is(err, ErrDamaged) {
		t.Errorf("DecodeRecordHeader of a truncate with unknown mask bits = %v, want an error matching ErrDamaged", err)
	}

	e := testEntryA
	e.Kind = KindTruncate
	eb := AppendCatalogEntry(nil, e)
	eb[61] = uint8(unknown)
	if _, err := decodeCatalogEntry(eb, catalogLayoutVersion); !errors.Is(err, ErrNoFooter) {
		t.Errorf("decodeCatalogEntry with unknown mask bits = %v, want an error matching ErrNoFooter", err)
	}

	func() {
		defer func() {
			if recover() == nil {
				t.Error("AppendRecord of a truncate with unknown mask bits returned; want a panic")
			}
		}()
		w.h.Suspend = unknown
		AppendRecord(nil, testIdentity, w.h, w.body)
	}()
	func() {
		defer func() {
			if recover() == nil {
				t.Error("AppendCatalogEntry with unknown mask bits returned; want a panic")
			}
		}()
		e.Suspend = unknown
		AppendCatalogEntry(nil, e)
	}()
}
