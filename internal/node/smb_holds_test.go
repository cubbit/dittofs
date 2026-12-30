package node_test

import (
	"bytes"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/node/nodetest"
	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/kit"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfserr"
)

// holdRecall is adapters.smb.recall_timeout on the nodes below: close to the least the
// adapter takes, 35 s, since the rows wait it out on the host's clock.
const holdRecall = 36 * time.Second

// holdRows is the settings of a hold's two bounds, pending_timeout as given.
func holdRows(pending time.Duration) map[string]string {
	return map[string]string{
		"adapters.smb.recall_timeout":  fmt.Sprintf("%q", holdRecall),
		"adapters.smb.pending_timeout": fmt.Sprintf("%q", pending),
	}
}

// waits has s put off: its interim reply is in and no final one, held by what.
func (s *smbSent) waits(t *testing.T, what string) {
	t.Helper()
	select {
	case <-s.pending:
	case f := <-s.final:
		t.Fatalf("the %s that meets %s was answered %v, want STATUS_PENDING first", s.name, what, f)
	case <-time.After(durBackstop):
		t.Fatalf("the %s that meets %s got no reply in %v, want STATUS_PENDING", s.name, what, durBackstop)
	}
}

// outlives has s still put off d after it was sent.
func (s *smbSent) outlives(t *testing.T, what string, d time.Duration) {
	t.Helper()
	select {
	case f := <-s.final:
		t.Fatalf("the %s that meets %s was answered %v after %v, want it held past %v", s.name, what, f, time.Since(s.at), d)
	case <-time.After(time.Until(s.at.Add(d))):
	}
}

// ends has s answered status after its one interim reply, and no sooner than after. It
// returns the final reply.
func (s *smbSent) ends(t *testing.T, what string, status uint32, after time.Duration) smbFinal {
	t.Helper()
	var f smbFinal
	select {
	case f = <-s.final:
	case <-time.After(durBackstop):
		t.Fatalf("the %s that meets %s got no final reply in %v, want %s", s.name, what, durBackstop, smbStatus(status))
	}
	if f.err != nil || f.status != status || f.interims != 1 {
		t.Fatalf("the %s that meets %s ended with %v, want %s after 1 interim reply", s.name, what, f, smbStatus(status))
	}
	if d := time.Since(s.at); d < after {
		t.Fatalf("the %s that meets %s ended with %v after %v, want no sooner than %v", s.name, what, f, d, after)
	}
	return f
}

// answered is s's final reply, however many interim ones come before it.
func (s *smbSent) answered(t *testing.T) smbFinal {
	t.Helper()
	select {
	case f := <-s.final:
		return f
	case <-time.After(durBackstop):
	}
	t.Fatalf("a %s got no final reply in %v", s.name, durBackstop)
	return smbFinal{}
}

// atOnce has s, which is what, answered status without being held.
func (s *smbSent) atOnce(t *testing.T, what string, status uint32) {
	t.Helper()
	select {
	case f := <-s.final:
		if f.err != nil || f.status != status || f.interims != 0 && !f.slow {
			t.Errorf("%s was answered %v, want %s without being held", what, f, smbStatus(status))
		}
	case <-time.After(durBackstop):
		t.Errorf("%s got no final reply in %v, want %s", what, durBackstop, smbStatus(status))
	}
}

// smbHold is a cause that holds every WRITE to one file until it ends.
type smbHold struct {
	what         string
	status       uint32 // what a WRITE ends with at pending_timeout
	early, later *smbOpen
	fh           vfs.Handle
	off          uint64 // where the WRITEs are to go
	free         func() // ends the cause
}

