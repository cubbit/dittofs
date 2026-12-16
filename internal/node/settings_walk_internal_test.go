package node

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv/badgerkv"
	"github.com/cubbit/dittofs/pkg/settings"
)

// cancelingView wraps a real settings view and cancels its context after the
// tenth row it lists, then goes on listing, as a store that ignores its
// context does.
type cancelingView struct {
	entity.SettingsReader
	cancel context.CancelFunc
}

func (v cancelingView) AllSettings(ctx context.Context, after entity.SettingKey) iter.Seq2[entity.Setting, error] {
	return func(yield func(entity.Setting, error) bool) {
		i := 0

		for s, err := range v.SettingsReader.AllSettings(ctx, after) {
			if i++; i == 10 {
				v.cancel()
			}

			if !yield(s, err) {
				return
			}
		}
	}
}

// A walk whose context ends while the store goes on listing ends with that
// error, so Read gives no snapshot: a walk cut short is never published as a
// whole one.
func TestSettingsWalkCancelledMidWalkReadsAsAnError(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	db, err := badgerkv.Open(badgerkv.Options{})
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = db.Close() })

	if err := metadata.Init(ctx, db, uuid.New()); err != nil {
		t.Fatal(err)
	}

	st, err := metadata.Open(ctx, db)
	if err != nil {
		t.Fatal(err)
	}

	for i := range 300 {
		s := entity.Setting{
			Scope: entity.SettingScope{Kind: entity.ScopeInstallation},
			Key:   fmt.Sprintf("pad.k%04d", i),
			Value: []byte("v"),
		}
		if _, err := st.ControlPlane().PutSetting(ctx, s, 0); err != nil {
			t.Fatalf("put %s: %v", s.Key, err)
		}
	}

	table := settings.Table{}
	w := &settingsWalk{
		view:  cancelingView{SettingsReader: st.Nodes(), cancel: cancel},
		table: table,
		bound: func() <-chan struct{} { return make(chan struct{}) },
		rows:  map[string][]entity.Setting{},
	}

	snap, _, err := settings.Read(ctx, w, table, entity.NodeID{})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Read of a walk cancelled mid-listing: error %v, want context.Canceled", err)
	}

	if snap != nil {
		t.Fatalf("Read of a walk cancelled mid-listing gave a snapshot, want none")
	}
}

// paddedStore is a real store holding n installation settings of no section,
// which the walk lists and no section claims.
func paddedStore(t *testing.T, n int) *metadata.Store {
	t.Helper()

	db, err := badgerkv.Open(badgerkv.Options{})
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = db.Close() })

	if err := metadata.Init(t.Context(), db, uuid.New()); err != nil {
		t.Fatal(err)
	}

	st, err := metadata.Open(t.Context(), db)
	if err != nil {
		t.Fatal(err)
	}

	for i := range n {
		s := entity.Setting{
			Scope: entity.SettingScope{Kind: entity.ScopeInstallation},
			Key:   fmt.Sprintf("pad.k%04d", i),
			Value: []byte("v"),
		}
		if _, err := st.ControlPlane().PutSetting(t.Context(), s, 0); err != nil {
			t.Fatalf("put %s: %v", s.Key, err)
		}
	}

	return st
}

// A walk arms its bound once per page the store reads, 256 rows each, never
// once per row: 1000 rows are four reads, at 0, 256, 512 and 768 rows, and no
// fifth, since the last read holds 232 rows, fewer than a page, which ends the
// listing.
func TestSettingsWalkArmsItsBoundOncePerPage(t *testing.T) {
	st := paddedStore(t, 1000)

	var waits []int

	w := &settingsWalk{
		view:    st.Nodes(),
		bound:   func() <-chan struct{} { return make(chan struct{}) },
		waiting: func(seen int) { waits = append(waits, seen) },
		rows:    map[string][]entity.Setting{},
	}

	if _, _, err := settings.Read(t.Context(), w, settings.Table{}, entity.NodeID{}); err != nil {
		t.Fatalf("Read of a walk of 1000 rows: %v", err)
	}

	if want := []int{0, 256, 512, 768}; !slices.Equal(waits, want) {
		t.Fatalf("waits armed after %d rows (%d in all), want %v", waits, len(waits), want)
	}
}

// heldView wraps a real settings view and holds its listing at row at until
// the context ends, as a store stuck reading a later page.
type heldView struct {
	entity.SettingsReader
	at int
}

func (v heldView) AllSettings(
	ctx context.Context,
	after entity.SettingKey,
) iter.Seq2[entity.Setting, error] {
	return func(yield func(entity.Setting, error) bool) {
		i := 0

		for s, err := range v.SettingsReader.AllSettings(ctx, after) {
			if i == v.at {
				<-ctx.Done()

				return
			}

			i++

			if !yield(s, err) {
				return
			}
		}
	}
}

// A walk that times out names the rows it had read, so its error tells it
// apart from the counters read's, which has the same bound.
func TestSettingsWalkTimeoutNamesTheRowsRead(t *testing.T) {
	st := paddedStore(t, 300)
	arms := 0

	w := &settingsWalk{
		view: heldView{SettingsReader: st.Nodes(), at: 256},
		bound: func() <-chan struct{} {
			arms++
			if arms == 1 {
				return make(chan struct{})
			}

			fired := make(chan struct{})
			close(fired)

			return fired
		},
		rows: map[string][]entity.Setting{},
	}

	var got error

	// A backstop: a walk that never times out ends here and fails on its assertion.
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	for _, err := range w.AllSettings(ctx, entity.SettingKey{}) {
		if err != nil {
			got = err
		}
	}

	want := "the store did not answer within 20s, after 256 rows"
	if got == nil || got.Error() != want {
		t.Fatalf("the walk held at its second page: error %v, want %q", got, want)
	}
}

