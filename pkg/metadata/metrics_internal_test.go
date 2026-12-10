package metadata

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/cubbit/dittofs/pkg/metadata/kv"
	"github.com/cubbit/dittofs/pkg/metadata/kv/codec"
	"github.com/cubbit/dittofs/pkg/metadata/kv/keys"
	"github.com/cubbit/dittofs/pkg/metrics"
	"github.com/google/uuid"
	dto "github.com/prometheus/client_model/go"
)

// openMeasured opens a store over a fresh in-memory Badger, exporting its
// series in a registry of its own.
func openMeasured(t *testing.T) (*Store, kv.KV, *metrics.Registry) {
	t.Helper()
	db := memKV(t)
	if err := Init(context.Background(), db, uuid.New()); err != nil {
		t.Fatal(err)
	}
	reg := metrics.New("test", "test")
	s, err := Open(context.Background(), db, Metrics(reg))
	if err != nil {
		t.Fatal(err)
	}
	return s, db, reg
}

// sample is the series name{labels} in reg, nil when it is not exported.
func sample(t *testing.T, reg *metrics.Registry, name string, labels ...string) *dto.Metric {
	t.Helper()
	mfs, err := reg.Registry().Gather()
	if err != nil {
		t.Fatalf("Gather: %v", err)
	}
	for _, mf := range mfs {
		if mf.GetName() != "dittofs_"+name {
			continue
		}
		for _, m := range mf.GetMetric() {
			var got []string
			for _, l := range m.GetLabel() {
				got = append(got, l.GetName(), l.GetValue())
			}
			if slices.Equal(got, labels) {
				return m
			}
		}
	}
	return nil
}

// histogram is name{labels}'s count and sum, zero when it is not exported.
func histogram(t *testing.T, reg *metrics.Registry, name string, labels ...string) (uint64, float64) {
	t.Helper()
	h := sample(t, reg, name, labels...).GetHistogram()
	return h.GetSampleCount(), h.GetSampleSum()
}

// value is the counter or gauge name{labels}, zero when it is not exported.
func value(t *testing.T, reg *metrics.Registry, name string, labels ...string) float64 {
	t.Helper()
	m := sample(t, reg, name, labels...)
	if g := m.GetGauge(); g != nil {
		return g.GetValue()
	}
	return m.GetCounter().GetValue()
}

// Open exports the store's format and the backend's limits, and a store
// operation's transaction records the keys it read and wrote, its entries
// and bytes, and the time of its read and its commit.
func TestMetricsRecordATransaction(t *testing.T) {
	s, db, reg := openMeasured(t)
	if got := value(t, reg, "metadata_format_version"); got != float64(s.Format()) {
		t.Errorf("metadata_format_version = %v, want %d", got, s.Format())
	}
	lim := db.Limits()
	if got := value(t, reg, "metadata_txn_entries_limit"); got != float64(lim.TxnEntries) {
		t.Errorf("metadata_txn_entries_limit = %v, want %d", got, lim.TxnEntries)
	}
	if got := value(t, reg, "metadata_txn_bytes_limit"); got != float64(lim.TxnBytes) {
		t.Errorf("metadata_txn_bytes_limit = %v, want %d", got, lim.TxnBytes)
	}

	// NextID's update reads the allocator's counter and writes it back.
	if _, err := s.NextID(context.Background(), IDClient); err != nil {
		t.Fatal(err)
	}
	key := idKey(byte(IDClient))
	for _, c := range []struct {
		kind string
		want float64
	}{{"read", 1}, {"written", 1}} {
		if n, sum := histogram(t, reg, "metadata_txn_keys", "kind", c.kind, "op", "ids"); n != 1 || sum != c.want {
			t.Errorf("metadata_txn_keys{op=ids,kind=%s}: %d samples summing %v, want 1 of %v", c.kind, n, sum, c.want)
		}
	}
	if n, sum := histogram(t, reg, "metadata_txn_entries"); n != 1 || sum != 1 {
		t.Errorf("metadata_txn_entries: %d samples summing %v, want 1 of 1", n, sum)
	}
	// The tracked Get's key, then the Set's key and value.
	wantBytes := float64(2*len(key) + len(encodeCounter(0)))
	if n, sum := histogram(t, reg, "metadata_txn_bytes"); n != 1 || sum != wantBytes {
		t.Errorf("metadata_txn_bytes: %d samples summing %v, want 1 of %v", n, sum, wantBytes)
	}
	for _, call := range []string{"get", "commit"} {
		if n, _ := histogram(t, reg, "metadata_kv_seconds", "call", call); n != 1 {
			t.Errorf("metadata_kv_seconds{call=%s}: %d samples, want 1", call, n)
		}
	}
}