// holds has each of hs hold a WRITE to pending_timeout, which ends it with the cause's
// status, then one past recall_timeout and one sent just before the cause ends, both of
// which succeed once it has. The node was built under holdRows(pending).
func (n *smbNode) holds(t *testing.T, pending time.Duration, hs ...smbHold) {
	t.Helper()
	data := func(h smbHold, seed string) []byte { return pattern(h.what+seed, fullChunk) }
	sent := make([]*smbSent, len(hs))
	write := func() {
		for i, h := range hs {
			sent[i] = h.early.writes(t, h.off, data(h, "early"), false)
		}
		for i, h := range hs {
			sent[i].waits(t, h.what)
		}
	}
	write()
	for i, h := range hs {
		sent[i].ends(t, h.what, h.status, pending)
	}

	writeRows(t, n.h, holdRows(10*time.Minute))
	write()
	for i, h := range hs {
		sent[i].outlives(t, h.what, holdRecall+time.Second)
	}
	for i, h := range hs {
		late := h.later.writes(t, h.off+fullChunk, data(h, "later"), false)
		late.waits(t, h.what)
		h.free()
		sent[i].ends(t, h.what+", now over", smbOK, holdRecall)
		late.ends(t, h.what+", now over", smbOK, 0)
		n.has(t, h.fh, h.off, append(data(h, "early"), data(h, "later")...), "the two WRITEs that met "+h.what)
	}
}

// has checks that the file under fh holds want at off.
func (n *smbNode) has(t *testing.T, fh vfs.Handle, off uint64, want []byte, what string) {
	t.Helper()
	got := make([]byte, len(want))
	r, err := n.h.Node().Service().Read(t.Context(), rootCall(), vfs.Anonymous(fh), int64(off), got)
	if err != nil || !bytes.Equal(got[:r.N], want) {
		t.Errorf("%s: read %d bytes, equal to what they wrote: %t, %v; want the %d bytes", what, r.N, bytes.Equal(got[:r.N], want), err, len(want))
	}
}

// full fills sh to the limit that why names, some of it with a file whose removal frees
// room again. From then on the node's clock is past every call's deadline, as in
// TestAFullJournalIsRetryLaterPastTheDeadline: before it, a journal full of live data is
// no space at once.
func (n *smbNode) full(t *testing.T, sh entity.Share, what, why string) smbHold {
	t.Helper()
	in := &durNode{h: n.h, sh: sh, root: entity.NewHandle(sh.ID, sh.Root)}
	room := in.file(t, "room")
	for k := range roomChunks {
		if err := writeSpared(t, n.h, sh.ID, room.File.ID, int64(k*fullChunk), pattern(fmt.Sprint("room", k), fullChunk)); err != nil {
			t.Fatalf("write the room file's chunk %d: %v", k, err)
		}
	}
	fill := in.file(t, "fill")
	accepted, err := fillToTheMaximum(t, n.h, sh.ID, fill.File.ID)
	if !errors.Is(err, vfserr.ErrNoSpace) || !strings.Contains(err.Error(), why) {
		t.Fatalf("the refusal of share %s's fill = %v after %d bytes, want no space naming %s", sh.Name, err, accepted, why)
	}
	h := smbHold{
		what: what, status: smbDiskFull, fh: fill.Handle, off: uint64(accepted),
		early: n.open(t, sh, "fill"), later: n.open(t, sh, "fill"),
	}
	clock := n.h.Clock()
	past := time.Since(clock.Now()) + pastEveryDeadline
	clock.Jump(past)
	h.free = func() {
		if _, err := n.h.Node().Service().Unlink(t.Context(), rootCall(), vfs.Target{H: in.root}, []byte("room")); err != nil {
			t.Fatalf("remove share %s's room file: %v", sh.Name, err)
		}
		clock.Jump(-past)
	}
	return h
}

// frozen freezes n's share.
func (n *smbNode) frozen(t *testing.T) smbHold {
	t.Helper()
	f := n.file(t, "frozen")
	return smbHold{
		what: "a frozen share", status: smbFileNotAvailable, fh: f.Handle,
		early: n.open(t, n.sh, "frozen"), later: n.open(t, n.sh, "frozen"),
		free: n.freezes(t),
	}
}

