//go:build engine_conformance

package conformance

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/engine"
	"github.com/cubbit/dittofs/pkg/engine/enginetest"
	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/vfs/vfserr"
)

// unreadableRetry is the interval at which the engine runs step 3 again for a
// file its start skipped, which waits on a device (RFC 8 §2.5).
const unreadableRetry = time.Minute

// heldWait is how long a commit asked of a held file is watched not to return.
const heldWait = 300 * time.Millisecond

// closeBackstop bounds the wait for Close once the retry's pinned read is
// released, which lets the retry end at once: it is reached only by a defect.
const closeBackstop = 30 * time.Second

// refusesRead asserts a read of file id answers ErrIO.
func refusesRead(t *testing.T, f *enginetest.Fixture, id entity.FileID, what string) {
	t.Helper()

	n, err := f.E.Read(t.Context(), f.Share.ID, id, 0, make([]byte, unreadChunk))
	if !errors.Is(err, vfserr.ErrIO) || n != 0 {
		t.Fatalf("read of %s: got n=%d err=%v, want 0 bytes and ErrIO", what, n, err)
	}
}

// advanceUntil advances the test clock by the retry interval, again after each
// check that cond still fails, until cond holds: the engine's goroutines act
// in real time once the clock moves, and a tick that lands before the retry
// arms its timer is replaced by the next. A backstop ends it.
func advanceUntil(t *testing.T, f *enginetest.Fixture, what string, cond func() bool) {
	t.Helper()

	eventually(t, what, func() bool {
		if cond() {
			return true
		}

		f.Clock.Advance(unreadableRetry)

		return false
	})
}

const (
	unreadChunk = 4096 // the bytes of one write
	otherWrites = 2
	otherTries  = 32 // files tried for one whose write lands in another segment
)

// writeApart writes otherWrites chunks to a file whose records the journal
// holds in a segment other than segment, creating files until one does, and
// syncs it. The journal appends on two streams, each in its own segment, so a
// file written beside another may share its segment or not; the answer is
// read from the journal's durable files. It returns the file and what was
// written to it.
func writeApart(t *testing.T, f *enginetest.Fixture, segment string) (entity.FileID, []byte) {
	t.Helper()

	for i := range otherTries {
		_, id := f.File(fmt.Sprintf("apart-%d", i))

		var p []byte

		for j := range otherWrites {
			chunk := bytes.Repeat([]byte{byte('A' + i%20), byte('a' + j)}, unreadChunk/2)
			write(t, f, id, int64(j)*unreadChunk, chunk)
			p = append(p, chunk...)
		}

		if _, err := f.Handle().Sync(t.Context(), journal.NewFileID(id)); err != nil {
			t.Fatalf("journal Sync of file %v: %v", id, err)
		}

		if f.SegmentHolding(p[:unreadChunk]) != segment && f.SegmentHolding(p[unreadChunk:]) != segment {
			return id, p
		}
	}

	t.Fatalf("no file of %d tried had its records in a segment other than %s", otherTries, segment)

	return entity.FileID{}, nil
}

// unread is a restart whose journal holds one file's record unread: heldID's
// write is durable in the journal and not applied to existence, its segment
// then fails every read once the journal has opened, and otherID's, durable
// and unapplied too, sits in another segment that reads.
type unread struct {
	f          *enginetest.Fixture
	held       entity.Handle
	heldID     entity.FileID
	otherID    entity.FileID
	heldBytes  []byte
	otherBytes []byte
	segment    string
}

// restartWithUnreadRecord builds the unread restart.
func restartWithUnreadRecord(t *testing.T, opts ...enginetest.Option) *unread {
	t.Helper()

	f := enginetest.New(t, opts...)
	heldH, held := f.File("held")

	u := &unread{
		f:         f,
		held:      heldH,
		heldID:    held,
		heldBytes: bytes.Repeat([]byte("h"), unreadChunk),
	}

	write(t, f, held, 0, u.heldBytes)

	if _, err := f.Handle().Sync(t.Context(), journal.NewFileID(held)); err != nil {
		t.Fatalf("journal Sync of file %v: %v", held, err)
	}

	u.segment = f.SegmentHolding(u.heldBytes)
	u.otherID, u.otherBytes = writeApart(t, f, u.segment)

	f.FailReadsAfterOpen(u.segment)
	f.Crash()

	return u
}

