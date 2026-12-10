package badgerkv

import (
	"fmt"
	"testing"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/cubbit/dittofs/pkg/metadata/kv"
)

// samples is each value the registry answers for name, keyed by its labels'
// values joined, "" for an unlabelled series.
func samples(t *testing.T, reg *prometheus.Registry, name string) map[string]float64 {
	t.Helper()
	families, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]float64{}
	for _, f := range families {
		if f.GetName() != name {
			continue
		}
		for _, m := range f.GetMetric() {
			key := ""
			for _, l := range m.GetLabel() {
				key += l.GetValue()
			}
			v := m.GetGauge().GetValue()
			if m.GetCounter() != nil {
				v = m.GetCounter().GetValue()
			}
			out[key] = v
		}
	}
	return out
}

// A store whose writes reached a table reports that table: its LSM bytes and
// level 0's tables and bytes are non-zero, and the block cache counts the read
// that went to it.
func TestCollectReportsTheTables(t *testing.T) {
	const (
		keys     = 64
		valueLen = 1 << 10
	)
	dir := t.TempDir()
	s := open(t, Options{Dir: dir})
	value := make([]byte, valueLen)
	if err := s.Update(t.Context(), func(tx kv.Txn) error {
		for i := range keys {
			if err := tx.Set(fmt.Appendf(nil, "k%04d", i), value); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("write: %v", err)
	}
	// Close flushes the memtable to a level 0 table, so the reopened store
	// holds every write in a table.
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = open(t, Options{Dir: dir})
	t.Cleanup(func() { _ = s.Close() })
	if err := s.View(t.Context(), func(r kv.Reader) error {
		_, err := r.Get([]byte("k0000"))
		return err
	}); err != nil {
		t.Fatalf("read back: %v", err)
	}
	reg := prometheus.NewRegistry()
	reg.MustRegister(s)

	if got := samples(t, reg, "dittofs_metadata_badger_lsm_bytes")[""]; got <= 0 {
		t.Errorf("lsm bytes = %v, want > 0", got)
	}
	var tables, bytes float64
	for _, v := range samples(t, reg, "dittofs_metadata_badger_level_tables") {
		tables += v
	}
	for _, v := range samples(t, reg, "dittofs_metadata_badger_level_bytes") {
		bytes += v
	}
	if tables <= 0 || bytes <= 0 {
		t.Errorf("level tables = %v, bytes = %v over every level, want both > 0", tables, bytes)
	}
	limits := samples(t, reg, "dittofs_metadata_badger_level_bytes_limit")
	if len(limits) == 0 {
		t.Error("level bytes limit: no series, want one per level from 1")
	}
	if v, ok := limits["0"]; ok {
		t.Errorf("level bytes limit for level 0 = %v, want no series: Badger sets level 0 no byte target", v)
	}
	hits := samples(t, reg, "dittofs_metadata_badger_cache_hits_total")
	misses := samples(t, reg, "dittofs_metadata_badger_cache_misses_total")
	if _, ok := hits["block"]; !ok || hits["block"]+misses["block"] <= 0 {
		t.Errorf("block cache hits = %v, misses = %v, want a series each counting the read", hits, misses)
	}
}

// A closed store answers no series rather than reading a closed database.
func TestCollectAfterClose(t *testing.T) {
	s := open(t, Options{Dir: t.TempDir()})
	reg := prometheus.NewRegistry()
	reg.MustRegister(s)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if got := samples(t, reg, "dittofs_metadata_badger_lsm_bytes"); len(got) != 0 {
		t.Errorf("lsm bytes after close = %v, want no series", got)
	}
}
