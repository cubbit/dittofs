package integration

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	filesystem "github.com/cubbit/dittofs/internal/vfs"
	"github.com/cubbit/dittofs/pkg/engine"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/openstate"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// awaiting is the engine with each AwaitClones call delivered on reached as
// it arrives: a pass-through wrapper, the engine answering every call. A
// test reads reached to know a call is waiting behind a clone. A call past
// reached's room is not delivered, so a filesystem that waits again and again
// fails a test on its assertion rather than blocking here.
//
// spurious, set by a test, answers that many waits at once with nil while the
// clone still runs, a fault on cue: a wait that ends before its clone, after
// which the call meets the clone again. during, set before the call, runs as
// each wait begins.
type awaiting struct {
	filesystem.Content
	reached  chan entity.FileID
	spurious atomic.Int32
	during   func()
}

func (a *awaiting) AwaitClones(ctx context.Context, f entity.FileID) error {
	select {
	case a.reached <- f:
	default:
	}
	if a.during != nil {
		a.during()
	}
	if a.spurious.Add(-1) >= 0 {
		return nil
	}
	a.spurious.Store(0)
	return a.Content.AwaitClones(ctx, f)
}

// over is a composeOver wrap calling the engine through a.
func (a *awaiting) over(_ *composition, e filesystem.Content) filesystem.Content {
	a.Content = e
	return a
}

// composeAwaiting is the composition with the engine reached through an
// awaiting wrapper with room for n waits.
func composeAwaiting(t *testing.T, n int) (*composition, *awaiting) {
	t.Helper()
	a := &awaiting{reached: make(chan entity.FileID, n)}

	return composeOver(t, a.over), a
}

// cloneSpares is the content spares a clone's reservation asks the pool for:
// its pieces need one each beside one more, and every source these tests
// clone is one segment cap, so two.
const cloneSpares = 2

// startClone runs a clone of x from src to dst as the administrator, its
// next clone held at phase 1 until release, and answers once it is held,
// with the channel its answer arrives on. A write holds content spares for
// as long as it runs, so the pool the setup writes have drawn on may still
// be refilling, in real time, when the clone's reservation asks for two.
// The wait for them is the pause between attempts, not a proof the
// reservation fits: Stats reports the ready spares with the ones an open
// hold has, and the pool answers a clone's hold against ready minus held, so
// a clone refused retry-later before its phase 1 (RFC 8 §10.2) is sent again,
// as a client does, until it reaches it.
func (c *composition) startClone(t *testing.T, src, dst vfs.Handle, x vfs.Extent) (cloned <-chan error, release func()) {
	t.Helper()
	entered, release := c.HoldNextClone()
	ch := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), backstop)
		defer cancel()
		ch <- c.cloneSpared(ctx, src, dst, x)
	}()
	select {
	case <-entered:
	case err := <-ch:
		t.Fatalf("the clone answered %v before its phase 1 reached the store", err)
	case <-time.After(backstop):
		t.Fatalf("the clone's phase 1 did not reach the store within %v", backstop)
	}
	return ch, release
}

// cloneSpared clones x from src to dst as the administrator once the journal
// holds the spares its reservation asks for, sending it again, as a client
// does, while it is refused for capacity before its phase 1 (see startClone).
func (c *composition) cloneSpared(ctx context.Context, src, dst vfs.Handle, x vfs.Extent) error {
	for {
		if err := c.spares(ctx, cloneSpares); err != nil {
			return err
		}
		_, err := c.fs.Clone(ctx, c.admin, copyArgs(src, dst, x))
		var d *vfs.Delay
		if !errors.As(err, &d) || d.Cause != vfs.DelayCapacity {
			return err
		}
	}
}

// spares returns once the composition's journal holds want content spares:
// a write holds them while it runs and a reservation holds the ones its
// pieces need, so a pool that served the setup writes may still be making
// more, in real time, which no clock reaches. It polls the real condition.
func (c *composition) spares(ctx context.Context, want int) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if js, ok := c.E.Stats().Journals[c.Dir]; ok && js.Stats != nil && js.Stats.Spares >= want {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Millisecond):
		}
	}
}

// waits takes n waits from a's reached, failing the test past the backstop:
// a call that answered instead of waiting never arrives there.
func (a *awaiting) waits(t *testing.T, n int, what string) {
	t.Helper()
	for i := range n {
		select {
		case <-a.reached:
		case <-time.After(backstop):
			t.Fatalf("%s: %d of %d calls waited behind the clone within %v", what, i, n, backstop)
		}
	}
}