// A start over a journal that holds one file's record unread succeeds: the
// file's step 3 is skipped, and the file beside it is applied and serves.
func TestRFC8A_StartSkipsAFileWhoseRecordIsUnread(t *testing.T) {
	u := restartWithUnreadRecord(t)

	got := read(t, u.f, u.otherID, 0, len(u.otherBytes))
	if !bytes.Equal(got, u.otherBytes) {
		t.Errorf("read of the file beside the unread one: content differs from what was written")
	}

	if c, ok := u.heldCondition(); !ok ||
		!errors.Is(c.Cause, journal.ErrUnreadable) || !strings.Contains(c.Detail, "is unread") {
		t.Errorf("file_replay_held on the share = %+v (found %t), want one naming the skipped file %v caused by, and saying, ErrUnreadable", c, ok, u.heldID)
	}
}

// heldCondition is the file_replay_held condition Stats raises on the share
// naming the skipped file, and whether there is one.
func (u *unread) heldCondition() (engine.Condition, bool) {
	for _, c := range u.f.E.Stats().Shares[u.f.Share.ID].Conditions {
		if c.Name == "file_replay_held" && strings.Contains(c.Detail, u.heldID.String()) {
			return c, true
		}
	}
	return engine.Condition{}, false
}

// A read of the skipped file is refused ErrIO and a write to it is taken; the
// file beside it is applied and serves.
func TestRFC8A_AnUnreadFileServesNoReadAndTakesWrites(t *testing.T) {
	u := restartWithUnreadRecord(t)

	refusesRead(t, u.f, u.heldID, "the skipped file")

	live := bytes.Repeat([]byte("w"), unreadChunk)
	write(t, u.f, u.heldID, unreadChunk, live)

	refusesRead(t, u.f, u.heldID, "the skipped file after a write to it")

	if got := read(t, u.f, u.otherID, 0, len(u.otherBytes)); !bytes.Equal(got, u.otherBytes) {
		t.Errorf("read of the file beside the skipped one: content differs from what was written")
	}
}

// Once the record reads and the retry interval passes, step 3 runs for the
// skipped file: it serves the backlog and the write it took while held, each
// applied once. Before the interval, the file is still refused though the
// device reads, and a commit of its existence asked meanwhile waits for the
// re-run rather than committing the write above the backlog, which the store
// would then skip as already committed.
func TestRFC8A_ASkippedFileIsAppliedOnceItsRecordReads(t *testing.T) {
	u := restartWithUnreadRecord(t)

	live := bytes.Repeat([]byte("w"), unreadChunk)
	write(t, u.f, u.heldID, unreadChunk, live)

	before := u.f.Committed(u.held).Applied

	u.f.HealReads()

	// The journal's own gate lifts at the first access that reads the
	// record: the engine's Sync of the file, which a group commit makes, would
	// then succeed and commit the live write above the backlog.
	if _, err := u.f.Handle().Sync(t.Context(), journal.NewFileID(u.heldID)); err != nil {
		t.Fatalf("journal Sync of the held file once the device reads: %v", err)
	}

	committed := make(chan error, 1)

	go func() { committed <- u.f.E.CommitExistence(t.Context(), u.f.Share.ID, u.heldID) }()

	// No clock can be injected into the group commit's goroutine, which acts in
	// real time once poked: a bounded wait is the assertion that the commit
	// does not return while the file is held, as a commit that took the live
	// write returns at once.
	select {
	case err := <-committed:
		t.Fatalf("CommitExistence returned %v while the file was held, want it waiting for the re-run", err)
	case <-time.After(heldWait):
	}

	refusesRead(t, u.f, u.heldID, "the skipped file, healed and before the retry interval")

	advanceUntil(t, u.f, "the skipped file serving", func() bool {
		_, err := u.f.E.Read(t.Context(), u.f.Share.ID, u.heldID, 0, make([]byte, unreadChunk))
		return err == nil
	})

	var err error

	advanceUntil(t, u.f, "the commit asked while the file was held", func() bool {
		select {
		case err = <-committed:
			return true
		default:
			return false
		}
	})

	if err != nil {
		t.Fatalf("CommitExistence asked while the file was held: %v", err)
	}

	if c, ok := u.heldCondition(); ok {
		t.Errorf("file_replay_held once the skipped file serves = %+v, want cleared", c)
	}

	want := append(bytes.Clone(u.heldBytes), live...)

	if got := read(t, u.f, u.heldID, 0, len(want)); !bytes.Equal(got, want) {
		t.Errorf("content after the re-run and the commit: backlog and the write taken while held differ from what was written")
	}

	if got := u.f.Committed(u.held); got.Applied == before || got.Size != int64(len(want)) {
		t.Errorf("after the re-run and the commit applied=%x size=%d, want applied past %x and size %d",
			got.Applied, got.Size, before, len(want))
	}

	u.f.Restart()

	if got := read(t, u.f, u.heldID, 0, len(want)); !bytes.Equal(got, want) {
		t.Errorf("content after a clean restart: differs from what was written")
	}

	if cs := changesOf(t, u.f, u.heldID, journal.VersionFromBytes(u.f.Committed(u.held).Applied)); len(cs) != 0 {
		t.Errorf("the journal yields %v above the applied version after both applied, want nothing", cs)
	}
}

