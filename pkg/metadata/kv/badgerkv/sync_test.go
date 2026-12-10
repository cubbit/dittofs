package badgerkv

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	badger "github.com/dgraph-io/badger/v4"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/cubbit/dittofs/pkg/metadata/kv"
	"github.com/cubbit/dittofs/pkg/metrics"
)

// syncCounts reads the sync series, by file label.
func syncCounts(reg *metrics.Registry) map[string]float64 {
	v := reg.Counter(syncsSpec)
	out := map[string]float64{}
	for _, f := range []string{"mem", "vlog", "dir"} {
		out[f] = testutil.ToFloat64(v.WithLabelValues(f))
	}
	return out
}

func set(t *testing.T, s *Store, k string, v []byte) {
	t.Helper()
	if err := s.Update(context.Background(), func(tx kv.Txn) error { return tx.Set([]byte(k), v) }); err != nil {
		t.Fatalf("Update(set %s): %v", k, err)
	}
}

// needSkips skips a test that needs the syncer to skip unchanged files, which
// it does only on Linux and off tmpfs.
func needSkips(t *testing.T, s *Store) {
	t.Helper()
	if !s.sync.skip {
		t.Skip("the syncer skips no file here: run on Linux with TMPDIR on ext4, xfs, btrfs, f2fs or bcachefs")
	}
}

// A sync after one that covered every write syncs nothing, and a write after
// it is synced again.
func TestASyncWithNothingWrittenSyncsNothing(t *testing.T) {
	reg := metrics.New("test", "test")
	s := open(t, Options{Dir: t.TempDir(), Metrics: reg})
	defer func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	}()
	needSkips(t, s)
	set(t, s, "k", []byte("v"))

	// A sync that finds a file written within the filesystem's time
	// granularity of its own start syncs it once more, so the first syncs
	// after the write may still sync; one with nothing to sync follows
	// within a few, which this bounded wait is the assertion of.
	deadline := time.Now().Add(10 * time.Second)
	for {
		before := syncCounts(reg)
		if err := s.sync.wait(); err != nil {
			t.Fatal(err)
		}
		if after := syncCounts(reg); same(before, after) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("every sync after the last write still synced a file: syncs %v", syncCounts(reg))
		}
	}

	before := syncCounts(reg)
	set(t, s, "k", []byte("w"))
	if after := syncCounts(reg); after["mem"] <= before["mem"] {
		t.Errorf("memtable WAL syncs after a write = %v, want more than %v", after["mem"], before["mem"])
	}
}

func same(a, b map[string]float64) bool {
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

// When Badger starts a new memtable WAL, the next sync syncs the new file and
// the directory.
func TestASyncCoversANewMemtable(t *testing.T) {
	const memTable = 1 << 20
	reg := metrics.New("test", "test")
	var mu sync.Mutex
	var reached []string
	dir := t.TempDir()
	// Badger refuses a value threshold above its batch size, which the
	// memtable sets; the values below stay under it, in the memtable.
	tune := func(o badger.Options) badger.Options { return o.WithValueThreshold(64 << 10) }
	s := open(t, Options{Dir: dir, Metrics: reg, MemTableSize: memTable, badger: tune, reached: func(name string) {
		mu.Lock()
		reached = append(reached, name)
		mu.Unlock()
	}})
	defer func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	}()
	first := newestMem(t, dir)
	value := bytes.Repeat([]byte{'v'}, 16<<10)
	before := syncCounts(reg)
	newMem := fmt.Sprintf("%05d.mem", first+1)
	var got []string
	for i := 0; !slices.Contains(got, newMem); i++ {
		if i == 4*memTable/len(value) {
			t.Fatalf("no %s after %d commits of %d bytes into a %d-byte memtable", newMem, i, len(value), memTable)
		}
		mu.Lock()
		reached = reached[:0]
		mu.Unlock()
		set(t, s, fmt.Sprint(i), value)
		mu.Lock()
		got = slices.Clone(reached)
		mu.Unlock()
	}
	// The old file is not asserted: Badger writes a commit to the new one,
	// so the old one needs a sync only when a commit before reached it
	// after the last sync.
	if !slices.Contains(got, ".") {
		t.Errorf("the sync that found %s synced %v, want the directory among them", newMem, got)
	}
	if after := syncCounts(reg); after["dir"] <= before["dir"] {
		t.Errorf("directory syncs = %v after a new memtable WAL, want more than %v", after["dir"], before["dir"])
	}
}

func newestMem(t *testing.T, dir string) int {
	t.Helper()
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	newest := 0
	for _, e := range ents {
		if kind, fid, ok := parseFile(e.Name()); ok && kind == ".mem" {
			newest = max(newest, fid)
		}
	}
	return newest
}

