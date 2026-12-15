package content_test

import (
	"errors"
	"log/slog"
	"math"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cubbit/dittofs/internal/node/content"
	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv/badgerkv"
	"github.com/cubbit/dittofs/pkg/settings"
	"github.com/cubbit/dittofs/pkg/sim"
	"github.com/cubbit/dittofs/pkg/syncer"
	"github.com/cubbit/dittofs/pkg/syncer/pool"
)

var workersNode = entity.NodeID{0xb7, 15: 1}

// workersStore is a fresh in-memory control plane.
func workersStore(t *testing.T) *metadata.Store {
	t.Helper()
	db, err := badgerkv.Open(badgerkv.Options{})
	if err != nil {
		t.Fatalf("open the KV: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := metadata.Init(t.Context(), db, uuid.New()); err != nil {
		t.Fatalf("init the store: %v", err)
	}
	st, err := metadata.Open(t.Context(), db)
	if err != nil {
		t.Fatalf("open the store: %v", err)
	}
	return st
}

// workersRow is key set to value at workersNode's scope.
func workersRow(key, value string) entity.Setting {
	return entity.Setting{
		Scope:  entity.SettingScope{Kind: entity.ScopeNode, ID: workersNode},
		Key:    key,
		Value:  []byte(value),
		Schema: settings.Versions()[entity.FormatSettings].Max,
	}
}

// put writes row, through the table's Check first when checked is set, as
// the API's route does, and beneath it otherwise; it returns Check's refusal.
func put(t *testing.T, st *metadata.Store, row entity.Setting, checked bool) error {
	t.Helper()
	tb := settings.Table(content.SyncerSections())
	return st.ControlPlane().Write(t.Context(), entity.WriteMeta{}, func(tx entity.ControlPlaneTx) error {
		if checked {
			if err := tb.Check(tx, entity.RoleOperator, settings.Put(row), nil); err != nil {
				return err
			}
		}
		cur, _, err := tx.Setting(row.Scope, row.Key)
		if err != nil {
			return err
		}
		_, err = tx.PutSetting(row, cur.Generation)
		return err
	})
}

// read is SyncerWorkers over a fresh Read of st.
func read(t *testing.T, st *metadata.Store) (upload, fetch int, err error) {
	t.Helper()
	snap, _, err := settings.Read(t.Context(), st.Nodes(), settings.Table(content.SyncerSections()), workersNode)
	if err != nil {
		t.Fatalf("read the settings: %v", err)
	}
	return content.SyncerWorkers(snap, workersNode)
}

// With no row each pool runs the default, 128; a written upload_workers
// changes that count only.
func TestSyncerWorkersDefaultsAndWritten(t *testing.T) {
	t.Parallel()
	st := workersStore(t)

	if u, f, err := read(t, st); err != nil || u != 128 || f != 128 {
		t.Fatalf("no row: upload %d, fetch %d, err %v; want 128, 128, nil", u, f, err)
	}

	if err := put(t, st, workersRow("upload_workers", "64"), true); err != nil {
		t.Fatalf("write upload_workers 64: %v", err)
	}
	if u, f, err := read(t, st); err != nil || u != 64 || f != 128 {
		t.Fatalf("upload_workers 64: upload %d, fetch %d, err %v; want 64, 128, nil", u, f, err)
	}
}

// A count of 0 stored beneath the check, under either key, is refused when
// read, naming the key and the rule, never replaced by the default.
func TestSyncerWorkersRefusesStoredBadCount(t *testing.T) {
	t.Parallel()

	for _, key := range []string{"upload_workers", "fetch_workers"} {
		t.Run(key, func(t *testing.T) {
			t.Parallel()
			st := workersStore(t)

			if err := put(t, st, workersRow(key, "0"), false); err != nil {
				t.Fatalf("write %s 0 beneath the check: %v", key, err)
			}
			u, f, err := read(t, st)
			if err == nil {
				t.Fatalf("%s 0: got upload %d, fetch %d, nil error; want a refusal", key, u, f)
			}
			if !errors.Is(err, settings.ErrInvalid) {
				t.Errorf("%s 0: refusal %v is not settings.ErrInvalid", key, err)
			}
			for _, want := range []string{key, "want 1 to 4096"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("%s 0: refusal %q does not name %q", key, err, want)
				}
			}
		})
	}
}