// answer is what arrives on ch within the backstop.
func answer(t *testing.T, ch <-chan error, what string) error {
	t.Helper()
	select {
	case err := <-ch:
		return err
	case <-time.After(backstop):
		t.Fatalf("%s did not answer within %v", what, backstop)
		return nil
	}
}

// hold is the hold a held call carries: inside the backstop, so a call
// held past the clone's end answers DelayClone before a test gives up on it.
const hold = backstop / 2

var delayClone = &vfs.Delay{Cause: vfs.DelayClone}

// V30: the service waits inside a call only behind a running clone, and at
// most the call's WithHold. A write into a cloning extent with
// a hold is held, and completes once the clone ends, its bytes
// landing over the clone's; with WithHold(0) it answers DelayClone at once,
// never waiting; with a hold shorter than the clone it answers DelayClone
// once the hold runs out, and a held write whose caller cancels answers
// DelayClone then.
func TestV30(t *testing.T) {
	c, a := composeAwaiting(t, 8)
	src := c.written(t, "src", c.FS.Admin.Principal, 0o644, []byte("abcdefgh"))
	dst := c.written(t, "dst", c.FS.Admin.Principal, 0o644, []byte("01234567"))
	cloned, release := c.startClone(t, src, dst, vfs.Extent{Len: 4})
	ctx, cancel := context.WithTimeout(t.Context(), backstop)
	defer cancel()
	write := func(ctx context.Context) error {
		_, err := c.fs.Write(ctx, c.admin, vfs.Anonymous(dst), 0, []byte("wxyz"), vfs.Unstable)
		return err
	}
	if err := write(vfs.WithHold(ctx, 0)); !errors.Is(err, delayClone) {
		t.Errorf("a write into the cloning extent with WithHold(0): %v, want DelayClone", err)
	}
	if len(a.reached) != 0 {
		t.Error("a write with WithHold(0) waited behind the clone, want DelayClone at once")
	}
	// No clock reaches the hold's timer: the real 20 ms hold running out
	// within the backstop is the assertion.
	if err := write(vfs.WithHold(ctx, 20*time.Millisecond)); !errors.Is(err, delayClone) {
		t.Errorf("a write with a hold shorter than the clone: %v, want DelayClone once it runs out", err)
	}
	a.waits(t, 1, "the write with a short hold")

	cancelled, cancelHeld := context.WithCancel(ctx)
	gaveUp := make(chan error, 1)
	go func() { gaveUp <- write(vfs.WithHold(cancelled, hold)) }()
	a.waits(t, 1, "the write its caller cancels")
	cancelHeld()
	if err := answer(t, gaveUp, "the held write its caller cancelled"); !errors.Is(err, delayClone) {
		t.Errorf("a held write its caller cancelled: %v, want DelayClone", err)
	}

	held := make(chan error, 1)
	go func() { held <- write(vfs.WithHold(ctx, hold)) }()
	a.waits(t, 1, "the held write")
	select {
	case err := <-held:
		t.Fatalf("the held write answered %v while the clone runs", err)
	case err := <-cloned:
		t.Fatalf("the clone answered %v before its release", err)
	default:
	}
	release()
	if err := answer(t, cloned, "the clone"); err != nil {
		t.Fatalf("the clone once released: %v", err)
	}
	if err := answer(t, held, "the held write"); err != nil {
		t.Errorf("the held write once the clone ended: %v, want it to complete", err)
	}
	if got, err := c.readAt(t, dst, 0, 8); err != nil || !bytes.Equal(got, []byte("wxyz4567")) {
		t.Errorf("the destination after the clone and the held write reads %q, %v; want %q", got, err, "wxyz4567")
	}
}