// The re-run applies the backlog and nothing at or above the version the
// journal drew next at the start: the write the file took while held stays
// above the applied version, for the group commit to commit, and is applied
// once.
func TestRFC8A_ASkippedFilesReRunLeavesTheWriteTakenWhileHeld(t *testing.T) {
	u := restartWithUnreadRecord(t)

	// A file's writes are due for the group commit ten retry intervals after
	// they are staged, so none is committed before the checks below that the
	// re-run left it alone.
	settings := enginetest.Settings
	settings.ExistenceAge = 10 * unreadableRetry

	if err := u.f.E.Apply(settings); err != nil {
		t.Fatalf("Apply: %v", err)
	}

	live := bytes.Repeat([]byte("w"), unreadChunk)
	write(t, u.f, u.heldID, unreadChunk, live)

	u.f.HealReads()

	advanceUntil(t, u.f, "the skipped file serving", func() bool {
		_, err := u.f.E.Read(t.Context(), u.f.Share.ID, u.heldID, 0, make([]byte, unreadChunk))
		return err == nil
	})

	above := changesOf(t, u.f, u.heldID, journal.VersionFromBytes(u.f.Committed(u.held).Applied))
	if len(above) != 1 || above[0].Kind != journal.ChangeWrite || above[0].Extent.Off != unreadChunk {
		t.Errorf("changes above the applied version after the re-run = %+v, want the one write taken while held (offset %d)", above, unreadChunk)
	}

	if got := read(t, u.f, u.heldID, 0, 2*unreadChunk); !bytes.Equal(got, append(bytes.Clone(u.heldBytes), live...)) {
		t.Errorf("content after the re-run: backlog and the write taken while held differ from what was written")
	}
}

// A journal read that fails for a record no bounded read returns answers a
// Read ErrIO, not ErrUnavailable (RFC 8 §12.1).
func TestRFC8A_AReadOfAnUnreadRecordIsErrIO(t *testing.T) {
	f := enginetest.New(t)
	_, id := f.File("a")
	p := bytes.Repeat([]byte("r"), unreadChunk)

	write(t, f, id, 0, p)

	if _, _, err := f.E.Commit(t.Context(), f.Share.ID, id, 0, 0); err != nil {
		t.Fatalf("Commit: %v", err)
	}

	if err := f.E.CommitExistence(t.Context(), f.Share.ID, id); err != nil {
		t.Fatalf("CommitExistence: %v", err)
	}

	f.FailReads(f.SegmentHolding(p))

	n, err := f.E.Read(t.Context(), f.Share.ID, id, 0, make([]byte, unreadChunk))
	if !errors.Is(err, vfserr.ErrIO) || errors.Is(err, vfserr.ErrUnavailable) || n != 0 {
		t.Fatalf("read of a record no read returns: got n=%d err=%v, want 0 bytes and ErrIO, never ErrUnavailable", n, err)
	}
}

