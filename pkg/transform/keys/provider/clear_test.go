package provider

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/transform/keys"
	"github.com/cubbit/dittofs/pkg/transform/keystest"
)

// With the key lock at 1 and an object under the current export key 17
// ahead, which every write refuses, ClearAheadKeysObject puts the committed
// records at 2 under the current key, moves the lock there and logs the
// clear at Warn; the next write then puts at 3. A clear that puts nothing,
// or puts anywhere but the lock's next sequence, fails here.
func TestClearAheadKeysObjectClearsAnObjectPastTheBound(t *testing.T) {
	prof.Watch(t, prof.Options{})

	ctx := context.Background()
	var log bytes.Buffer
	f := newWriterFixture(t, keystest.NewRecords(), Deps{Logger: slog.New(slog.NewTextHandler(&log, nil))})
	ns := entity.NewNamespaceID()
	if err := f.p.CreateKeys(ctx, ns, true); err != nil {
		t.Fatalf("CreateKeys: %v", err)
	}
	plant(t, f, ns, 1+maxAhead+1)
	if err := f.p.write(ctx, ns, adding(t, f.p, ns, "refused")); !errors.Is(err, errKeysObjectAhead) {
		t.Fatalf("write before the clear = %v, want errKeysObjectAhead", err)
	}
	b := f.buckets.of(ns)
	b.putSeqs()

	if err := f.p.ClearAheadKeysObject(ctx, ns); err != nil {
		t.Fatalf("ClearAheadKeysObject: %v", err)
	}
	if got := b.putSeqs(); !slices.Equal(got, []uint64{2}) || f.seq(t, ns) != 2 {
		t.Errorf("clear put at %v with key lock %d, want one put at 2 and the lock there", got, f.seq(t, ns))
	}
	if o := f.object(t, ns); o.seq != 2 || !sameRows(o.rows, loadRows(t, f.records, ns)) {
		t.Errorf("object after the clear at %d holding %d rows, want 2 holding the committed records", o.seq, len(o.rows))
	}
	want := fmt.Sprintf("namespace=%s object_seq=%d lock_seq=1", ns, 1+maxAhead+1)
	if l := log.String(); !strings.Contains(l, "level=WARN") || !strings.Contains(l, "is cleared") || !strings.Contains(l, want) {
		t.Errorf("log %q, want the clear at Warn with %q", l, want)
	}

	if err := f.p.write(ctx, ns, adding(t, f.p, ns, "next")); err != nil {
		t.Fatalf("write after the clear: %v", err)
	}
	if got := b.putSeqs(); !slices.Equal(got, []uint64{3}) || f.seq(t, ns) != 3 {
		t.Errorf("write after the clear put at %v with key lock %d, want one put at 3 and the lock there", got, f.seq(t, ns))
	}
}

// ClearAheadKeysObject refuses every state but an object under the current
// export key past the bound, with ErrKeysObjectNotAhead, putting nothing and
// leaving the bucket's bytes and the key lock as they were: an object at the
// lock, one at the bound, which a write adopts, one under an export key since
// rotated, one that does not authenticate, and a namespace with no keys. A
// clear that takes any of them as one to clear fails here.
func TestClearAheadKeysObjectRefusesAnyOtherState(t *testing.T) {
	prof.Watch(t, prof.Options{})

	// encodeAt puts o at seq, sealed under key.
	encodeAt := func(t *testing.T, f writerFixture, ns entity.NamespaceID, o keysObject, seq uint64, key []byte) {
		t.Helper()
		o.seq = seq
		body, err := encodeKeysObject(o, key)
		if err != nil {
			t.Fatalf("encode the object at %d: %v", seq, err)
		}
		if err := f.buckets.of(ns).Wrapper.PutControl(context.Background(), remote.RoleKeys, body); err != nil {
			t.Fatalf("put the object at %d: %v", seq, err)
		}
	}

	for _, tc := range []struct {
		name   string
		create bool
		bucket func(t *testing.T, f writerFixture, ns entity.NamespaceID)
	}{
		{"an object at the key lock", true, func(*testing.T, writerFixture, entity.NamespaceID) {}},
		{"an object at the bound", true, func(t *testing.T, f writerFixture, ns entity.NamespaceID) { plant(t, f, ns, 1+maxAhead) }},
		{"an object under a rotated export key", true, func(t *testing.T, f writerFixture, ns entity.NamespaceID) {
			old := f.object(t, ns)
			oldKey, err := f.p.Get(context.Background(), keys.MaterialID{Namespace: ns, Kind: kindExportKey, ID: string(old.exportKeyID)})
			if err != nil {
				t.Fatalf("Get of the export key: %v", err)
			}
			if err := f.p.write(context.Background(), ns, rotateExport(t, f, ns, exportID(2, 7), 9)); err != nil {
				t.Fatalf("rotation: %v", err)
			}
			encodeAt(t, f, ns, old, 100, oldKey)
		}},
		{"an object that does not authenticate", true, func(t *testing.T, f writerFixture, ns entity.NamespaceID) {
			encodeAt(t, f, ns, f.object(t, ns), 100, key32(5))
		}},
		{"no keys", false, func(*testing.T, writerFixture, entity.NamespaceID) {}},
	} {
		ctx := context.Background()
		f := newWriterFixture(t, keystest.NewRecords(), Deps{Logger: slog.New(slog.DiscardHandler)})
		ns := entity.NewNamespaceID()
		if tc.create {
			if err := f.p.CreateKeys(ctx, ns, true); err != nil {
				t.Fatalf("%s: CreateKeys: %v", tc.name, err)
			}
		}
		tc.bucket(t, f, ns)
		b := f.buckets.of(ns)
		b.putSeqs()
		before, _, _ := b.GetControl(ctx, remote.RoleKeys)
		lock := f.seq(t, ns)

		err := f.p.ClearAheadKeysObject(ctx, ns)
		if !errors.Is(err, ErrKeysObjectNotAhead) {
			t.Errorf("%s: ClearAheadKeysObject = %v, want ErrKeysObjectNotAhead", tc.name, err)
		}
		after, _, _ := b.GetControl(ctx, remote.RoleKeys)
		if got := b.putSeqs(); len(got) != 0 || !bytes.Equal(before, after) || f.seq(t, ns) != lock {
			t.Errorf("%s: refused clear put at %v, object changed %v, key lock %d; want no put, the object and the lock at %d unchanged", tc.name, got, !bytes.Equal(before, after), f.seq(t, ns), lock)
		}
	}
}
