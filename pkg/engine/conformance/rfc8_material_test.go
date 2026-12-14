//go:build engine_offload

package conformance

import (
	"bytes"
	"errors"
	"slices"
	"testing"

	"github.com/cubbit/dittofs/pkg/engine/enginetest"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/transform/keys"
	"github.com/cubbit/dittofs/pkg/vfs/vfserr"
)

// §10.4 destroyed material, every leg but the crash before Unmark, which is
// TestRFC8A_DestroyedMaterialCrashBeforeUnmark. Each leg is a subtest over a
// fixture of its own, since a destroy outlives it.
func TestRFC8A_DestroyedMaterial(t *testing.T) {
	// A data key destroyed while the journal holds chunks its blocks cover:
	// once the destroy notice's Unmark has run those extents carry no bit,
	// still read from the journal with no get, are offloaded again under the
	// fresh current material and read back; a remote-only chunk it covered
	// reads Lost, not corrupt.
	t.Run("data-key", func(t *testing.T) {
		f := offloadFixture(t)
		_, held := f.File("held")
		p := pattern(mebi, 90)
		offWrite(t, f, held, 0, p)
		ageOut(f)
		offPass(t, f)
		evicted := cold(t, f, "evicted", pattern(mebi, 91))
		if got := f.Offloaded(held); len(got) == 0 {
			t.Fatal("the journal marks nothing of the held file before the destroy, so no lost bit is checked")
		}

		f.DestroyDataKey(f.Share.Namespace)
		waitFor(t, "the destroy notice's Unmark of the held file", func() bool { return len(f.Offloaded(held)) == 0 })
		gets, stop := refuseGets(t, f.Remote())
		if got := offRead(t, f, held, 0, mebi); !bytes.Equal(got, p) {
			t.Error("after the destroy the held file reads other than its bytes: they left the journal")
		}
		noGet(t, gets, "the read of the held file after the destroy")
		stop()
		offPass(t, f)
		evictMarked(t, f, held, mebi)
		if got := offRead(t, f, held, 0, mebi); !bytes.Equal(got, p) {
			t.Error("offloaded again under current material, the held file reads other than its bytes")
		}
		if _, err := readInto(t, f, evicted, 0, make([]byte, mebi)); !errors.Is(err, vfserr.ErrLost) || errors.Is(err, vfserr.ErrCorrupt) {
			t.Errorf("the remote-only chunk under the destroyed key = %v, want ErrLost, not corrupt", err)
		}
	})

	// The master key wrapping a pinned data key destroyed between the
	// attempt's pin and its Commit: the commit transaction refuses.
	t.Run("master-key", func(t *testing.T) {
		f := offloadFixture(t)
		_, id := f.File("a")
		offWrite(t, f, id, 0, pattern(mebi, 92))
		ageOut(f)
		entered, release := f.HoldBetweenPinAndCommit()
		passed := goPass(t, f)
		recv(t, entered, "the attempt between its pin and its commit")
		f.DestroyMasterKey()
		release()
		if err := recv(t, passed, "the pass"); err == nil {
			t.Error("the pass whose master key was destroyed after its pin returned nil, want its commit refused")
		}
		if got := carvedOf(t, f, id, 0, mebi); len(got) != 0 {
			t.Errorf("after the refused commit refs cover %v, want none", got)
		}
	})

	// A pinned material's key record marked destroyed between pin and
	// Commit, as an operator's declared loss does: the commit refuses, the
	// attempt is abandoned, no block commits under that material, and the
	// extents are offered again under current material.
	t.Run("record-marked", func(t *testing.T) {
		f := offloadFixture(t)
		_, id := f.File("a")
		p := pattern(mebi, 93)
		offWrite(t, f, id, 0, p)
		ageOut(f)
		entered, release := f.HoldBetweenPinAndCommit()
		passed := goPass(t, f)
		recv(t, entered, "the attempt between its pin and its commit")
		f.MarkRecordDestroyed(f.Share.Namespace)
		release()
		if err := recv(t, passed, "the pass"); err == nil {
			t.Error("the pass whose key record was marked destroyed after its pin returned nil, want its commit refused")
		}
		abandoned := stored(t, f.Remote())
		if len(abandoned) != 1 {
			t.Fatalf("the refused attempt stored %v, want one block", abandoned)
		}
		intent, _ := f.BlockRecords(entity.BlockName(abandoned[0]))
		if gone := retired(t, f, abandoned[0]); intent || !gone {
			t.Errorf("the refused attempt's block %v: intent %v, retired %v; want it abandoned, its record retired", abandoned[0], intent, gone)
		}
		if got := carvedOf(t, f, id, 0, mebi); len(got) != 0 {
			t.Errorf("after the refused commit refs cover %v, want no block committed under that material", got)
		}
		offPass(t, f)
		if objs := stored(t, f.Remote()); len(objs) != 2 || !slices.Contains(objs, abandoned[0]) {
			t.Errorf("after the re-offer the store holds %v, want %v and one new block", objs, abandoned[0])
		}
		evictMarked(t, f, id, mebi)
		if got := offRead(t, f, id, 0, mebi); !bytes.Equal(got, p) {
			t.Error("offered again under current material, the file reads other than its bytes")
		}
	})

	// A destroy between an attempt's Commit and its Mark leaves the extents
	// unmarked: the notice's Unmark is held until the Mark has run, so only
	// Mark's own check of the material keeps the bits off.
	t.Run("commit-to-mark", func(t *testing.T) {
		f := offloadFixture(t)
		_, id := f.File("a")
		offWrite(t, f, id, 0, pattern(mebi, 94))
		ageOut(f)
		unmark, releaseUnmark := f.HoldNextUnmark()
		entered, release := f.HoldBetweenCommitAndMark()
		passed := goPass(t, f)
		recv(t, entered, "the attempt between its commit and its mark")
		f.DestroyDataKey(f.Share.Namespace)
		recv(t, unmark, "the destroy notice's Unmark")
		release()
		recv(t, passed, "the pass") // its answer is the destroy's, of no matter here
		if got := f.Offloaded(id); len(got) != 0 {
			t.Errorf("after a destroy between Commit and Mark, the notice's Unmark still held, the journal marks %v, want the extents unmarked by Mark's own check", got)
		}
		releaseUnmark()
	})

	// The current material destroyed with no replacement: the next pass
	// refuses at Intent, puts nothing, and leaves the content dirty and held.
	t.Run("no-current", func(t *testing.T) {
		f := offloadFixture(t)
		_, id := f.File("a")
		p := pattern(mebi, 95)
		offWrite(t, f, id, 0, p)
		ageOut(f)
		f.DestroyCurrent(f.Share.Namespace)
		// decision: RFC 8 names no error for a pass with no current material,
		// and the provider answers a destroyed key destroyed or, while it
		// cannot tell yet, unavailable; either is the refusal at Intent.
		if err := f.RunPass(bounded(t), f.Share.ID); !errors.Is(err, keys.ErrMaterialDestroyed) && !errors.Is(err, keys.ErrMaterialUnavailable) {
			t.Errorf("the pass with no current material = %v, want it refused at Intent with %v or %v", err, keys.ErrMaterialDestroyed, keys.ErrMaterialUnavailable)
		}
		if objs := stored(t, f.Remote()); len(objs) != 0 {
			t.Errorf("the refused pass stored %v, want nothing put", objs)
		}
		if got := f.Offloaded(id); len(got) != 0 {
			t.Errorf("after the refused pass the journal marks %v, want the content dirty", got)
		}
		if got := offRead(t, f, id, 0, mebi); !bytes.Equal(got, p) {
			t.Error("after the refused pass the file reads other than its held bytes")
		}
	})
}

