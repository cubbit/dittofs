//go:build engine_offload

package integration

import (
	"bytes"
	"errors"
	"testing"

	"github.com/cubbit/dittofs/pkg/engine/enginetest"
	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/remote/memory"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// RFC 17 V20, the offload half: with the remote tier composed, a share at its
// journal limit with dirty bytes is ErrDelay (DelayCapacity) until offload
// frees them, stays ErrDelay with the store unreachable past the deadline,
// and is ErrNoSpace at once when the store denies puts. TestV20 holds the
// rest, over the journal alone. It runs over this composition only, not
// through overBoth: the fake journal has no offload to check.
func TestV20OffloadHalf(t *testing.T) {
	t.Run("dirty bytes are a delay until offload frees them", func(t *testing.T) {
		c := offloadCompose(t)
		h, _ := c.File("f")
		g, _ := c.File("g")
		fillDirty(t, c, h)
		p := bytes.Repeat([]byte{'g'}, mib)
		if err := c.writeAtBound(t, g, p); !errors.Is(err, &vfs.Delay{Cause: vfs.DelayCapacity}) || errors.Is(err, vfs.ErrNoSpace) {
			t.Fatalf("a write past the limit with dirty bytes = %v, want ErrDelay (DelayCapacity)", err)
		}
		c.Clock.Advance(enginetest.ShareSettings.MaxAge)
		if err := c.RunPass(bounded(t), c.Share.ID); err != nil {
			t.Fatalf("offload pass: %v", err)
		}
		if _, err := c.write(t, c.admin, g, 0, p); err != nil {
			t.Errorf("the refused write's retry once offload freed the dirty bytes: %v, want served", err)
		}
		if got := c.read(t, h, 0, 1); !bytes.Equal(got, []byte{'a'}) {
			t.Errorf("the offloaded file reads %q, want %q", got, "a")
		}
	})

	t.Run("an unreachable store past the deadline is still a delay", func(t *testing.T) {
		c := offloadCompose(t)
		h, _ := c.File("f")
		g, _ := c.File("g")
		failPuts(t, c.Remote(), remote.ErrTransient)
		fillDirty(t, c, h)
		p := bytes.Repeat([]byte{'g'}, mib)
		c.Clock.Advance(enginetest.ShareSettings.MaxAge)
		for i := range 2 {
			// A pass that fails as transient is what shows the engine the store
			// is unreachable; the write after it is past the store's deadline.
			if err := c.RunPass(bounded(t), c.Share.ID); !errors.Is(err, remote.ErrTransient) {
				t.Fatalf("pass %d with the store unreachable = %v, want it failing as transient", i, err)
			}
			c.Clock.Advance(passBound)
			err := c.writeAtBound(t, g, p)
			if !errors.Is(err, &vfs.Delay{Cause: vfs.DelayCapacity}) || errors.Is(err, vfs.ErrNoSpace) {
				t.Errorf("write %d past the limit with the store unreachable = %v, want ErrDelay (DelayCapacity), never ErrNoSpace", i, err)
			}
		}
	})

	t.Run("a store denying puts is no space at once", func(t *testing.T) {
		c := offloadCompose(t)
		h, _ := c.File("f")
		g, _ := c.File("g")
		failPuts(t, c.Remote(), remote.ErrDenied)
		fillDirty(t, c, h)
		c.Clock.Advance(enginetest.ShareSettings.MaxAge)
		// A pass that fails as denied is what shows the engine the store
		// refuses puts.
		if err := c.RunPass(bounded(t), c.Share.ID); !errors.Is(err, remote.ErrDenied) {
			t.Fatalf("the pass with the store denying puts = %v, want it failing as denied", err)
		}
		// A refusal that waits for the share's pass asks the clock for a tenth of
		// passBound; one answered at once never does.
		waited := c.Clock.Armed(passBound / 10)
		if _, err := c.write(t, c.admin, g, 0, bytes.Repeat([]byte{'g'}, mib)); !errors.Is(err, vfs.ErrNoSpace) {
			t.Errorf("a write past the limit with the store denying puts = %v, want ErrNoSpace at once", err)
		}
		select {
		case <-waited:
			t.Error("the write refused with the store denying puts waited for the share's pass, want ErrNoSpace at once")
		default: // the write has answered: a wait it asked for would have closed waited
		}
	})
}

// offloadCompose is the composition with the carver, the chain and the
// syncer composed under the engine.
func offloadCompose(t *testing.T) *composition {
	t.Helper()
	return compose(t, enginetest.WithCarver(), enginetest.WithChain(), enginetest.WithSyncer())
}

// fillDirty writes h a mebibyte at a time until the share's limit refuses a
// write, each mebibyte distinct, so nothing is superseded for repack to free.
func fillDirty(t *testing.T, c *composition, h vfs.Handle) {
	t.Helper()
	for i := 0; ; i++ {
		if i > shareLimit/mib {
			t.Fatal("the share took more dirty bytes than its limit")
		}
		if _, err := c.write(t, c.admin, h, int64(i*mib), bytes.Repeat([]byte{byte('a' + i)}, mib)); err != nil {
			return
		}
	}
}

// failPuts fails every put of the remote store with err for the rest of the
// test.
func failPuts(t *testing.T, r *memory.Wrapper, err error) {
	t.Helper()
	t.Cleanup(r.Inject(memory.Rule{Op: "put"}, memory.Fail(err)))
}