// The same unread file, met by the pass that reads clones when another share
// is refused at start, keeps its share unserved: the file's clone markers are
// unreadable, so an unfinished clone into it from the refused share cannot be
// ruled out, and serving the destination could let a rebuild read a refused
// share. Start succeeds. Once the record reads, the next start finds no clone
// marker in the file and serves the share: the real verdict for a file that
// holds none.
func TestRFC8A_StartSkipsAnUnreadFileWhileReadingCloneSources(t *testing.T) {
	u := restartWithUnreadRecord(t, enginetest.WithRefusedSecond())

	if got := u.f.E.Stats().Shares[u.f.Second.ID]; got.Refused == nil {
		t.Fatalf("second share refused = %v, want it refused so the clone sources are read", got.Refused)
	}

	got := u.f.E.Stats().Shares[u.f.Share.ID].Refused
	if !errors.Is(got, vfserr.ErrUnavailable) {
		t.Fatalf("the share holding the unread file: refused = %v, want it refused (ErrUnavailable): a clone from the refused share cannot be ruled out", got)
	}

	u.f.HealReads()
	u.f.Restart()

	if got := u.f.E.Stats().Shares[u.f.Share.ID].Refused; got != nil {
		t.Fatalf("the share after the record reads and a restart: refused = %v, want it served: the file holds no clone marker", got)
	}

	if got := read(t, u.f, u.heldID, 0, unreadChunk); !bytes.Equal(got, u.heldBytes) {
		t.Errorf("read of the file once its record reads: content differs from what was written")
	}
}

// A file the store no longer holds, whose journal records are unread, is
// skipped when its changes are read to settle it: Start succeeds, and the
// file beside it serves.
func TestRFC8A_StartSkipsAnUnreadFileTheStoreNoLongerHolds(t *testing.T) {
	f := enginetest.New(t)
	_, gone := f.File("gone")
	p := bytes.Repeat([]byte("g"), unreadChunk)

	write(t, f, gone, 0, p)

	if _, err := f.Handle().Sync(t.Context(), journal.NewFileID(gone)); err != nil {
		t.Fatalf("journal Sync of file %v: %v", gone, err)
	}

	segment := f.SegmentHolding(p)
	other, o := writeApart(t, f, segment)

	// The release committed in the store, and the journal still holds the
	// file's records: the crash came before the settle.
	if _, err := f.FS.Store.Namespace().Unlink(t.Context(), f.FS.Admin, f.FS.Root, []byte("gone"), nil); err != nil {
		t.Fatalf("Unlink: %v", err)
	}

	newest := changesOf(t, f, gone, journal.Version{})
	op := entity.RemoveOp{
		Version: entity.JournalVersion(newest[len(newest)-1].Version.Bytes()),
		Kind:    entity.RemoveRelease,
		Extent:  entity.ExtentOf(0, entity.EndOfFile),
		Time:    f.Clock.Now(),
	}

	if err := f.FS.Store.Existence().Remove(t.Context(), f.Share.ID, gone, 0, op, nil, nil); err != nil {
		t.Fatalf("Remove: %v", err)
	}

	f.FailReadsAfterOpen(segment)
	f.Crash()

	if got := read(t, f, other, 0, len(o)); !bytes.Equal(got, o) {
		t.Errorf("read of the file beside the gone one: content differs from what was written")
	}
}

