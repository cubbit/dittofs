//go:build engine_offload

package conformance

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/pkg/engine/enginetest"
	"github.com/cubbit/dittofs/pkg/syncer"
	"github.com/cubbit/dittofs/pkg/vfs/vfserr"
)

// The binding's flow rows, RFC 8 §2.1, §2.3 and §2.5, with offload on: each
// share the engine attaches holds one flow on its store, opened before the
// binding is published and closed after the share's tag is forgotten, and a
// share whose store the syncer does not know is not attached. The open flows
// are read from the syncer's own Stats.

// unknownStore is a store ID the fixture's syncer never registers: it
// registers one store, under the first ID it mints.
const unknownStore syncer.StoreID = 1 << 40

// storesRefused are the stores a share's attach is refused for: none named,
// and one the syncer does not know.
var storesRefused = []struct {
	name  string
	store syncer.StoreID
}{{"zero", 0}, {"unknown", unknownStore}}

// namesShare reports whether err names share id.
func namesShare(err error, id fmt.Stringer) bool {
	return err != nil && strings.Contains(err.Error(), id.String())
}

// A Bind of a share whose store is zero or unknown is refused naming it,
// opens no handle and no flow, and leaves the engine serving what it served.
func TestRFC8_BindRefusesAStoreTheSyncerLacks(t *testing.T) {
	for _, c := range storesRefused {
		t.Run(c.name, func(t *testing.T) {
			f := offloadFixture(t)
			ctx := t.Context()
			if n := f.OpenFlows(); n != 1 {
				t.Fatalf("flows open after start: %d, want 1, the first share's", n)
			}

			s := f.Second
			s.Store = c.store
			err := f.E.Bind(ctx, s)
			if !namesShare(err, s.ID) || !errors.Is(err, vfserr.ErrInvalid) {
				t.Fatalf("Bind with store %d = %v, want ErrInvalid naming share %v", c.store, err, s.ID)
			}
			if n := f.ShareOpens(s.Tag); n != 0 {
				t.Errorf("handles the refused Bind opened: %d, want 0", n)
			}
			if n := f.OpenFlows(); n != 1 {
				t.Errorf("flows open after the refused Bind: %d, want 1", n)
			}

			// The first share is still served, and the second binds once it
			// names the store.
			if err := f.E.Bind(ctx, f.Share); err != nil {
				t.Errorf("Bind of the served first share after the refusal: %v", err)
			}
			if err := f.E.Bind(ctx, f.Second); err != nil {
				t.Fatalf("Bind of the second share naming the store: %v", err)
			}
			if n := f.OpenFlows(); n != 2 {
				t.Errorf("flows open with both shares bound: %d, want 2", n)
			}
		})
	}
}

// A Start handed a share whose store is zero or unknown, beside a valid one,
// is refused whole naming that share, and attaches neither: no flow stays
// open (RFC 8 §12.1).
func TestRFC8_StartRefusesAStoreTheSyncerLacks(t *testing.T) {
	for _, c := range storesRefused {
		t.Run(c.name, func(t *testing.T) {
			f := offloadFixture(t)
			if err := f.E.Bind(t.Context(), f.Second); err != nil {
				t.Fatalf("Bind of the second share: %v", err)
			}

			opens := f.ShareOpens(f.Share.Tag)
			err := f.RestartAllAnsweringStart(func() { f.Second.Store = c.store })
			if !namesShare(err, f.Second.ID) || !errors.Is(err, vfserr.ErrInvalid) {
				t.Fatalf("Start with the second share's store %d = %v, want ErrInvalid naming share %v", c.store, err, f.Second.ID)
			}
			// The valid share attaches first, its flow opened before its
			// handle, so the refusal has a flow to undo.
			if got := f.ShareOpens(f.Share.Tag); got != opens+1 {
				t.Fatalf("handles opened on the valid share by the refused Start: %d, want 1", got-opens)
			}
			if n := f.OpenFlows(); n != 0 {
				t.Errorf("flows open after the refused Start: %d, want 0", n)
			}
		})
	}
}