// A count of 0 stored beneath the check under both keys is refused naming
// both, so an operator sees every bad key at once.
func TestSyncerWorkersJoinsBothRefusals(t *testing.T) {
	t.Parallel()
	st := workersStore(t)

	for _, key := range []string{"upload_workers", "fetch_workers"} {
		if err := put(t, st, workersRow(key, "0"), false); err != nil {
			t.Fatalf("write %s 0 beneath the check: %v", key, err)
		}
	}
	_, _, err := read(t, st)
	if !errors.Is(err, settings.ErrInvalid) {
		t.Fatalf("both 0: refusal %v is not settings.ErrInvalid", err)
	}
	for _, key := range []string{"upload_workers", "fetch_workers"} {
		if !strings.Contains(err.Error(), key) {
			t.Errorf("both 0: refusal %q does not name %s", err, key)
		}
	}
}

// Each count, under either key, is accepted by both the section's check and
// pool.New at that key's own field, or refused by both, so the copied rule
// cannot drift from the syncer's.
func TestSyncerWorkersRuleMatchesPool(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		key, field string
		set        func(*pool.Config, int)
		workers    func(syncer.Stats) int
	}{
		{"upload_workers", "Config.UploadWorkers",
			func(c *pool.Config, n int) { c.UploadWorkers = n }, func(s syncer.Stats) int { return s.Upload.Workers }},
		{"fetch_workers", "Config.FetchWorkers",
			func(c *pool.Config, n int) { c.FetchWorkers = n }, func(s syncer.Stats) int { return s.Fetch.Workers }},
	} {
		for _, n := range []int{-1, 0, 1, 128, 4096, 4097, 10_000, math.MaxInt32} {
			t.Run(tc.key+"/"+strconv.Itoa(n), func(t *testing.T) {
				t.Parallel()
				st := workersStore(t)

				checkErr := put(t, st, workersRow(tc.key, strconv.Itoa(n)), true)

				cfg := pool.Config{
					UploadWorkers: 128,
					FetchWorkers:  128,
					Max:           1 << 20,
					MaxDecodeLen:  1 << 20,
					HeaderCap:     1 << 20,
					BlockTarget:   4 << 20,
					MaxChunks:     1024,
					Clock:         sim.NewTestClock(time.Unix(0, 0)),
					Logger:        slog.New(slog.DiscardHandler),
				}
				tc.set(&cfg, n)
				s, poolErr := pool.New(cfg)
				if poolErr == nil {
					// Close's answer is not under test here.
					t.Cleanup(func() { _ = s.Close() })
				}

				if (checkErr == nil) != (poolErr == nil) {
					t.Fatalf("%s %d: check error %v, pool.New error %v; want both nil or both set", tc.key, n, checkErr, poolErr)
				}
				if checkErr == nil {
					if got := tc.workers(s.Stats()); got != n {
						t.Errorf("%s %d: the syncer runs %d workers, want %d", tc.key, n, got, n)
					}
					return
				}
				if !errors.Is(checkErr, settings.ErrInvalid) {
					t.Errorf("%s %d: check error %v is not settings.ErrInvalid", tc.key, n, checkErr)
				}
				for _, want := range []string{tc.key, "want 1 to 4096"} {
					if !strings.Contains(checkErr.Error(), want) {
						t.Errorf("%s %d: check error %q does not name %q", tc.key, n, checkErr, want)
					}
				}
				if !strings.Contains(poolErr.Error(), tc.field) {
					t.Errorf("%s %d: pool.New error %q does not name %s", tc.key, n, poolErr, tc.field)
				}
			})
		}
	}
}