// freezes freezes n's share until thaw.
//
// decision: the freeze is a quiesced share, since the node has no move yet to freeze one:
// the same refusal through the same hold, but one that names no end, so pending_timeout
// bounds it. Withdrawn when a move can hold a share.
func (n *smbNode) freezes(t *testing.T) (thaw func()) {
	t.Helper()
	turnTo := func(from, to entity.ShareState) {
		t.Helper()
		if err := n.h.Store().ControlPlane().SetShareState(t.Context(), n.sh.ID, from, to); err != nil {
			t.Fatalf("share %s from %v to %v: %v", n.sh.Name, from, to, err)
		}
		caughtUp(t, n.h)
	}
	turnTo(entity.ShareEnabled, entity.ShareQuiesced)
	return func() { turnTo(entity.ShareQuiesced, entity.ShareEnabled) }
}

// stalls has the engine take store, which holds the node's commits, for stalled: 30 s on
// the node's clock after it was first asked for one.
func (n *smbNode) stalls(t *testing.T, store *heldCommits) {
	t.Helper()
	select {
	case <-store.reached:
	case <-time.After(durBackstop):
		t.Fatalf("nothing asked the store to commit in %v", durBackstop)
	}
	n.h.Clock().Advance(31 * time.Second)
}

// stored is a file of the node's share that holds p, all of it committed.
func (n *smbNode) stored(t *testing.T, name string, p []byte) vfs.CreateResult {
	t.Helper()
	f := n.file(t, name)
	for off := 0; off < len(p); off += fullChunk {
		chunk := p[off:min(off+fullChunk, len(p))]
		if _, err := n.h.Node().Service().Write(t.Context(), rootCall(), vfs.Anonymous(f.Handle), int64(off), chunk, vfs.FileSync); err != nil {
			t.Fatalf("write %s at %d: %v", name, off, err)
		}
	}
	if err := n.h.Node().Engine().CommitExistence(t.Context(), n.sh.ID, f.File.ID); err != nil {
		t.Fatalf("commit %s's existence: %v", name, err)
	}
	return f
}

// cloning starts a clone of the first size bytes of src into dst and returns once its
// first write to the journal is held, with that hold and the clone's outcome. A clone
// refused while the journal makes its spare segments is started again.
func (n *smbNode) cloning(t *testing.T, src, dst vfs.Handle, size int64) (*kit.Hold, <-chan error) {
	t.Helper()
	fs, ctx := n.h.Node().Service(), t.Context()
	for deadline := time.Now().Add(durBackstop); ; time.Sleep(time.Millisecond) {
		hold := n.h.Seam().HoldFirst(t, kit.OpWrite, "*.seg")
		done := make(chan error, 1)
		go func() {
			_, err := fs.Clone(ctx, rootCall(), vfs.CopyArgs{Src: vfs.Anonymous(src), Dst: vfs.Anonymous(dst), Extents: []vfs.Extent{{Len: size}}})
			done <- err
		}()
		select {
		case <-hold.Reached():
			return hold, done
		case err := <-done:
			hold.Release()
			if !errors.Is(err, vfserr.ErrDelay) || time.Now().After(deadline) {
				t.Fatalf("the clone ended with %v, want it running with its first journal write held", err)
			}
		case <-time.After(time.Until(deadline)):
			t.Fatalf("the clone wrote nothing to the journal in %v", durBackstop)
		}
	}
}

// cloned has the clone behind done succeed. It moves the node's clock on meanwhile, as
// the engine tries a clone that a stalled store failed again after a pause on that clock.
func (n *smbNode) cloned(t *testing.T, done <-chan error) {
	t.Helper()
	for deadline := time.Now().Add(durBackstop); time.Now().Before(deadline); n.h.Clock().Advance(time.Second) {
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("the clone ended with %v, want a success", err)
			}
			return
		case <-time.After(10 * time.Millisecond):
		}
	}
	t.Fatalf("the clone was not done in %v", durBackstop)
}