// crashImage is what a power loss would leave of a store's memtable WALs and
// value-log files, built from what the syncer synced: a file's content as it
// was when a sync began on it, and a new file's entry once the directory was
// synced after it. Badger syncs its other files itself, so a crash keeps them
// as they are.
type crashImage struct {
	dir     string
	mu      sync.Mutex
	content map[string][]byte
	entries map[string]bool // names whose directory entry is durable
	pending map[string]bool // names synced, entry not yet durable
	err     error
}

func newCrashImage(dir string) *crashImage {
	return &crashImage{dir: dir, content: map[string][]byte{}, entries: map[string]bool{}, pending: map[string]bool{}}
}

// reached is the syncer's hook. A file's content is read before its sync, so
// the image holds no more than the sync made durable.
func (c *crashImage) reached(name string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if name == "." {
		ents, err := os.ReadDir(c.dir)
		if err != nil {
			c.err = err
			return
		}
		listed := map[string]bool{}
		for _, e := range ents {
			listed[e.Name()] = true
		}
		for n := range c.pending {
			if listed[n] {
				c.entries[n] = true
			}
		}
		clear(c.pending)
		for n := range c.entries {
			if !listed[n] {
				delete(c.entries, n)
			}
		}
		return
	}
	b, err := os.ReadFile(filepath.Join(c.dir, name))
	if err != nil {
		c.err = err
		return
	}
	c.content[name] = b
	if !c.entries[name] {
		c.pending[name] = true
	}
}

// durable marks the files present now as having durable entries: Badger
// syncs the directory when it creates the files of a new store.
func (c *crashImage) durable(t *testing.T) {
	ents, err := os.ReadDir(c.dir)
	if err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, e := range ents {
		if _, _, ok := parseFile(e.Name()); ok {
			c.entries[e.Name()] = true
			delete(c.pending, e.Name())
		}
	}
}

// crash writes the image into a new directory and returns it.
func (c *crashImage) crash(t *testing.T) string {
	t.Helper()
	out := t.TempDir()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err != nil {
		t.Fatal(c.err)
	}
	ents, err := os.ReadDir(c.dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range ents {
		if _, _, ok := parseFile(e.Name()); ok || e.Name() == "LOCK" {
			continue
		}
		b, err := os.ReadFile(filepath.Join(c.dir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(out, e.Name()), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for n := range c.entries {
		if b, ok := c.content[n]; ok {
			if err := os.WriteFile(filepath.Join(out, n), b, 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	return out
}

// Every commit acknowledged before a crash reads back after it, with values
// in the memtable and in the value log, across value-log files.
func TestAcknowledgedCommitsSurviveACrash(t *testing.T) {
	const (
		threshold = 1 << 10 // values from this size go to the value log
		vlogSize  = 1 << 20 // Badger's smallest value-log file
		commits   = 120
		crashes   = 6
	)
	tune := func(o badger.Options) badger.Options {
		return o.WithValueThreshold(threshold).WithValueLogFileSize(vlogSize)
	}
	reg := metrics.New("test", "test")
	dir := t.TempDir()
	img := newCrashImage(dir)
	s := open(t, Options{Dir: dir, Metrics: reg, MemTableSize: 4 << 20, badger: tune, reached: img.reached})
	defer func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	}()
	img.durable(t)
	// Every third value goes to the value log while values that large are
	// admitted; one a store caps below the threshold stays in the memtable.
	large := min(64<<10, s.Limits().Value)
	value := func(i int) []byte {
		n := 16
		if i%3 == 0 {
			n = large
		}
		return bytes.Repeat([]byte{byte(i)}, n)
	}
	syncsBefore := s.sync.syncs.Load()
	for i := range commits {
		set(t, s, fmt.Sprintf("k%03d", i), value(i))
		if (i+1)%(commits/crashes) != 0 {
			continue
		}
		c := open(t, Options{Dir: img.crash(t), Unsynced: true, badger: tune})
		for j := range i + 1 {
			k := fmt.Sprintf("k%03d", j)
			if err := c.View(context.Background(), func(r kv.Reader) error {
				v, err := r.Get([]byte(k))
				if err != nil {
					return err
				}
				if !bytes.Equal(v, value(j)) {
					return fmt.Errorf("%d bytes, want %d of %d", len(v), len(value(j)), j)
				}
				return nil
			}); err != nil {
				t.Errorf("after a crash following commit %d: %s, acknowledged: %v", i, k, err)
			}
		}
		if err := c.Close(); err != nil {
			t.Fatal(err)
		}
		if t.Failed() {
			return
		}
	}
	if s.sync.skip {
		syncs := float64(s.sync.syncs.Load() - syncsBefore)
		if got := syncCounts(reg)["vlog"]; got >= syncs {
			t.Errorf("value-log syncs = %v over %v syncs, want fewer: a sync after a commit that wrote none skips it", got, syncs)
		}
	}
}