// A Bind failing after its flow opened, at its limit write, leaves no flow
// open (RFC 8 §2.5).
func TestRFC8_FailedBindClosesItsFlow(t *testing.T) {
	f := offloadFixture(t)

	// Of the Bind's writes only its limit write sets a key of the share: the
	// incarnation raise sets its shard's.
	f.FailUpdatesSetting(func(key []byte) bool { return bytes.Contains(key, f.Second.ID[:]) })
	err := f.E.Bind(t.Context(), f.Second)
	f.FailUpdatesSetting(nil)
	// The engine names the store's error in its own, not wrapped.
	if err == nil || !strings.Contains(err.Error(), enginetest.ErrMatchedUpdate.Error()) {
		t.Fatalf("Bind with its limit write failing = %v, want the write's %q", err, enginetest.ErrMatchedUpdate)
	}

	if n := f.OpenFlows(); n != 1 {
		t.Errorf("flows open after the failed Bind: %d, want 1, the first share's", n)
	}
}

// Drop closes the share's flow only once its tag's Forget returned: a Drop
// whose Forget fails leaves the flow open, and the retried Drop closes it. A
// Drop after that answers nil too, which a second Close of the flow, refused
// by the syncer, would fail (RFC 8 §2.3).
func TestRFC8_DropClosesTheFlowAfterForget(t *testing.T) {
	f := offloadFixture(t)
	ctx := t.Context()
	if err := f.E.Bind(ctx, f.Second); err != nil {
		t.Fatalf("Bind of the second share: %v", err)
	}
	if err := f.E.Unbind(ctx, f.Second.ID, false); err != nil {
		t.Fatalf("Unbind: %v", err)
	}

	errForget := errors.New("forget refused")
	f.FailForget(errForget)
	// The engine names the journal's error in its own, not wrapped.
	if err := f.E.Drop(ctx, f.Second.ID, f.Second.Tag); err == nil || !strings.Contains(err.Error(), errForget.Error()) {
		t.Fatalf("Drop with its Forget failing = %v, want the Forget's %q", err, errForget)
	}
	if n := f.OpenFlows(); n != 2 {
		t.Errorf("flows open after the Drop whose Forget failed: %d, want 2", n)
	}

	f.FailForget(nil)
	for i := range 2 {
		if err := f.E.Drop(ctx, f.Second.ID, f.Second.Tag); err != nil {
			t.Fatalf("Drop %d after the Forget fault: %v", i+1, err)
		}
		if n := f.OpenFlows(); n != 1 {
			t.Errorf("flows open after Drop %d: %d, want 1, the first share's", i+1, n)
		}
	}
}

// Close closes every share's flow, a removed share's that a Drop whose
// Forget failed left open among them, before the syncer closes (RFC 8 §2.5
// step 4).
func TestRFC8_CloseClosesEveryFlow(t *testing.T) {
	f := offloadFixture(t)
	ctx := t.Context()
	if err := f.E.Bind(ctx, f.Second); err != nil {
		t.Fatalf("Bind of the second share: %v", err)
	}
	if err := f.E.Unbind(ctx, f.Second.ID, false); err != nil {
		t.Fatalf("Unbind: %v", err)
	}
	f.FailForget(errors.New("forget refused"))
	t.Cleanup(func() { f.FailForget(nil) })
	if err := f.E.Drop(ctx, f.Second.ID, f.Second.Tag); err == nil {
		t.Fatal("Drop with its Forget failing succeeded")
	}
	if n := f.OpenFlows(); n != 2 {
		t.Fatalf("flows open after the Drop whose Forget failed: %d, want 2", n)
	}

	if err := f.E.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if n := f.OpenFlows(); n != 0 {
		t.Errorf("flows open after Close, the syncer still open: %d, want 0", n)
	}
}