// An update's entries and bytes are its last attempt's, counted as the
// backend's limits count them: every key set or deleted, and the bytes of
// each key and value.
func TestMetricsRecordALargeTransaction(t *testing.T) {
	s, _, reg := openMeasured(t)
	const n, size = 1000, 1 << 10
	value := bytes.Repeat([]byte{1}, size)
	want := 0
	if err := s.kv.Update(context.Background(), func(tx kv.Txn) error {
		want = 0
		for i := range n {
			k := []byte{keys.KindF, byte(i), byte(i >> 8)}
			want += len(k) + len(value)
			if err := tx.Set(k, value); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if c, sum := histogram(t, reg, "metadata_txn_entries"); c != 1 || sum != n {
		t.Errorf("metadata_txn_entries: %d samples summing %v, want 1 of %d", c, sum, n)
	}
	if c, sum := histogram(t, reg, "metadata_txn_bytes"); c != 1 || sum != float64(want) {
		t.Errorf("metadata_txn_bytes: %d samples summing %v, want 1 of %d", c, sum, want)
	}
	if c, sum := histogram(t, reg, "metadata_txn_keys", "kind", "written", "op", "f"); c != 1 || sum != n {
		t.Errorf("metadata_txn_keys{op=f,kind=written}: %d samples summing %v, want 1 of %d", c, sum, n)
	}
}

// Two updates of one key that overlap: the first read it, the second wrote it
// and committed in between, so the first's commit conflicts and runs again.
// The retry counts under the key's kind and the conflict under its group.
func TestMetricsCountARealConflict(t *testing.T) {
	s, _, reg := openMeasured(t)
	ctx := context.Background()
	key := idKey(byte(IDClient))
	attempts := 0
	if err := s.kv.Update(ctx, func(tx kv.Txn) error {
		attempts++
		if _, err := tx.Get(key); err != nil && !errors.Is(err, kv.ErrNotFound) {
			return err
		}
		if attempts == 1 {
			if err := s.kv.Update(ctx, func(tx kv.Txn) error { return tx.Set(key, encodeCounter(1)) }); err != nil {
				return err
			}
		}
		return tx.Set(key, encodeCounter(2))
	}); err != nil {
		t.Fatal(err)
	}
	if attempts != 2 {
		t.Fatalf("the update ran %d times, want 2: no conflict", attempts)
	}
	if got := value(t, reg, "metadata_txn_retries_total", "op", "ids"); got != 1 {
		t.Errorf("metadata_txn_retries_total{op=ids} = %v, want 1", got)
	}
	if got := value(t, reg, "metadata_txn_conflicts_total", "area", "server"); got != 1 {
		t.Errorf("metadata_txn_conflicts_total{area=server} = %v, want 1", got)
	}
}

// A stored value that does not decode counts under its codec refusal, and
// every refusal is exported from the start, at zero.
func TestMetricsCountCodecErrors(t *testing.T) {
	s, _, reg := openMeasured(t)
	for _, kind := range []string{"version", "truncated", "trailing", "malformed"} {
		if sample(t, reg, "metadata_codec_errors_total", "kind", kind) == nil {
			t.Errorf("metadata_codec_errors_total{kind=%s} is not exported before any error", kind)
		}
	}
	for _, c := range []struct {
		value []byte
		kind  string
		err   error
	}{
		{[]byte{v1}, "truncated", codec.ErrTruncated},
		{[]byte{0xFF}, "version", codec.ErrVersion},
		{append(encodeCounter(1), 0), "trailing", codec.ErrTrailing},
	} {
		key := idKey(byte(IDClient))
		rows(t, s, key, c.value)
		s.numbers = numbers{} // drop the range a previous case cached
		if _, err := s.NextID(context.Background(), IDClient); !errors.Is(err, c.err) {
			t.Fatalf("NextID over %x: %v, want %v", c.value, err, c.err)
		}
		if got := value(t, reg, "metadata_codec_errors_total", "kind", c.kind); got != 1 {
			t.Errorf("metadata_codec_errors_total{kind=%s} = %v, want 1", c.kind, got)
		}
	}
}

// A scan's time is the backend's, and a View reports its reads under the
// first key's kind.
func TestMetricsTimeAScanInAView(t *testing.T) {
	s, _, reg := openMeasured(t)
	rows(t, s, idKey(1), encodeCounter(1), idKey(2), encodeCounter(2))
	if err := s.kv.View(context.Background(), func(r kv.Reader) error {
		for _, err := range r.Scan([]byte{keys.KindIDS}, nil) {
			if err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if n, _ := histogram(t, reg, "metadata_kv_seconds", "call", "scan"); n != 1 {
		t.Errorf("metadata_kv_seconds{call=scan}: %d samples, want 1", n)
	}
	// The rows' update read nothing; the view read both.
	if n, sum := histogram(t, reg, "metadata_txn_keys", "kind", "read", "op", "ids"); n != 2 || sum != 2 {
		t.Errorf("metadata_txn_keys{op=ids,kind=read}: %d samples summing %v, want 2 of 0 and 2", n, sum)
	}
}