// A crash after a data key's destroy and before the destroy notice's Unmark
// of the extents it covered, the Unmark held: the reseed clears the bits
// before any of those extents is evicted, and the content is offered again
// under current material.
func TestRFC8A_DestroyedMaterialCrashBeforeUnmark(t *testing.T) {
	f := enginetest.New(t, enginetest.WithCarver(), enginetest.WithChain(), enginetest.WithSyncer(), enginetest.WithRefs())
	_, id := f.File("a")
	p := pattern(mebi, 96)
	offWrite(t, f, id, 0, p)
	ageOut(f)
	offPass(t, f)
	entered, release := f.HoldNextUnmark()
	f.DestroyDataKey(f.Share.Namespace)
	recv(t, entered, "the destroy notice's Unmark")
	if got := f.Offloaded(id); len(got) == 0 {
		t.Fatal("the bits were cleared before the crash, so no crash before Unmark is checked")
	}
	f.Crash()
	release() // the dead process's Unmark, which reaches nothing after the crash

	if got := f.Offloaded(id); len(got) != 0 {
		t.Errorf("after the restart the journal marks %v, want the reseed to have cleared the destroyed material's bits", got)
	}
	gets, stop := refuseGets(t, f.Remote())
	if got := offRead(t, f, id, 0, mebi); !bytes.Equal(got, p) {
		t.Error("after the restart the file reads other than its bytes: an extent was evicted before the reseed")
	}
	noGet(t, gets, "the read after the restart")
	stop()
	offPass(t, f)
	evictMarked(t, f, id, mebi)
	if got := offRead(t, f, id, 0, mebi); !bytes.Equal(got, p) {
		t.Error("offered again under current material, the file reads other than its bytes")
	}
}

// §3.2 no gate is safety: with suspension, pins and health gating off and
// eviction as eager as it can be, every other Group A check passes. The
// rerun of every TestRFC8A_* row under WithoutGates, each a subtest of this
// one, is the gates' switch's to build; until it exists the row ends in a
// failure naming it, so the row stays red after the switch lands, whatever
// its round trip shows.
func TestRFC8A_NoGateIsSafety(t *testing.T) {
	f := enginetest.New(t, enginetest.WithoutGates(), enginetest.WithCarver(), enginetest.WithChain(), enginetest.WithSyncer())
	p := pattern(mebi, 97)
	id := cold(t, f, "a", p)
	if got := offRead(t, f, id, 0, mebi); !bytes.Equal(got, p) {
		t.Error("with no gate the offloaded and evicted file reads other than its bytes")
	}
	t.Error("the Group A rerun under no gates is not built")
}