// Close waits for the retry of a skipped file that is inside its step 3: the
// store read the re-run makes first is held, and does not end on the retry's
// cancellation, Close is called, and it does not return until the read is
// released, so no re-run outlives the engine it runs in.
func TestRFC8A_CloseJoinsTheRetryOfASkippedFile(t *testing.T) {
	u := restartWithUnreadRecord(t)

	refusesRead(t, u.f, u.heldID, "the skipped file")

	u.f.HealReads()

	entered, release := u.f.HoldNextApplied()

	// The clock moves until the retry's read reaches the store: a tick before
	// the retry has armed its timer is replaced by the next.
	advanceUntil(t, u.f, "the re-run's read reaching the store", func() bool {
		select {
		case <-entered:
			return true
		default:
			return false
		}
	})

	closed := make(chan error, 1)

	go func() { closed <- u.f.E.Close(t.Context()) }()

	// No clock reaches the join: a bounded wait is the assertion that Close does
	// not return while the re-run is inside its read.
	select {
	case err := <-closed:
		t.Fatalf("Close returned %v while the retry of a skipped file was inside its read, want it waiting for the retry", err)
	case <-time.After(heldWait):
	}

	release()

	select {
	case err := <-closed:
		if err != nil {
			t.Errorf("Close after the retry's read was released: %v", err)
		}
	case <-time.After(closeBackstop):
		t.Fatalf("Close did not return within %v of the retry's read being released", closeBackstop)
	}
}

// removalOps are the calls that commit existence through a removal's first
// phase: each names the file and answers its error.
var removalOps = []struct {
	name string
	run  func(t *testing.T, f *enginetest.Fixture, id entity.FileID) error
}{
	{"Truncate", func(t *testing.T, f *enginetest.Fixture, id entity.FileID) error {
		return f.E.Truncate(t.Context(), f.Share.ID, id, unreadChunk/2)
	}},
	{"Deallocate", func(t *testing.T, f *enginetest.Fixture, id entity.FileID) error {
		return f.E.Deallocate(t.Context(), f.Share.ID, id, 0, unreadChunk/4)
	}},
	{"Delete", func(t *testing.T, f *enginetest.Fixture, id entity.FileID) error {
		// A release the store refuses while the file keeps a name; the second
		// call's unlink finds none, and is of no matter.
		_, _ = f.FS.Store.Namespace().Unlink(t.Context(), f.FS.Admin, f.FS.Root, []byte("held"), nil)

		_, err := f.E.Delete(t.Context(), f.Share.ID, id)
		return err
	}},
}

// A removal of a skipped file is refused retry-later until its step 3 has run,
// as a held file commits no existence (RFC 8 §2.5 step 3): the removal's
// phase 1 would raise applied past the backlog the re-run has yet to apply,
// and the backlog would be lost. Once the re-run applies, the removal succeeds.
func TestRFC8A_ARemovalOfASkippedFileWaitsForItsReRun(t *testing.T) {
	for _, op := range removalOps {
		t.Run(op.name, func(t *testing.T) {
			u := restartWithUnreadRecord(t)

			var d *vfserr.Delay
			if err := op.run(t, u.f, u.heldID); !errors.As(err, &d) || d.Cause != vfserr.DelayCommit {
				t.Fatalf("%s of the skipped file: got %v, want retry-later (DelayCommit)", op.name, err)
			}

			u.f.HealReads()
			advanceUntil(t, u.f, "the skipped file serving", func() bool {
				_, err := u.f.E.Read(t.Context(), u.f.Share.ID, u.heldID, 0, make([]byte, unreadChunk))
				return err == nil
			})

			if err := op.run(t, u.f, u.heldID); err != nil {
				t.Fatalf("%s of the file once its step 3 ran: %v", op.name, err)
			}
		})
	}
}

// A truncate of the file after its re-run keeps the backlog below the new
// size: the size the truncate reads includes the backlog, and the bytes below
// it serve.
func TestRFC8A_ATruncateAfterTheReRunKeepsTheBacklog(t *testing.T) {
	u := restartWithUnreadRecord(t)

	u.f.HealReads()
	advanceUntil(t, u.f, "the skipped file serving", func() bool {
		_, err := u.f.E.Read(t.Context(), u.f.Share.ID, u.heldID, 0, make([]byte, unreadChunk))
		return err == nil
	})

	if got := u.f.Committed(u.held).Size; got != unreadChunk {
		t.Fatalf("committed size after the re-run = %d, want %d: the backlog", got, unreadChunk)
	}

	const keep = unreadChunk / 2

	if err := u.f.E.Truncate(t.Context(), u.f.Share.ID, u.heldID, keep); err != nil {
		t.Fatalf("Truncate to %d: %v", keep, err)
	}

	if got := read(t, u.f, u.heldID, 0, keep); !bytes.Equal(got, u.heldBytes[:keep]) {
		t.Errorf("the %d bytes below the truncate differ from the backlog written", keep)
	}

	if got := u.f.Committed(u.held).Size; got != keep {
		t.Errorf("committed size after the truncate = %d, want %d", got, keep)
	}
}

