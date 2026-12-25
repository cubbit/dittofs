package engine_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/pkg/engine"
	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/metadatatest"
	"github.com/cubbit/dittofs/pkg/vfs/vfserr"
)

// startHanding starts the rig's engine at restartAt with share one, share two
// and extra, and fails the test if Start does.
func (r *rig) startHanding(t *testing.T, extra engine.Share) {
	t.Helper()
	r.atRestart()
	if err := r.e.Start(t.Context(), []engine.Share{r.one, r.two, extra}); err != nil {
		t.Fatalf("Start = %v, want nil: a refused share stops no other", err)
	}
}

// heldBackFor checks that Stats names share id refused, with ErrUnavailable
// naming the refused share other, that a write on it answers
// ErrDelay(DelayFrozen), and that share two, which no clone ties, is served.
func (r *rig) heldBackFor(t *testing.T, id, other entity.ShareID) {
	t.Helper()
	got := r.e.Stats().Shares[id].Refused
	if !errors.Is(got, vfserr.ErrUnavailable) || !strings.Contains(fmtErr(got), other.String()) {
		t.Errorf("share %v refused with %v, want ErrUnavailable naming the refused share %v", id, got, other)
	}
	if err := r.starter.write(t, id); !isDelay(err, vfserr.DelayFrozen) {
		t.Errorf("a write on held-back share %v = %v, want ErrDelay(DelayFrozen)", id, err)
	}
	if err := r.starter.write(t, r.two.ID); err != nil {
		t.Errorf("a write on share two, which no clone ties, = %v, want it served", err)
	}
}

func fmtErr(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// withBadSettings is sh with a setting Bind refuses.
func withBadSettings(sh engine.Share) engine.Share {
	sh.Settings.MaxAge = 0
	return sh
}

// A clone removal into share one whose source share Start refused holds share
// one back alone, instead of failing Start: the clone cannot be rebuilt
// without its source.
func TestADestinationOfACloneFromARefusedShareIsHeldBack(t *testing.T) {
	r := newRig(t)
	src := r.sibling(t, "source")
	r.cloneInto(t, src, r.newFile2(t, "dst"), entity.VersionOf(7))

	r.startHanding(t, withBadSettings(src))

	r.heldBackFor(t, r.one.ID, src.ID)
	r.wantPosted(t, 0)
}

// The source of a clone into a share Start refused is held back too, so no
// write reaches the cloned range before the clone is done: whether the clone
// is a removal the store holds or a marker the journal holds.
func TestTheSourceOfACloneIntoARefusedShareIsHeldBack(t *testing.T) {
	for _, c := range []struct {
		name  string
		clone func(r *rig, dst engine.Share, f, src entity.FileID)
	}{
		{"from its removal", func(r *rig, dst engine.Share, f, src entity.FileID) {
			spec := entity.CloneSpec{SrcShare: r.one.ID, Src: src, Len: 4096, AsOf: entity.VersionOf(1)}
			op := metadata.CloneOp{Share: dst.ID, File: f, Spec: spec, Version: entity.VersionOf(7), Time: committed}
			if err := r.fs.Store.Existence().Clone(t.Context(), op, nil); err != nil {
				t.Fatal(err)
			}
		}},
		{"from its journal marker", func(r *rig, dst engine.Share, f, src entity.FileID) {
			spec := journal.CloneSpec{SrcShare: journal.ShareID(r.one.ID), Src: journal.NewFileID(src), Len: 4096}
			if _, err := r.handle(t, dst.Tag).CloneTarget(t.Context(), journal.NewFileID(f), spec); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t)
			dst := r.sibling(t, "destination")
			src := r.fileIn(t, r.one, "src")
			r.commitSize(t, r.one.ID, src, 8192)
			c.clone(r, dst, r.fileIn(t, dst, "dst"), src)

			r.startHanding(t, withBadSettings(dst))

			r.heldBackFor(t, r.one.ID, dst.ID)
		})
	}
}

// A share the journal match refuses holds back the other share of an
// unfinished clone, as a share refused for its settings does: a source left
// unmatched does not fail Start, and a destination left unmatched leaves no
// write into its source's cloned range before the clone is done.
func TestACloneOfAnUnmatchedShareHoldsItsOtherShareBack(t *testing.T) {
	perDevice := withStartDeps(func(d *engine.Deps) { d.JournalPerDevice = true })

	t.Run("the source unmatched", func(t *testing.T) {
		r := newRig(t, perDevice)
		src := r.sibling(t, "source")
		r.cloneInto(t, src, r.newFile2(t, "dst"), entity.VersionOf(7))
		r.unplace(t, src)
		r.startHanding(t, src)
		r.heldBackFor(t, r.one.ID, src.ID)
	})

	t.Run("the destination unmatched", func(t *testing.T) {
		r := newRig(t, perDevice)
		dst := r.sibling(t, "destination")
		src := r.fileIn(t, r.one, "src")
		r.commitSize(t, r.one.ID, src, 8192)
		r.cloneFrom(t, dst, src)
		r.unplace(t, dst)
		r.startHanding(t, dst)
		r.heldBackFor(t, r.one.ID, dst.ID)
	})
}

