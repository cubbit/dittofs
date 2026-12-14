package integration

import (
	"context"
	"encoding/binary"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv"
	"github.com/cubbit/dittofs/pkg/metadata/kv/badgerkv"
	"github.com/cubbit/dittofs/pkg/metadata/kv/keys"
	"github.com/cubbit/dittofs/pkg/metadata/metadatatest"
)

// fileKeyOf builds F‖share‖file the way the metadata store lays it out
// (pkg/metadata keys.go), from the key package's own pieces, so a
// change of KindF or IDLen moves the test with them.
func fileKeyOf(sub ...byte) []byte {
	key := []byte{keys.KindF}
	key = keys.ID(key, make([]byte, keys.IDLen))
	key = keys.ID(key, make([]byte, keys.IDLen))

	return append(key, sub...)
}

// shareKeyOf builds S‖share‖sub.
func shareKeyOf(sub byte) []byte {
	key := keys.ID([]byte{keys.KindS}, make([]byte, keys.IDLen))

	return append(key, sub)
}

// syncMarkKeyOf builds J‖journal‖sm‖stream, the stream 4 bytes big-endian, a
// key the group commit writes on every fsync's path.
func syncMarkKeyOf() []byte {
	key := keys.ID([]byte{keys.KindJ}, make([]byte, keys.IDLen))
	key = append(key, keys.JSm)

	return binary.BigEndian.AppendUint32(key, 1)
}

// openGenKeyOf builds J‖journal‖og, the journal's open generation, which a
// marks write reads and never writes.
func openGenKeyOf() []byte {
	key := keys.ID([]byte{keys.KindJ}, make([]byte, keys.IDLen))

	return append(key, keys.JOg)
}

func TestKeyClassifiers(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		key                    []byte
		existence, size, marks bool
	}{
		{"overwrite record", keys.Uint64(fileKeyOf(keys.FOv), 4096), true, false, false},
		{"overwrite range prefix", fileKeyOf(keys.FOv), true, false, false},
		{"file record", fileKeyOf(), false, true, false},
		{"acl", fileKeyOf(keys.FAcl), false, false, false},
		{"streams", fileKeyOf(keys.FS), false, false, false},
		{"hole", keys.Uint64(fileKeyOf(keys.FH), 0), false, false, false},
		{"history", fileKeyOf(keys.FHis), false, false, false},
		{"share version floor", shareKeyOf(keys.SVf), false, false, false},
		{"share sync mark sub-kind", shareKeyOf(keys.JSm), false, false, false},
		{"sync mark", syncMarkKeyOf(), false, false, true},
		{"sync marks prefix, no stream", syncMarkKeyOf()[:journalKeyLen+1], false, false, false},
		{"sync mark, stream one byte short", syncMarkKeyOf()[:journalKeyLen+syncMarkStreamLen], false, false, false},
		{"sync mark, one byte long", append(syncMarkKeyOf(), 0), false, false, false},
		{"open generation", openGenKeyOf(), false, false, false},
		{"journal kind alone", []byte{keys.KindJ}, false, false, false},
		{"journal id alone", syncMarkKeyOf()[:journalKeyLen], false, false, false},
		{"format record", keys.Format, false, false, false},
		{"empty", nil, false, false, false},
		{"file kind alone", []byte{keys.KindF}, false, false, false},
		{"one byte short of a file record", fileKeyOf()[:keys.IDLen*2], false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := existenceKey(tc.key); got != tc.existence {
				t.Errorf("existenceKey = %v, want %v", got, tc.existence)
			}

			if got := sizeKey(tc.key); got != tc.size {
				t.Errorf("sizeKey = %v, want %v", got, tc.size)
			}

			if got := syncMarkKey(tc.key); got != tc.marks {
				t.Errorf("syncMarkKey = %v, want %v", got, tc.marks)
			}
		})
	}
}

func TestTxnRecordClassifiesCommittedTransactions(t *testing.T) {
	db, err := badgerkv.Open(badgerkv.Options{Dir: t.TempDir()})
	if err != nil {
		t.Fatalf("open the store: %v", err)
	}

	t.Cleanup(func() {
		_ = db.Close()
	})

	rec := &txnRecord{KV: db}
	ctx := context.Background()

	set := func(keys ...[]byte) error {
		return rec.Update(ctx, func(tx kv.Txn) error {
			for _, key := range keys {
				if err := tx.Set(key, []byte("v")); err != nil {
					return err
				}
			}

			return nil
		})
	}

	if err := set(fileKeyOf()); err != nil {
		t.Fatal(err)
	}

	if err := set(syncMarkKeyOf()); err != nil {
		t.Fatal(err)
	}

	if err := set(keys.Uint64(fileKeyOf(keys.FOv), 0), fileKeyOf()); err != nil {
		t.Fatal(err)
	}

	errAbort := errors.New("abort")
	if err := rec.Update(ctx, func(tx kv.Txn) error {
		if err := tx.Set(fileKeyOf(), []byte("v")); err != nil {
			return err
		}

		return errAbort
	}); !errors.Is(err, errAbort) {
		t.Fatalf("an aborted update returned %v, want %v", err, errAbort)
	}

	want := []txnKeys{
		{size: true, other: true},
		{marks: true, other: true},
		{existence: true, size: true, other: true},
	}
	if got := rec.takeTxns(); !slices.Equal(got, want) {
		t.Fatalf("takeTxns = %+v, want %+v", got, want)
	}

	if got := rec.takeTxns(); len(got) != 0 {
		t.Fatalf("takeTxns after a take = %+v, want none", got)
	}
}