// A clone or copy whose destination or source is a skipped file is refused
// retry-later, and a seek of the file is refused ErrIO as a read is. Once the
// re-run has applied the backlog the clone succeeds and the backlog is intact:
// the destination's applied version stayed below the backlog until the re-run.
func TestRFC8A_ACloneOfASkippedFileWaitsForItsReRun(t *testing.T) {
	u := restartWithUnreadRecord(t)
	share := u.f.Share.ID
	x := vfserr.Extent{SrcOff: 0, DstOff: unreadChunk, Len: unreadChunk}

	retryLater := func(what string, err error) {
		t.Helper()

		var d *vfserr.Delay
		if !errors.As(err, &d) || d.Cause != vfserr.DelayCommit {
			t.Fatalf("%s: got %v, want retry-later (DelayCommit)", what, err)
		}
	}

	retryLater("Clone into the skipped file", u.f.E.Clone(t.Context(), share, u.otherID, share, u.heldID, x))
	retryLater("Clone from the skipped file", u.f.E.Clone(t.Context(), share, u.heldID, share, u.otherID, vfserr.Extent{SrcOff: 0, DstOff: 0, Len: unreadChunk}))

	_, _, err := u.f.E.Copy(t.Context(), share, u.otherID, share, u.heldID, []vfserr.Extent{x})
	retryLater("Copy into the skipped file", err)

	if _, err := u.f.E.Allocation(t.Context(), share, u.heldID, 0, 0); !errors.Is(err, vfserr.ErrIO) {
		t.Fatalf("Allocation of the skipped file: got %v, want ErrIO", err)
	}

	u.f.HealReads()
	advanceUntil(t, u.f, "the skipped file serving", func() bool {
		_, err := u.f.E.Read(t.Context(), share, u.heldID, 0, make([]byte, unreadChunk))
		return err == nil
	})

	if err := u.f.E.Clone(t.Context(), share, u.otherID, share, u.heldID, x); err != nil {
		t.Fatalf("Clone into the file once its step 3 ran: %v", err)
	}

	want := append(bytes.Clone(u.heldBytes), u.otherBytes[:unreadChunk]...)
	if got := read(t, u.f, u.heldID, 0, len(want)); !bytes.Equal(got, want) {
		t.Errorf("content after the clone: the backlog or the cloned range differs from what was written")
	}
}

// A share refused at start that holds an unread file holds back the share
// beside it: the file's clone markers cannot be read, so a clone from the
// served share into it cannot be ruled out. Once the record reads, the next
// start serves the second share.
func TestRFC8A_ARefusedShareWithAnUnreadFileHoldsBackItsPossibleSources(t *testing.T) {
	u := restartWithUnreadRecord(t)

	u.f.RefuseFirstServeSecond()
	u.f.FailReadsAfterOpen(u.segment)
	u.f.Restart()

	stats := u.f.E.Stats().Shares
	if stats[u.f.Share.ID].Refused == nil {
		t.Fatalf("the first share: refused = nil, want it refused for its settings")
	}

	if got := stats[u.f.Second.ID].Refused; !errors.Is(got, vfserr.ErrUnavailable) {
		t.Fatalf("the second share: refused = %v, want it held back (ErrUnavailable): a clone from it into the unread file cannot be ruled out", got)
	}

	u.f.HealReads()
	u.f.Restart()

	if got := u.f.E.Stats().Shares[u.f.Second.ID].Refused; got != nil {
		t.Fatalf("the second share after the record reads and a restart: refused = %v, want it served", got)
	}
}

