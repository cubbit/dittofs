package node

import (
	"errors"
	"fmt"
	"testing"

	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/vfs/vfserr"
)

// A rebind of a share's new limit that fails names the share's own
// journal_limit row refused and retried; once a delete removed that row, it
// names the share's key at its scope instead, still retried, so the pass
// runs again rather than read the delete applied while the old limit holds.
// Another share's row is never named.
func TestShareRefusalsNameTheShareEvenWithItsRowDeleted(t *testing.T) {
	share, other := entity.ShareID{1}, entity.ShareID{2}
	at := func(id entity.ShareID) entity.SettingScope {
		return entity.SettingScope{Kind: entity.ScopeShare, ID: id}
	}
	failed := errors.New("the rebind failed")

	for _, c := range []struct {
		name string
		rows []entity.Setting
	}{
		{"its row read", []entity.Setting{
			{Scope: at(other), Key: journalLimitKey}, {Scope: at(share), Key: journalLimitKey}}},
		{"its row deleted", []entity.Setting{{Scope: at(other), Key: journalLimitKey}}},
	} {
		w := &settingsWalk{rows: map[string][]entity.Setting{journalLimitKey: c.rows}}
		got := w.shareRefusals(journalLimitKey, share, 7, failed)
		want := entity.SettingRef(at(share), journalLimitKey)
		if len(got) != 1 || !got[0].retry || got[0].rec.Generation != 7 ||
			got[0].rec.Record.Kind != want.Kind || string(got[0].rec.Record.ID) != string(want.ID) {
			t.Errorf("%s: refusals %+v, want one retried at generation 7 naming %+v", c.name, got, want)
		}
	}
}

// A rebind refused while the share is busy, the engine starts, or the
// journal forgets the tag is retried quietly; any other refusal, such as a
// store fault, a closed journal or an invalid binding, is reported.
func TestRetriedQuietly(t *testing.T) {
	for _, c := range []struct {
		err  error
		want bool
	}{
		{&vfserr.Delay{Cause: vfserr.DelayConflict}, true},
		{fmt.Errorf("engine: a store read failed: %w", vfserr.ErrUnavailable), false},
		{fmt.Errorf("engine: share x: replace its journal limit: %w", journal.ErrClosed), false},
		{fmt.Errorf("engine: share x: replace its journal limit: %w", journal.ErrHandleOpen), true},
		{fmt.Errorf("engine: share x: the shard changed: %w", vfserr.ErrInvalid), false},
		{errors.New("an unclassified failure"), false},
	} {
		if got := retriedQuietly(c.err); got != c.want {
			t.Errorf("retriedQuietly(%v) = %v, want %v", c.err, got, c.want)
		}
	}
}
