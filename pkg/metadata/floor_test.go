package metadata_test

import (
	"errors"
	"testing"

	"github.com/google/uuid"

	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/kv"
	"github.com/cubbit/dittofs/pkg/metadata/kv/badgerkv"
	"github.com/cubbit/dittofs/pkg/metadata/metadatatest"
)

// entriesKV reports entries as its transaction entry limit; every call
// passes through to the backend beneath.
type entriesKV struct {
	kv.KV
	entries int
}

func (e entriesKV) Limits() kv.TxnLimits {
	l := e.KV.Limits()
	l.TxnEntries = e.entries
	return l
}

// FloorEntries, which the tests forcing small batches set, is the smallest
// entry limit a store opens over, with K at FloorKeys: one fewer is refused.
func TestFloorEntriesIsTheSmallestThatOpens(t *testing.T) {
	db, err := badgerkv.Open(badgerkv.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	if err := metadata.Init(t.Context(), db, uuid.New()); err != nil {
		t.Fatal(err)
	}
	if _, err := metadata.Open(t.Context(), entriesKV{db, metadatatest.FloorEntries - 1}); !errors.Is(err, metadata.ErrLimits) {
		t.Errorf("Open at FloorEntries-1 = %v, want ErrLimits", err)
	}
	s, err := metadata.Open(t.Context(), entriesKV{db, metadatatest.FloorEntries})
	if err != nil {
		t.Fatalf("Open at FloorEntries: %v", err)
	}
	if k := s.Content().Budget().K; k != metadatatest.FloorKeys {
		t.Errorf("K at FloorEntries = %d, want FloorKeys %d", k, metadatatest.FloorKeys)
	}
}