// restartWithUnreadClone is a restart whose journal holds a clone of src into
// dst, its marker and copies durable and its phase 1 never committed: the
// clone reached the store and the process crashed there. Every segment then
// fails its reads once the journal has opened, so the destination's changes
// are unread and its backlog holds the marker.
func restartWithUnreadClone(t *testing.T) (*unread, []byte) {
	t.Helper()

	f := enginetest.New(t)
	dstH, dst := f.File("dst")
	_, src := f.File("src")
	srcBytes := bytes.Repeat([]byte("s"), unreadChunk)

	write(t, f, src, 0, srcBytes)

	if _, _, err := f.E.Commit(t.Context(), f.Share.ID, src, 0, 0); err != nil {
		t.Fatalf("Commit of the source: %v", err)
	}

	if err := f.E.CommitExistence(t.Context(), f.Share.ID, src); err != nil {
		t.Fatalf("CommitExistence of the source: %v", err)
	}

	// The write's roll took a spare the pool makes back in real time; the
	// clone's reservation is refused unless it finds all it holds at once.
	const cloneSpares = (unreadChunk+enginetest.SegmentCap-1)/enginetest.SegmentCap + 1

	f.AwaitSpares(cloneSpares)

	entered, release := f.HoldNextClone()
	cloned := make(chan error, 1)

	go func() {
		cloned <- f.E.Clone(t.Context(), f.Share.ID, src, f.Share.ID, dst, vfserr.Extent{Len: unreadChunk})
	}()

	select {
	case <-entered:
	case err := <-cloned:
		t.Fatalf("Clone answered %v before its phase 1", err)
	}

	// The marker is in the journal once Since yields it, and the sync makes it
	// durable with the copies.
	eventually(t, "the clone's marker reaching the journal", func() bool {
		return slices.ContainsFunc(changesOf(t, f, dst, journal.Version{}), func(c journal.Change) bool {
			return c.Kind == journal.ChangeCloneTarget
		})
	})

	if _, err := f.Handle().Sync(t.Context(), journal.NewFileID(dst)); err != nil {
		t.Fatalf("journal Sync of file %v: %v", dst, err)
	}

	names, err := f.Seam.List()
	if err != nil {
		t.Fatalf("list the journal's files: %v", err)
	}

	f.FailReadsAfterOpen(slices.DeleteFunc(names, func(n string) bool { return !strings.HasSuffix(n, ".seg") })...)
	f.Crash()
	release()
	<-cloned

	return &unread{f: f, held: dstH, heldID: dst, heldBytes: srcBytes}, srcBytes
}

func TestRFC8A_AReRunLeavesABacklogCloneMarkerToTheNextStart(t *testing.T) {
	u, srcBytes := restartWithUnreadClone(t)

	refusesRead(t, u.f, u.heldID, "the skipped clone destination")

	u.f.HealReads()

	if !slices.ContainsFunc(changesOf(t, u.f, u.heldID, journal.VersionFromBytes(u.f.Committed(u.held).Applied)), func(c journal.Change) bool {
		return c.Kind == journal.ChangeCloneTarget
	}) {
		t.Fatalf("the destination's backlog holds no clone marker above its applied version")
	}

	entered, release := u.f.HoldNextApplied()
	advanceUntil(t, u.f, "the re-run's first attempt", func() bool {
		select {
		case <-entered:
			return true
		default:
			return false
		}
	})

	entered, release2 := u.f.HoldNextApplied()

	release()
	advanceUntil(t, u.f, "the re-run's second attempt", func() bool {
		select {
		case <-entered:
			return true
		default:
			return false
		}
	})
	release2()

	refusesRead(t, u.f, u.heldID, "the skipped clone destination after a re-run attempt")

	u.f.Restart()

	got := make([]byte, unreadChunk)

	// The rebuilt clone's hold on its source is refused until the start serves
	// the source's shard, and is asked again a backoff later on the test clock.
	advanceUntil(t, u.f, "the rebuilt clone finishing", func() bool {
		_, err := u.f.E.Read(t.Context(), u.f.Share.ID, u.heldID, 0, got)
		return err == nil
	})

	if !bytes.Equal(got, srcBytes) {
		t.Errorf("the destination after the next start differs from the source")
	}
}