// §5.9: a write past its hold is answered what holds its clone up by then. The
// clone's transaction is what the store commits nothing of, and the engine takes the
// store for stalled only while the write waits: a commit of its background work, which
// the clock's advance also starts, puts that off, so the clock goes on until it does.
// Catches the answer of the attempt that began the wait.
func TestAWritePastItsHoldNamesAStoreStalledMeanwhile(t *testing.T) {
	c, a := composeAwaiting(t, 1)
	src := c.written(t, "src", c.FS.Admin.Principal, 0o644, []byte("abcdefgh"))
	dst := c.written(t, "dst", c.FS.Admin.Principal, 0o644, []byte("01234567"))
	cloned, release := c.startClone(t, src, dst, vfs.Extent{Len: 4})
	c.Stall()
	ctx, cancel := context.WithTimeout(t.Context(), backstop)
	defer cancel()
	fenced := func(d engine.Condition) bool { return d.Name == "node_fenced" }
	a.during = func() {
		for !slices.ContainsFunc(c.E.Stats().Node.Conditions, fenced) && ctx.Err() == nil {
			c.Clock.Advance(31 * time.Second) // the fence's 30 s and more
			time.Sleep(time.Millisecond)
		}
	}
	_, err := c.fs.Write(vfs.WithHold(ctx, 200*time.Millisecond), c.admin, vfs.Anonymous(dst), 0, []byte("wxyz"), vfs.Unstable)
	if want := (&vfs.Delay{Cause: vfs.DelayCommit}); !errors.Is(err, want) {
		t.Errorf("a write whose hold ran out behind a clone, the store stalled meanwhile: %v, want %v; the node's conditions are %+v", err, want, c.E.Stats().Node.Conditions)
	}
	c.Unstall()
	release()
	if err := answer(t, cloned, "the clone"); err != nil {
		t.Errorf("the clone once the store commits again: %v", err)
	}
}

// V29, the clone case: a 1 GiB clone of a VM disk under writes, with a lease
// break pending. alice-pc holds the disk open, denying writes, under a
// read-and-handle lease, and build01's write open has started its break.
// Each of alice-pc's writes into the source extent is held behind the clone,
// holding neither its open-state step nor any lock, so alice-pc's
// acknowledgement of the break and a new open of the disk by build01 both
// answer during the clone; once it ends, each held write runs its checks
// again and completes, and the snapshot holds the disk as the clone read it.
func TestV29Clone(t *testing.T) {
	const writers = 4
	c, a := composeAwaiting(t, writers)
	ctx, cancel := context.WithTimeout(t.Context(), backstop)
	defer cancel()
	disk := c.written(t, "disk", c.FS.Admin.Principal, 0o666, []byte("boot"))
	if _, err := c.fs.SetAttr(ctx, c.admin, vfs.Target{H: disk}, vfs.AttrChange{Attrs: entity.Attrs{}.WithSize(1 << 30)}); err != nil {
		t.Fatalf("growing the disk to 1 GiB: %v", err)
	}
	snap := c.written(t, "disk.snap", c.FS.Admin.Principal, 0o666, nil)

	pc := c.smb(t, "alice-pc", c.alice.Principal)
	open := func(access entity.AccessMask) vfs.OpenRequest {
		return vfs.OpenRequest{Dir: c.FS.Root, Name: []byte("disk"), Disposition: vfs.OpenExisting, Access: access, Timeout: time.Minute}
	}
	req := open(entity.ReadData | entity.WriteData)
	req.Deny, req.Lease, req.Want = entity.WriteData, vfs.LeaseKey{1}, openstate.GrantRead|openstate.GrantHandle
	leased, err := c.fs.Open(ctx, pc, req)
	if err != nil || leased.Grant == nil {
		t.Fatalf("alice-pc's leased open: %+v, %v", leased.Grant, err)
	}
	build := c.smb(t, "build01", c.bob.Principal)
	if _, err := c.fs.Open(ctx, build, open(entity.WriteData)); !errors.Is(err, vfs.ErrDelay) {
		t.Fatalf("build01's write open against the cached deny-write: %v, want ErrDelay while the lease breaks", err)
	}

	cloned, release := c.startClone(t, disk, snap, vfs.Extent{Len: 1 << 30})
	wrote := make(chan error, writers)
	for i := range writers {
		go func() {
			_, err := c.fs.Write(vfs.WithHold(ctx, hold), pc, leased.Ref, int64(i)<<20, []byte("vm"), vfs.Unstable)
			wrote <- err
		}()
	}
	a.waits(t, writers, "alice-pc's writes into the source extent")

	// Each call gets a deadline well inside the backstop: one waiting on a
	// lock or open-state step a held write kept answers at it instead.
	short := func() context.Context {
		ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		t.Cleanup(cancel)
		return ctx
	}
	if err := c.fs.AckRecall(short(), pc, leased.Grant.ID, openstate.GrantNone); err != nil {
		t.Errorf("alice-pc's acknowledgement of the break during the clone: %v", err)
	}
	if r, err := c.fs.Open(short(), build, open(entity.ReadData)); err != nil {
		t.Errorf("build01's read open of the disk during the clone: %v", err)
	} else if _, err := c.fs.Close(short(), build, r.Ref, vfs.Seqs{}); err != nil {
		t.Errorf("build01's close during the clone: %v", err)
	}
	select {
	case err := <-wrote:
		t.Fatalf("a held write answered %v while the clone runs", err)
	default:
	}

	release()
	if err := answer(t, cloned, "the clone"); err != nil {
		t.Fatalf("the clone once released: %v", err)
	}
	for range writers {
		if err := answer(t, wrote, "a held write"); err != nil {
			t.Errorf("a held write once the clone ended: %v, want it to complete", err)
		}
	}
	for i := range writers {
		if got, err := c.readAt(t, disk, int64(i)<<20, 2); err != nil || !bytes.Equal(got, []byte("vm")) {
			t.Errorf("the disk at %d MiB after the held writes reads %q, %v; want %q", i, got, err, "vm")
		}
	}
	if got, err := c.readAt(t, snap, 0, 4); err != nil || !bytes.Equal(got, []byte("boot")) {
		t.Errorf("the snapshot reads %q, %v; want the disk as the clone read it, %q", got, err, "boot")
	}
	if got, err := c.readAt(t, snap, 1<<20, 2); err != nil || !bytes.Equal(got, []byte{0, 0}) {
		t.Errorf("the snapshot at 1 MiB reads %q, %v; want the hole the clone read there", got, err)
	}
}