// A share the placement holds back at a retried open holds back the other
// share of an unfinished clone, as at Start: the retry attaches the device
// with that share refused, rather than failing for want of the clone's source.
func TestALateAttachHoldsBackACloneOfAHeldShare(t *testing.T) {
	r := newRig(t, withOpens(unsuitable()), withStartDeps(func(d *engine.Deps) { d.JournalPerDevice = true }))
	src := r.sibling(t, "source")
	r.cloneInto(t, src, r.newFile2(t, "dst"), entity.VersionOf(7))
	r.startHanding(t, src)
	r.unplace(t, src)
	r.retry(t, retryEvery)
	eventually(t, "the retried open attaches share two", func() bool { return r.refused(r.two.ID) == nil })
	r.heldBackFor(t, r.one.ID, src.ID)
	if got := r.refused(src.ID); got == nil || !strings.Contains(got.Error(), "name no journal of this node's devices") {
		t.Errorf("the clone's source refused with %v, want the journal match naming it", got)
	}
}

// unplace places every shard of share s on a journal no device holds, so the
// journal match refuses s.
func (r *rig) unplace(t *testing.T, s engine.Share) {
	t.Helper()
	if err := metadatatest.PlaceShard(t.Context(), r.db, r.fs.Store, s.ID, s.Shard, journal.JournalID{0xee}); err != nil {
		t.Fatalf("place share %v on a journal no device holds: %v", s.ID, err)
	}
}

// A share the match refused at Start holds back the other share of an
// unfinished clone at a retried open too, though the retry's device is not
// its own.
func TestALateAttachHoldsBackACloneOfAShareUnmatchedAtStart(t *testing.T) {
	perDevice := withStartDeps(func(d *engine.Deps) { d.JournalPerDevice = true })

	t.Run("the source unmatched", func(t *testing.T) {
		r := newRig(t, withOpens(unsuitable()), perDevice)
		src := r.sibling(t, "source")
		r.cloneInto(t, src, r.newFile2(t, "dst"), entity.VersionOf(7))
		r.unplace(t, src)
		r.startHanding(t, src)
		r.retry(t, retryEvery)
		eventually(t, "the retried open attaches share two", func() bool { return r.refused(r.two.ID) == nil })
		r.heldBackFor(t, r.one.ID, src.ID)
	})

	t.Run("the destination unmatched", func(t *testing.T) {
		r := newRig(t, withOpens(unsuitable()), perDevice)
		dst := r.sibling(t, "destination")
		src := r.fileIn(t, r.one, "src")
		r.commitSize(t, r.one.ID, src, 8192)
		r.cloneFrom(t, dst, src)
		r.unplace(t, dst)
		r.startHanding(t, dst)
		r.retry(t, retryEvery)
		eventually(t, "the retried open attaches share two", func() bool { return r.refused(r.two.ID) == nil })
		r.heldBackFor(t, r.one.ID, dst.ID)
	})
}

// A share the match refuses whose removal reached its offload step holds
// back no clone partner: the source of an unfinished clone into it is served.
func TestARemovedUnmatchedShareHoldsNoCloneBack(t *testing.T) {
	for _, tc := range []struct {
		name  string
		state entity.TagState
	}{
		{"offloaded", entity.TagOffloaded},
		{"forgotten", entity.TagForgotten},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, withStartDeps(func(d *engine.Deps) { d.JournalPerDevice = true }))
			dst := r.sibling(t, "destination")
			src := r.fileIn(t, r.one, "src")
			r.commitSize(t, r.one.ID, src, 8192)
			r.cloneFrom(t, dst, src)
			removeShare(t, r.fs.Store, dst, tc.state)
			r.unplace(t, dst)
			r.startHanding(t, dst)
			if r.refused(dst.ID) == nil {
				t.Fatalf("share %v refused with nil, want the journal match refusing it", dst.ID)
			}
			if got := r.refused(r.one.ID); got != nil {
				t.Errorf("share one refused with %v, want it served beside a share whose tag reads %s", got, tc.name)
			}
			if err := r.starter.write(t, r.one.ID); err != nil {
				t.Errorf("a write on share one = %v, want it served", err)
			}
		})
	}
}

// cloneFrom records phase 1 of a clone of [0, 4096) of file src of share one
// into a new file of share dst, through the store.
func (r *rig) cloneFrom(t *testing.T, dst engine.Share, src entity.FileID) {
	t.Helper()
	op := metadata.CloneOp{
		Share: dst.ID, File: r.fileIn(t, dst, "dst"), Version: entity.VersionOf(7), Time: committed,
		Spec: entity.CloneSpec{SrcShare: r.one.ID, Src: src, Len: 4096, AsOf: entity.VersionOf(1)},
	}
	if err := r.fs.Store.Existence().Clone(t.Context(), op, nil); err != nil {
		t.Fatalf("clone into share %v: %v", dst.ID, err)
	}
}