// restartShare is the scope of the i-th share restartStore stands up.
func restartShare(i int) entity.SettingScope {
	return entity.SettingScope{
		Kind: entity.ScopeShare,
		ID:   [16]byte{0xb7, 14: byte(i >> 8), 15: byte(i)},
	}
}

// restartStore is a store under the node's table, its sections stood up by
// sectionSeeds, with a journal_limit and an atime row at each of shares
// shares.
func restartStore(t *testing.T, shares int) *metadata.Store {
	t.Helper()

	st := tableStore(t)

	err := st.ControlPlane().
		Write(t.Context(), entity.WriteMeta{}, func(tx entity.ControlPlaneTx) error {
			return tx.PutSecret(seedCredential, 0)
		})
	if err != nil {
		t.Fatalf("put the seeded credential's secret: %v", err)
	}

	for _, row := range sectionSeeds {
		putBeneathCheck(t, st, row)
	}

	for i := 1; i <= shares; i++ {
		putBeneathCheck(
			t,
			st,
			entity.Setting{Scope: restartShare(i), Key: "journal_limit", Value: []byte(`0`)},
		)
		putBeneathCheck(
			t,
			st,
			entity.Setting{Scope: restartShare(i), Key: "atime", Value: []byte(`"off"`)},
		)
	}

	return st
}

// restartRead is the node table's snapshot of st, which must refuse no
// section.
func restartRead(t *testing.T, st *metadata.Store) *settings.Snapshot {
	t.Helper()

	snap, refused, err := settings.Read(
		t.Context(),
		st.Nodes(),
		newTable(probeNode, nil),
		probeNode,
	)
	if err != nil {
		t.Fatalf("read the node's table: %v", err)
	}

	if len(refused) > 0 {
		t.Fatalf("read the node's table: refused %v", refused)
	}

	return snap
}

// The second diff, the one the restart-pending set is read from, allocates
// less than once more per added share after one share's journal_limit
// changed: at 200 shares fewer than 190 allocations above its count at 10.
// Catches the per-share sections, which hold no restart-class key, compared
// again on every pass: that costs about 68 allocations a share. The bound is
// not "the same count" because the race detector makes sync.Pool drop items
// at random, which moves the count by up to ten.
func TestSecondDiffSkipsPerShareSections(t *testing.T) {
	prof.Watch(t, prof.Options{})

	rec := newReconciler(newTable(probeNode, nil), newReaches())

	allocs := func(shares int) float64 {
		st := restartStore(t, shares)
		ran := restartRead(t, st)

		putBeneathCheck(
			t,
			st,
			entity.Setting{Scope: restartShare(1), Key: "journal_limit", Value: []byte(`4096`)},
		)

		cur := restartRead(t, st)

		return testing.AllocsPerRun(20, func() {
			settings.Diff(ran, rec.restartView(cur))
		})
	}

	if few, many := allocs(10), allocs(200); many-few >= 190 {
		t.Fatalf(
			"the second diff allocates %v times at 10 shares and %v at 200, "+
				"want fewer than 190 more",
			few,
			many,
		)
	}
}

// The second diff over restartView lists what it lists over the whole
// snapshot less the sections that rebuild or hold no restart-class key, and
// the restart-pending changes are the same either way: only open_state's
// change, while an adapter's port, a share's journal_limit and a share's
// atime changed beside it. Catches the view dropping a section that holds a
// restart-class key, or keeping one it should drop.
func TestRestartViewKeepsThePendingSet(t *testing.T) {
	prof.Watch(t, prof.Options{})

	rec := newReconciler(newTable(probeNode, nil), newReaches())
	st := restartStore(t, 3)
	ran := restartRead(t, st)
	installation := entity.SettingScope{Kind: entity.ScopeInstallation}
	node := entity.SettingScope{Kind: entity.ScopeNode, ID: probeNode}

	for _, row := range []entity.Setting{
		{Scope: installation, Key: "open_state.proposals_per_source", Value: []byte(`8`)},
		{Scope: node, Key: "adapters.nfs.port", Value: []byte(`12050`)},
		{Scope: restartShare(2), Key: "journal_limit", Value: []byte(`4096`)},
		{Scope: restartShare(3), Key: "atime", Value: []byte(`"relative"`)},
	} {
		putBeneathCheck(t, st, row)
	}

	cur := restartRead(t, st)
	all := settings.Diff(ran, cur)
	got := settings.Diff(ran, rec.restartView(cur))

	want := slices.DeleteFunc(slices.Clone(all), func(ch settings.Change) bool {
		return rec.reaches[ch.Section].rebuilds || rec.reaches[ch.Section].noRestart
	})
	if !slices.Equal(got, want) {
		t.Fatalf(
			"Diff over the view = %+v, want the whole diff less the dropped sections, %+v",
			got,
			want,
		)
	}

	pending := func(chs []settings.Change) []settings.Change {
		return slices.DeleteFunc(slices.Clone(chs), func(ch settings.Change) bool {
			return ch.Class != settings.Restart || rec.reaches[ch.Section].rebuilds
		})
	}

	wantPending := []settings.Change{{
		Section: openStateKey,
		Key:     "open_state.proposals_per_source",
		Class:   settings.Restart,
		Scope:   installation,
	}}
	if p := pending(all); !slices.Equal(p, wantPending) {
		t.Fatalf("restart-pending changes of the whole diff = %+v, want %+v", p, wantPending)
	}

	if p := pending(got); !slices.Equal(p, wantPending) {
		t.Fatalf("restart-pending changes over the view = %+v, want %+v", p, wantPending)
	}
}