func TestTakeAndTakeTxnsShareOneReset(t *testing.T) {
	rec := &txnRecord{
		recorded: []txnKeys{
			{existence: true, other: true},
			{existence: true},
			{other: true},
		},
	}

	if engine, mixed := rec.take(); engine != 2 || mixed != 1 {
		t.Fatalf("take = %d existence, %d mixed, want 2 and 1", engine, mixed)
	}

	if got := rec.takeTxns(); len(got) != 0 {
		t.Fatalf("takeTxns after take = %+v, want none: both read one record", got)
	}
}

// TestTxnRecordClassifiesTheStoresOwnKeys builds the store as the bench does,
// over a record around a real badger, and classifies what the store itself
// writes: a create writes a file record and an append's existence commit
// does too, and only an overwrite's existence commit writes an overwrite
// record. A marks write writes only sync mark keys, which also pins
// syncMarkKey against the store. A drift of the store's key layout from
// existenceKey, sizeKey and syncMarkKey fails here, which TestKeyClassifiers'
// own key builders cannot show.
func TestTxnRecordClassifiesTheStoresOwnKeys(t *testing.T) {
	rec := &txnRecord{}
	fs := metadatatest.NewFS(t, func(tb testing.TB) kv.KV {
		db, err := badgerkv.Open(badgerkv.Options{Dir: tb.TempDir()})
		if err != nil {
			tb.Fatalf("open the store: %v", err)
		}

		tb.Cleanup(func() {
			_ = db.Close()
		})

		rec.KV = db

		return rec
	})

	rec.takeTxns()

	_, made := fs.Create(t, fs.Admin, fs.Root, "f", metadata.Regular(0o644))
	if got := countOf(rec.takeTxns()); got.size != 1 || got.existence != 0 {
		t.Fatalf(
			"create: %d size, %d existence transactions, want 1 and 0",
			got.size,
			got.existence,
		)
	}

	version := made.Version.Counter()
	commit := func(counter uint64) {
		t.Helper()

		op := metadata.PendingOp{
			Version: entity.VersionOf(counter),
			Kind:    metadata.OpWrite,
			Extent:  entity.Extent{Length: 4096},
			Mtime:   time.Now(),
			Ctime:   time.Now(),
		}

		failed, err := fs.Store.Existence().Commit(t.Context(), []metadata.PendingExistence{{
			Share: fs.Share.ID,
			File:  made.ID,
			Ops:   []metadata.PendingOp{op},
		}}, nil)
		if err != nil || failed[made.ID] != nil {
			t.Fatalf("commit existence: %v, %v", err, failed[made.ID])
		}
	}

	commit(version + 1)

	if got := countOf(rec.takeTxns()); got.size != 1 || got.existence != 0 {
		t.Fatalf(
			"append: %d size, %d existence transactions, want 1 and 0",
			got.size,
			got.existence,
		)
	}

	commit(version + 2)

	if got := countOf(rec.takeTxns()); got.size != 1 || got.existence != 1 {
		t.Fatalf(
			"overwrite: %d size, %d existence transactions, want 1 and 1",
			got.size,
			got.existence,
		)
	}

	if _, err := fs.Store.Existence().Commit(t.Context(), nil, &metadata.MarksWrite{
		Marks: []entity.SyncMark{{Stream: 1, Segment: 1, Through: 4096}},
	}); err != nil {
		t.Fatalf("write the marks: %v", err)
	}

	if got := rec.takeTxns(); !slices.Equal(got, []txnKeys{{marks: true, other: true}}) {
		t.Fatalf("marks: %+v, want one marks transaction and nothing else", got)
	}
}

type txnCounts struct {
	size, existence, marks int
}

func countOf(txns []txnKeys) txnCounts {
	var c txnCounts

	for _, t := range txns {
		if t.size {
			c.size++
		}

		if t.existence {
			c.existence++
		}

		if t.marks {
			c.marks++
		}
	}

	return c
}

func TestAppendBurstError(t *testing.T) {
	marks := txnKeys{marks: true, other: true}
	share := txnKeys{other: true}
	size := txnKeys{size: true, other: true}

	for _, tc := range []struct {
		name                  string
		txns                  []txnKeys
		wantMarks, wantOthers int
		wantErr               bool
	}{
		{"nothing committed", nil, 0, 0, false},
		{"one marks transaction", []txnKeys{marks}, 1, 0, false},
		{"three marks transactions", []txnKeys{marks, marks, marks}, 3, 0, false},
		{"one share transaction", []txnKeys{share}, 0, 1, false},
		{"a marks and a share transaction", []txnKeys{share, marks}, 1, 1, false},
		{"one grouped existence commit", []txnKeys{size}, 0, 0, true},
		{"two grouped existence commits", []txnKeys{size, size}, 0, 0, true},
		{"a marks transaction and a grouped commit", []txnKeys{marks, size}, 1, 0, true},
		{"a commit per file", slices.Repeat([]txnKeys{size}, 64), 0, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gotMarks, gotOthers, err := appendBurstError(tc.txns)
			if (err != nil) != tc.wantErr {
				t.Fatalf("appendBurstError = %v, want an error: %v", err, tc.wantErr)
			}

			if gotMarks != tc.wantMarks || gotOthers != tc.wantOthers {
				t.Fatalf(
					"appendBurstError = %d marks, %d others, want %d and %d",
					gotMarks,
					gotOthers,
					tc.wantMarks,
					tc.wantOthers,
				)
			}
		})
	}
}