// RFC 22 section 18's "§16.5 full journal" and "§16.5 delay causes", and the first step
// of "§6.3, §16.5 freeze": a WRITE that meets a cause that passes gets one
// STATUS_PENDING, and how long it is held and what ends it are the cause's. Room and a
// freeze hold it past recall_timeout, to a success once they end and to their own status
// at pending_timeout, never STATUS_DISK_FULL for the freeze; a clone in its way holds it
// to recall_timeout; a stalled store holds it to pending_timeout, as it does a WRITE that
// waits behind a clone the store holds up. Catches a bound or a status chosen by the
// operation, and a cause lost between the engine and the adapter's table.
//
// ponytail: the rows wait out the bounds on the host's clock, about 40 s, so each node's
// run beside the others'. Advance an injected clock once the adapter's timers take the
// node's.
func TestAnSMBWriteIsHeldAsLongAsItsCauseAllows(t *testing.T) {
	adaptertest.CheckLeaks(t, nil)
	const pending = 2 * time.Second

	t.Run("a full journal", func(t *testing.T) {
		t.Parallel()
		s := fillSettings(fillMax + roomChunks*fullChunk)
		n := buildSMBNode(t, holdRows(pending), []journal.Option{journal.WithSettings(s)}, nodetest.StartAt(time.Now()))
		n.holds(t, pending, n.full(t, n.sh, "a full journal", "the journal limit"))
	})

	t.Run("a share at its journal limit, a frozen share", func(t *testing.T) {
		t.Parallel()
		s := fillSettings(fillMax + 2*shareJournalLimit)
		n := buildSMBNode(t, holdRows(pending), []journal.Option{journal.WithSettings(s)}, nodetest.StartAt(time.Now()))
		other := n.beside(t, "frozen")
		putRowGen(t, n.h, entity.SettingScope{Kind: entity.ScopeShare, ID: n.sh.ID}, "journal_limit", []byte(fmt.Sprint(shareJournalLimit)))
		caughtUp(t, n.h)
		full := n.full(t, n.sh, "a share at its journal limit", "the share limit")
		n.holds(t, pending, full, other.frozen(t))
	})

	t.Run("a clone", func(t *testing.T) {
		t.Parallel()
		n := buildSMBNode(t, holdRows(10*time.Minute), nil)
		src, dst := n.stored(t, "src", pattern("src", cloneSize)), n.file(t, "dst")
		early, later := n.open(t, n.sh, "src"), n.open(t, n.sh, "src")
		hold, done := n.cloning(t, src.Handle, dst.Handle, cloneSize)

		const what = "a clone of its range"
		w := early.writes(t, 0, []byte("early"), false)
		w.waits(t, what)
		w.ends(t, what, smbFileLockConflict, holdRecall)
		w = later.writes(t, 0, []byte("later"), false)
		w.waits(t, what)
		hold.Release()
		w.ends(t, what+", now done", smbOK, 0)
		n.cloned(t, done)
		n.has(t, src.Handle, 0, []byte("later"), "the WRITE that met "+what)
		n.has(t, dst.Handle, 0, pattern("src", cloneSize), "the clone the WRITE waited for")
	})

	t.Run("a stalled store, a clone that it holds up", func(t *testing.T) {
		t.Parallel()
		const pending = holdRecall + 4*time.Second
		n := buildSMBNode(t, holdRows(pending), nil)
		n.stored(t, "old", []byte("committed bytes"))
		src, dst := n.stored(t, "src", pattern("src", cloneSize)), n.file(t, "dst")
		old, behind := n.open(t, n.sh, "old"), n.open(t, n.sh, "src")
		hold, done := n.cloning(t, src.Handle, dst.Handle, cloneSize)
		store := n.holdCommits(t)
		hold.Release()

		const stalled, heldUp = "a stalled store", "a clone that a stalled store holds up"
		overwrite, write := old.writes(t, 0, []byte("overwritten"), true), behind.writes(t, 0, []byte("held"), false)
		overwrite.waits(t, stalled)
		write.waits(t, heldUp)
		n.stalls(t, store)
		overwrite.outlives(t, stalled, holdRecall+time.Second)
		write.outlives(t, heldUp, holdRecall+time.Second)
		overwrite.ends(t, stalled, smbIODeviceError, pending)
		write.ends(t, heldUp, smbIODeviceError, pending)
		store.release()
		n.cloned(t, done)
	})
}

