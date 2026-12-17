package format

import (
	"errors"
	"testing"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
)

// A removal record's suspended-times mask survives encoding and decoding, and
// a mask on a kind that is not a removal is refused.
func TestARemovalRecordCarriesTheSuspendedMask(t *testing.T) {
	mask := core.TimeModify | core.TimeAccess
	for _, kind := range []Kind{KindRelease, KindTruncate, KindDeallocate, KindDelete, KindCloneTarget} {
		want := wantRecordAt(t, kindName(kind))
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
// mask on a non-removal entry is refused.
func TestACatalogEntryCarriesTheSuspendedMask(t *testing.T) {
	e := testEntryA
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
	defer func() {
		if recover() == nil {
			t.Error("AppendCatalogEntry of a non-removal entry with a mask returned; want a panic")
		}
	}()
	AppendCatalogEntry(nil, bad)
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

func kindName(k Kind) string {
	switch k {
	case KindRelease:
		return "release"
	case KindTruncate:
		return "truncate"
	case KindDeallocate:
		return "deallocate"
	case KindDelete:
		return "delete"
	case KindCloneTarget:
		return "clone_target"
	}
	return ""
}

// A mask on a write record is a caller bug at the encoder and damage at the
// decoder.
func TestANonRemovalRecordRefusesASuspendedMask(t *testing.T) {
	w := wantRecordAt(t, "write")
	w.h.Suspend = core.TimeModify
	if _, err := DecodeRecordHeader(func() []byte {
		b := AppendRecord(nil, testIdentity, wantRecordAt(t, "write").h, w.body)
		b[5] = uint8(core.TimeModify)
		rechecksumRecord(b, testIdentity)
		return b
	}(), testIdentity, testSegment, w.h.Offset); !errors.Is(err, ErrDamaged) {
		t.Errorf("DecodeRecordHeader of a write with a mask = %v, want an error matching ErrDamaged", err)
	}
	defer func() {
		if recover() == nil {
			t.Error("AppendRecord of a write with a mask returned; want a panic")
		}
	}()
	AppendRecord(nil, testIdentity, w.h, w.body)
}