// gateCount is a wait gate that admits or refuses as told, and counts the
// admits it was asked and the places given back: the caller's input, as an
// adapter's session is.
type gateCount struct {
	refuse           bool
	admits, releases atomic.Int32
}

func (g *gateCount) admit() (func(), bool) {
	g.admits.Add(1)
	if g.refuse {
		return nil, false
	}
	return func() { g.releases.Add(1) }, true
}

// The service asks a call's wait gate once, just before the call's first wait
// behind a clone, and calls its release once, as the call returns: a call with
// a zero hold asks none and answers DelayClone at once; a gate that refuses
// answers DelayClone at once, no wait begun; one that admits keeps its one
// place through every wait, a second meeting of the clone after a wait that
// ended early included, and gets it back once the clone ends and the call
// completes.
func TestHeldAsksTheWaitGateOnce(t *testing.T) {
	c, a := composeAwaiting(t, 8)
	src := c.written(t, "src", c.FS.Admin.Principal, 0o644, []byte("abcdefgh"))
	dst := c.written(t, "dst", c.FS.Admin.Principal, 0o644, []byte("01234567"))
	cloned, release := c.startClone(t, src, dst, vfs.Extent{Len: 4})
	ctx, cancel := context.WithTimeout(t.Context(), backstop)
	defer cancel()
	write := func(ctx context.Context, g *gateCount) error {
		_, err := c.fs.Write(vfs.WithWaitGate(ctx, g.admit), c.admin, vfs.Anonymous(dst), 0, []byte("wxyz"), vfs.Unstable)
		return err
	}

	zero := &gateCount{}
	if err := write(vfs.WithHold(ctx, 0), zero); !errors.Is(err, delayClone) || zero.admits.Load() != 0 {
		t.Errorf("a write with WithHold(0): %v, %d asks of its gate; want DelayClone and none", err, zero.admits.Load())
	}

	refusing := &gateCount{refuse: true}
	if err := write(vfs.WithHold(ctx, hold), refusing); !errors.Is(err, delayClone) {
		t.Errorf("a write its gate refuses: %v, want DelayClone at once", err)
	}
	if got := refusing.admits.Load(); got != 1 {
		t.Errorf("a write its gate refuses asked it %d times, want 1", got)
	}
	if len(a.reached) != 0 {
		t.Error("a write its gate refused waited behind the clone, want DelayClone at once")
	}

	admitting := &gateCount{}
	a.spurious.Store(1)
	held := make(chan error, 1)
	go func() { held <- write(vfs.WithHold(ctx, hold), admitting) }()
	a.waits(t, 2, "the admitted write, woken once before the clone ends")
	if got, back := admitting.admits.Load(), admitting.releases.Load(); got != 1 || back != 0 {
		t.Errorf("while the admitted write waits: %d asks, %d releases; want 1 ask and none given back", got, back)
	}
	release()
	if err := answer(t, cloned, "the clone"); err != nil {
		t.Fatalf("the clone once released: %v", err)
	}
	if err := answer(t, held, "the admitted write"); err != nil {
		t.Errorf("the admitted write once the clone ended: %v, want it to complete", err)
	}
	if got, back := admitting.admits.Load(), admitting.releases.Load(); got != 1 || back != 1 {
		t.Errorf("once the admitted write returned: %d asks, %d releases; want 1 of each", got, back)
	}
}