// "§16.5 full journal", its quota step: a WRITE past a user's, a project's or the share's
// quota is STATUS_DISK_FULL at once, with no interim reply. Catches a quota held as a full
// journal is.
func TestAQuotaIsAnsweredAtOnceOverSMB(t *testing.T) {
	adaptertest.CheckLeaks(t, nil)
	n := buildSMBNode(t, nil, nil)
	n.pastEachQuota(t, func(q quotaRow) {
		o := n.open(t, n.sh, strings.ReplaceAll(q.path, "/", `\`))
		o.writes(t, 0, []byte("past the quota"), false).atOnce(t, "the WRITE past "+q.scope, smbDiskFull)
	})
}

// RFC 22 section 18's "§3.3 credits under a hold". Behind a store outage each interim
// reply grants its WRITE's credits and no final one grants any, the connection's other
// tree is served, and past the 256 requests or the 32 MiB a connection holds beside the
// node's hold pool, with that pool full, a WRITE is refused at once and counted. Behind a
// clone, with as many requests pending as a connection may have, an interim reply grants
// a credit to a client that holds none and nothing to any other, and the final one grants
// the rest. Catches a held request outside those bounds, credits granted twice or never,
// and a client left with none to send its next request on.
//
// ponytail: the outage lasts as long as the steps under it, not the row's 9 minutes, and
// a reservation fills the pool, since the node takes no memory limit to size it by. Fill
// it with a second connection's WRITEs once a node's limit can be set.
func TestCreditsWhileAConnectionsWritesAreHeld(t *testing.T) {
	adaptertest.CheckLeaks(t, nil)
	const target = 512 // the most credits a client holds and is owed

	t.Run("a store outage, the hold pool full", func(t *testing.T) {
		t.Parallel()
		const (
			mostRequests, mostBytes = 256, 32 << 20
			small                   = 4 << 10
			what                    = "a store outage"
		)
		n := buildSMBNode(t, holdRows(10*time.Minute), nil)
		other := n.beside(t, "other")
		n.stored(t, "old", []byte("committed bytes"))
		disk := n.file(t, "disk")
		n.file(t, "large")
		other.file(t, "there")
		c, wide := n.connect(t, 16), n.connect(t, target)
		old, many, there := c.open(t, n.sh, "old"), c.open(t, n.sh, "disk"), c.open(t, other.sh, "there")
		large := wide.open(t, n.sh, "large")
		pool, err := n.h.Node().Reserve(t.Context(), "hold", 512<<20)
		if err != nil {
			t.Fatalf("fill the hold pool: %v", err)
		}
		defer pool.Release()
		refused := func(want float64) {
			t.Helper()
			if got := n.series(t, "adapter_hold_refusals_total"); got != want {
				t.Errorf("the holds refused are counted %v, want %v", got, want)
			}
		}

		store := n.holdCommits(t)
		sent := []*smbSent{old.writes(t, 0, []byte("overwritten"), true)}
		sent[0].waits(t, what)
		n.stalls(t, store)
		data := pattern("small", (mostRequests-1)*small)
		for off := 0; off < len(data); off += small {
			s := many.writes(t, uint64(off), data[off:][:small], false)
			s.waits(t, what)
			sent = append(sent, s)
		}
		refused(0)
		many.writes(t, uint64(len(data)), data[:small], false).atOnce(t, "a WRITE past the requests a connection holds", smbInsufficientResources)
		refused(1)
		there.sends(t, smbCreate, 1, smbOpenBody("there")).atOnce(t, "a CREATE on the connection's other tree", smbOK)

		before := n.series(t, "adapter_held_bytes")
		chunk := func(k int) *smbSent {
			return large.writes(t, uint64(k)*fullChunk, pattern("large", fullChunk), false)
		}
		fit := 1
		for k := 0; k < fit; k++ {
			s := chunk(k)
			s.waits(t, what)
			sent = append(sent, s)
			if k == 0 {
				fit = mostBytes / int(n.series(t, "adapter_held_bytes")-before) // each holds its whole buffer
			}
		}
		chunk(fit).atOnce(t, "a WRITE past the bytes a connection holds", smbInsufficientResources)
		refused(2)

		store.release()
		for i, s := range sent {
			charge := uint16(1)
			if i >= mostRequests {
				charge = fullChunk / (64 << 10)
			}
			if f := s.ends(t, what+", now over", smbOK, 0); s.granted != charge || f.credits != 0 {
				t.Errorf("WRITE %d paid %d credits: its interim reply grants %d and its final one %d, want all and none", i, charge, s.granted, f.credits)
			}
		}
		n.has(t, disk.Handle, 0, data, "the WRITEs that met "+what)
	})

	t.Run("a clone, as many pending as may be", func(t *testing.T) {
		t.Parallel()
		const (
			charge = 16 // what each WRITE behind the clone pays, more than its few bytes need
			what   = "a clone of its range"
		)
		n := buildSMBNode(t, holdRows(10*time.Minute), nil)
		ice := n.beside(t, "frozen")
		ice.file(t, "disk")
		src, dst := n.stored(t, "src", pattern("src", cloneSize)), n.file(t, "dst")
		c := n.connect(t, target)
		still, o := c.open(t, ice.sh, "disk"), c.open(t, n.sh, "src")
		thaw := ice.freezes(t)
		var frozen, behind []*smbSent
		for i := range target - 1 {
			s := still.writes(t, uint64(i), []byte("x"), false)
			s.waits(t, "a frozen share")
			frozen = append(frozen, s)
		}
		hold, done := n.cloning(t, src.Handle, dst.Handle, cloneSize)

		writes := func() *smbSent {
			return o.sends(t, smbWrite, charge, smbWriteBody(o.id, 0, []byte("behind"), false))
		}
		for range target/charge - 1 {
			behind = append(behind, writes())
		}
		for i, s := range behind {
			if s.waits(t, what); s.granted != 0 {
				t.Errorf("the interim reply to WRITE %d grants %d credits to a client that holds %d, want 0", i, s.granted, charge)
			}
		}
		last := writes()
		if last.waits(t, what); last.granted != 1 || c.balance() != 1 {
			t.Errorf("the interim reply to a client's last credits grants %d, and it holds %d, want 1 and 1", last.granted, c.balance())
		}
		echo := []byte{4, 0, 0, 0} // MS-SMB2 2.2.28
		o.sends(t, smbEcho, 1, echo).atOnce(t, "an ECHO on the last credit", smbOK)

		hold.Release()
		for i, s := range append(behind, last) {
			if f := s.ends(t, what+", now done", smbOK, 0); s.granted+f.credits != charge {
				t.Errorf("the replies to WRITE %d behind the clone grant %d and %d credits, want the %d it paid", i, s.granted, f.credits, charge)
			}
		}
		n.cloned(t, done)
		thaw()
		for i, s := range frozen {
			if f := s.ends(t, "a frozen share, now thawed", smbOK, 0); s.granted != 1 || f.credits != 0 {
				t.Errorf("the replies to WRITE %d to the frozen share grant %d and %d credits, want 1 and 0", i, s.granted, f.credits)
			}
		}
		if got := c.balance(); got != target {
			t.Errorf("the client holds %d credits with every request answered, want %d", got, target)
		}
		o.sends(t, smbEcho, target, echo).atOnce(t, "an ECHO that pays every credit granted", smbOK)
	})
}

// RFC 22 section 18's "§3.3 multi-session host through a freeze": 40 sessions on one
// connection, each with 8 WRITEs of 64 KiB on their way to a 4 GiB disk of its own, meet a
// frozen share and then a store that commits nothing. All are put off, more than a
// connection holds beside the node's pool, and all succeed once the cause ends. Catches a
// cap for each connection that fails the desktops of a host that shares one.
//
// ponytail: each cause lasts until the WRITEs are tried at the longest pause between two
// tries, 1 s, not the row's 20 s and 30 s: its bounds are waited out in
// TestAnSMBWriteIsHeldAsLongAsItsCauseAllows, one WRITE at a time. Lengthen it if a held
// request's cost comes to depend on how long it has waited.
func TestAMultiSessionHostsWritesOutliveAFreezeAndAStall(t *testing.T) {
	adaptertest.CheckLeaks(t, nil)
	const (
		sessions, depth = 40, 8
		size, block     = 4 << 30, 64 << 10
		lasts           = 3 * time.Second
	)
	n := buildSMBNode(t, nil, nil)
	c := n.connect(t, sessions*depth)
	disks, opens := make([]vfs.CreateResult, sessions), make([]*smbOpen, sessions)
	for i := range sessions {
		name := fmt.Sprint("disk", i)
		disks[i] = n.file(t, name)
		if _, err := n.h.Node().Service().SetAttr(t.Context(), rootCall(), vfs.Target{H: disks[i].Handle}, vfs.AttrChange{Attrs: vfs.Attrs{}.WithSize(size)}); err != nil {
			t.Fatalf("grow %s to %d bytes: %v", name, size, err)
		}
		opens[i] = c.open(t, n.sh, name)
	}

	// meets has every session's WRITEs meet what, which end ends.
	meets := func(what string, end func()) {
		data := func(disk, k int) []byte { return pattern(fmt.Sprint(what, disk, k), block) }
		var sent []*smbSent
		for k := range depth {
			for i, o := range opens {
				sent = append(sent, o.writes(t, uint64(k)*(size/depth), data(i, k), true))
			}
		}
		for _, s := range sent {
			s.waits(t, what)
		}
		if got := n.series(t, "adapter_held_requests"); got != sessions*depth {
			t.Errorf("%v WRITEs are held by %s, want %d", got, what, sessions*depth)
		}
		sent[len(sent)-1].outlives(t, what, lasts)
		end()
		for _, s := range sent {
			s.ends(t, what+", now over", smbOK, 0)
		}
		for i, f := range disks {
			for k := range depth {
				n.has(t, f.Handle, uint64(k)*(size/depth), data(i, k), fmt.Sprintf("disk %d's WRITE %d, which met %s", i, k, what))
			}
		}
	}
	meets("a frozen share", n.freezes(t))
	// A WRITE waits for a stalled store where it is over bytes the store has committed.
	for i, f := range disks {
		if err := n.h.Node().Engine().CommitExistence(t.Context(), n.sh.ID, f.File.ID); err != nil {
			t.Fatalf("commit disk %d's existence: %v", i, err)
		}
	}
	meets("a stalled store", n.holdCommits(t).release)
	if got := n.series(t, "adapter_hold_refusals_total"); got != 0 {
		t.Errorf("%v of the host's holds were refused, want none", got)
	}
}

// "§6.3, §16.5 grace": the node is lost under a persistent open, and while it waits for that
// open's client another machine asks for a file nobody held. The CREATE is held past
// recall_timeout and succeeds once the grace is over; where the grace never lets it through, it
// is STATUS_FILE_NOT_AVAILABLE no sooner than 35 s after the grace's end. Catches a CREATE
// refused for the grace at once or at recall_timeout, and one never run again.
//
// ponytail: these rows wait out the bounds on the host's clock too, about 55 s, beside each
// other.
func TestACreateWaitsOutTheNodesGrace(t *testing.T) {
	adaptertest.CheckLeaks(t, nil)
	const lease, pastGrace, what = 20 * time.Second, 35 * time.Second, "a node's grace"
	for name, over := range map[string]bool{"over": true, "outlasting its CREATE": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			rows := holdRows(10 * time.Minute)
			rows["open_state.lease"] = fmt.Sprintf("%q", lease)
			n := buildAvailable(t, rows, nodetest.StartAt(time.Now()))
			n.file(t, "held")
			n.file(t, "free")
			n.machine(t, 1, 16).signedIn(t).on(t, n.sh).also(t, smbAsking(smbOpenBody("held"), 0, smbKept(1, true)))
			n.crash(t)
			end := n.h.Clock().Now().Add(lease)

			create := n.machine(t, 2, 16).signedIn(t).on(t, n.sh).sends(t, smbCreate, 1, smbOpenBody("free"))
			create.waits(t, what)
			create.outlives(t, what, holdRecall+time.Second)
			if !over {
				create.ends(t, what, smbFileNotAvailable, end.Add(pastGrace).Sub(create.at))
				return
			}
			n.h.Clock().Advance(lease)
			create.ends(t, what+", now over", smbOK, 0)
		})
	}
}

// "§16.5 share removal": an operator deletes a share, through the API, under a client's tree
// with a CHANGE_NOTIFY and a LOCK that wait and a WRITE that a freeze holds. The notification
// ends STATUS_NOTIFY_CLEANUP, the other two and whatever the tree is asked next
// STATUS_NETWORK_NAME_DELETED, and the connection's tree of another share goes on. Catches a
// removal that never reaches SMB, which leaves a request waiting for good, and one that takes
// more than its share's trees.
func TestAShareRemovedEndsWhatWaitsOnIt(t *testing.T) {
	adaptertest.CheckLeaks(t, nil)
	const unlocked = 1 << 20 // past the range the two clients lock
	n := buildSMBNode(t, holdRows(10*time.Minute), nil, nodetest.AdminPassword(adminPassword))
	gone := n.beside(t, "gone")
	n.file(t, "kept")
	gone.file(t, "f")
	if _, err := n.h.Node().Service().Create(t.Context(), rootCall(), gone.root, []byte("d"), vfs.CreateArgs{Kind: vfs.CreateDir, Attrs: entity.Attrs{}.WithMode(0o777)}); err != nil {
		t.Fatalf("make the directory: %v", err)
	}
	holder := n.machine(t, 2, 16).open(t, gone.sh, "f")
	holder.does(t, smbLock, smbLockBody(holder.id, 0, 0, smbExclusive|smbFailNow))
	client := n.machine(t, 1, 16).signedIn(t)
	tree, kept := client.on(t, gone.sh), client.on(t, n.sh).also(t, smbOpenBody("kept"))
	file, dir := tree.also(t, smbOpenBody("f")), tree.also(t, smbCreateBody("d", smbReadOnly, smbExisting, smbDirectory))

	notify, lock := dir.watches(t), file.locks(t, smbExclusive)
	lock.waits(t, "another client's lock")
	gone.freezes(t)
	write := file.writes(t, unlocked, []byte("held"), false)
	write.waits(t, "a frozen share")

	gone.deletes(t)
	for _, w := range []struct {
		*smbSent
		status uint32
	}{{notify, smbNotifyCleanup}, {lock, smbNetworkNameDeleted}, {write, smbNetworkNameDeleted}} {
		if f := n.retried(t, w.smbSent); f.err != nil || f.status != w.status || f.interims != 1 {
			t.Errorf("the %s that waited on the removed share ended with %v, want %s after 1 interim reply", w.name, f, smbStatus(w.status))
		}
	}
	tree.sends(t, smbTreeDisconnect, 1, []byte{4, 0, 0, 0}).atOnce(t, "a request on the removed share's tree", smbNetworkNameDeleted)
	kept.writes(t, 0, []byte("kept"), false).atOnce(t, "a WRITE to the connection's other share", smbOK)
}

// deletes has the administrator delete n's share over the API, which answers once the node
// applied it. The removal itself goes on after it, on the node's clock.
func (n *smbNode) deletes(t *testing.T) {
	t.Helper()
	sh, _, err := n.h.Store().ShareIndex().Share(t.Context(), n.sh.ID)
	if err != nil {
		t.Fatalf("read share %s: %v", n.sh.Name, err)
	}
	addr, _ := n.h.Node().Addrs()
	api := &authNode{h: n.h, addr: addr}
	token := api.tokens(t, "admin", adminPassword).Access
	answers := make(chan authReply, 1)
	go func() {
		r, err := api.try(t.Context(), http.MethodDelete, "/api/v1/shares/"+sh.ID.String(), token, nil,
			"Idempotency-Key", "delete-"+sh.Name, "If-Match", strconv.Quote(strconv.FormatUint(sh.Generation, 10)))
		if err != nil {
			r.body = []byte(err.Error())
		}
		answers <- r
	}()
	for end := time.Now().Add(durBackstop); time.Now().Before(end); n.h.Clock().Advance(time.Second) {
		select {
		case r := <-answers:
			if r.status != http.StatusAccepted {
				t.Fatalf("DELETE of share %s: answered %d %s, want 202", sh.Name, r.status, r.body)
			}
			return
		case <-time.After(100 * time.Millisecond):
		}
	}
	t.Fatalf("DELETE of share %s got no answer in %v", sh.Name, durBackstop)
}
