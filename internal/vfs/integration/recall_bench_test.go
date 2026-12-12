//go:build vfs_load

package integration

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/openstate"
	"github.com/cubbit/dittofs/pkg/sim"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/test/stress"
)

// recallBound bounds every wait of a recall round on the service: a recall
// never delivered, or a grant never revoked, fails the round at it instead
// of hanging the benchmark, and instead of timing nothing.
const recallBound = time.Minute

// recallDeadline is a delegation's recall deadline: open state's lease
// period. The forced leg moves its clock to it; were open state to lengthen
// it, the leg's rounds would fail at recallBound waiting for the revocation.
const recallDeadline = 90 * time.Second

// recallLeadIn is how far the forced leg moves its clock, untimed, before
// the move it times: to one sweep short of the deadline, so the timed move
// reaches the deadline and wakes the sweep that revokes the grant.
const recallLeadIn = recallDeadline - openstate.SweepEvery

// recallOp names the rounds' durations in the recorder.
const recallOp stress.Op = "recall"

// recallPercentiles are the percentiles each leg reports.
var recallPercentiles = []int{50, 99}

// recallClient is the client side of a recall: the callbacks of a connected
// NFSv4.1 client holding a delegation. Each recall it is sent is handed to
// the round waiting on it; one that answers returns the grant through
// AckRecall from a goroutine of its own, as a client answers CB_RECALL with
// DELEGRETURN, and hands the round AckRecall's answer. It answers no call in
// a dependency's place: the service calls it as it calls an adapter.
type recallClient struct {
	ctx      context.Context
	svc      vfs.Service
	call     vfs.Call // set once connected, before any grant is held
	answers  bool
	recalled chan struct{} // a recall reached the client
	acked    chan error    // AckRecall's answer
	revoked  chan vfs.Revocation
}

var _ vfs.Callbacks = (*recallClient)(nil)

func newRecallClient(ctx context.Context, svc vfs.Service, answers bool) *recallClient {
	return &recallClient{ctx: ctx, svc: svc, answers: answers,
		recalled: make(chan struct{}, 1), acked: make(chan error, 1), revoked: make(chan vfs.Revocation, 1)}
}

func (c *recallClient) RecallGrant(
	_ context.Context, _ vfs.SessionRef, _ []vfs.Principal,
	g vfs.CachingGrant, _ vfs.Handle, to vfs.GrantKind,
) (bool, error) {
	select {
	case c.recalled <- struct{}{}:
	default:
	}
	if c.answers {
		go func() { c.acked <- c.svc.AckRecall(c.ctx, c.call, g.ID, to) }()
	}
	return true, nil
}

func (c *recallClient) Revoked(_ context.Context, r vfs.Revocation) {
	select {
	case c.revoked <- r:
	default:
	}
}

func (c *recallClient) Notify(context.Context, vfs.WatchID, []vfs.Change) error { return nil }

func (c *recallClient) LockWaitOver(context.Context, vfs.LockWaiter, bool) (bool, error) {
	return false, nil
}

func (c *recallClient) RecallAny(context.Context, int) error { return nil }

// recallFixture is a composition a recall leg runs over: the client that
// holds the grants, as the composition's first user, and the client that
// writes, NFSv3-shaped, as its second.
type recallFixture struct {
	nc     *nodeComposition
	svc    vfs.Service
	holder vfs.Call // the first user, as an NFSv4.1 client before it connects
	writer vfs.Call
	root   vfs.Handle
}

// composeRecall builds the composition under the bench directory, at the
// scale loadScaleEnv names, on clock (nil: the wall clock).
func composeRecall(b *testing.B, clock *sim.TestClock) *recallFixture {
	b.Helper()
	// Registered first, so its checks run after the composition's stop.
	prof.Watch(b, prof.Options{})
	base := loadBase(b)
	p, scale := loadScale(b)
	p.clients = 2
	if clock != nil {
		p.clock = clock
	}
	nc := composeNode(b, base, p)
	f := &recallFixture{nc: nc, svc: nc.fs, holder: nc.clients[0], writer: nc.clients[1]}
	f.holder.Caps, f.holder.Session = vfs.NFSv4Caps, vfs.SessionRef{ID: 1}
	root, _, err := f.svc.Root(b.Context(), f.writer, vfs.ShareRef{Path: nc.store.Share.Path})
	if err != nil {
		b.Fatalf("bench: the share's root: %v", err)
	}
	f.root = root
	printLoadBox(b, base, scale, 1)
	return f
}

// connect connects cl as an NFSv4.1 client named name, two steps as one
// confirms its proposal, and answers its call.
func (f *recallFixture) connect(b *testing.B, cl *recallClient, name string) vfs.Call {
	b.Helper()
	ctx := b.Context()
	info := vfs.ClientInfo{Protocol: entity.ProtocolNFSv4, Name: []byte(name), Boot: [8]byte{1}, Recovery: entity.RecoverStatus}
	pr, err := f.svc.Propose(ctx, f.holder, info)
	if err != nil {
		b.Fatalf("bench: propose client %s: %v", name, err)
	}
	info.Proposal = &pr
	id, _, err := f.svc.Connect(ctx, f.holder, info, cl)
	if err != nil {
		b.Fatalf("bench: connect client %s: %v", name, err)
	}
	cl.call = f.holder
	cl.call.Client = id
	return cl.call
}

// delegate makes the file name as the writer, then opens it for reading as
// holder, asking a read delegation, and answers the file and the open. Each
// round takes a file of its own: open state offers no grant on a file for
// one recall deadline after a recall on it ends.
func (f *recallFixture) delegate(b *testing.B, holder vfs.Call, name string) (vfs.Handle, vfs.OpenResult) {
	b.Helper()
	ctx := b.Context()
	res, err := f.svc.Create(ctx, f.writer, f.root, []byte(name), vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: vfs.Attrs{}.WithMode(vfsFileMode)})
	if err != nil {
		b.Fatalf("bench: create %s: %v", name, err)
	}
	r, err := f.svc.Open(ctx, holder, vfs.OpenRequest{H: res.Handle, Disposition: vfs.OpenExisting, Access: entity.ReadData, Want: openstate.GrantRead})
	if err != nil || r.Grant == nil {
		b.Fatalf("bench: open %s asking a delegation: grant %v, %v; want one", name, r.Grant, err)
	}
	return res.Handle, r
}

// recallStarted fails the benchmark unless err is the conflicting write
// answered with a delay for the recall it started.
func recallStarted(b *testing.B, err error) {
	b.Helper()
	var d *vfs.Delay
	if !errors.As(err, &d) || d.Cause != vfs.DelayRecall {
		b.Fatalf("a write under another client's delegation: %v, want ErrDelay(DelayRecall)", err)
	}
}

// recallPayload is what each conflicting write writes.
var recallPayload = []byte("recall")

// reportRecall reports the percentiles of the rounds rec kept.
func reportRecall(b *testing.B, rec *stress.Recorder) {
	for _, p := range recallPercentiles {
		b.ReportMetric(float64(rec.Percentile(recallOp, p))/float64(time.Microsecond), fmt.Sprintf("p%d-µs", p))
	}
}

// BenchmarkRecall times a recall of a delegation through the service, over
// the composition the node builds, on the device under test.
//
// leg=acknowledged, on the wall clock: from a conflicting write, which the
// service answers with a delay while it sends the recall in the background,
// to the same write's retry succeeding, once the holder has returned the
// grant through AckRecall. The retry waits on AckRecall returning, never on
// a backoff, so the figure is the recall's and no retry interval's.
//
// leg=forced, on a test clock: the holder never answers. The clock is moved,
// untimed, to one sweep short of the recall deadline, then timed from the
// move that reaches the deadline to the write's retry succeeding once the
// grant is revoked. The clock jumps, so the figure is not the deadline: it is
// the wall time open state and the service take to revoke the grant and
// admit the write once the deadline has passed.
//
// Each round ends with the write's bytes read back and the holder's grant
// gone, checked off the clock.
func BenchmarkRecall(b *testing.B) {
	b.Run("leg=acknowledged", benchRecallAcknowledged)
	b.Run("leg=forced", benchRecallForced)
}

func benchRecallAcknowledged(b *testing.B) {
	f := composeRecall(b, nil)
	ctx := b.Context()
	cl := newRecallClient(ctx, f.svc, true)
	holder := f.connect(b, cl, "recall-holder")
	rec := stress.NewRecorder()
	round := 0
	for b.Loop() {
		b.StopTimer()
		// Renewed each round, as an NFSv4.1 client's SEQUENCE renews it, so
		// a run longer than a lease period keeps its holder.
		if _, err := f.svc.Renew(ctx, holder, holder.Client); err != nil {
			b.Fatalf("round %d: renew the holder: %v", round, err)
		}
		name := fmt.Sprintf("acknowledged-%d", round)
		h, r := f.delegate(b, holder, name)
		ref := vfs.Anonymous(h)
		b.StartTimer()

		start := time.Now()
		_, err := f.svc.Write(ctx, f.writer, ref, 0, recallPayload, vfs.Unstable)
		recallStarted(b, err)
		select {
		case err := <-cl.acked:
			if err != nil {
				b.Fatalf("round %d: the holder's AckRecall: %v", round, err)
			}
		case <-time.After(recallBound):
			b.Fatalf("round %d: no recall answered within %v", round, recallBound)
		}
		if _, err := f.svc.Write(ctx, f.writer, ref, 0, recallPayload, vfs.Unstable); err != nil {
			b.Fatalf("round %d: the write once the grant was returned: %v", round, err)
		}
		took := time.Since(start)

		b.StopTimer()
		rec.Observe(recallOp, took, 0)
		f.endRound(b, round, name, h, holder, r, vfs.StateBadState)
		round++
		b.StartTimer()
	}
	reportRecall(b, rec)
}

func benchRecallForced(b *testing.B) {
	clock := sim.NewTestClock(time.Now())
	f := composeRecall(b, clock)
	ctx := b.Context()
	// The table's timer armed its first sweep when the composition started
	// open state; this sweep leaves it armed again, its goroutine waiting.
	f.sweep(b, clock, openstate.SweepEvery)
	removed := f.nc.e.Stats().RemovalRuns[removalDone]
	rec := stress.NewRecorder()
	round := 0
	for b.Loop() {
		b.StopTimer()
		// A client of its own each round: a client whose recall missed its
		// deadline is offered no grant for a lease period.
		cl := newRecallClient(ctx, f.svc, false)
		holder := f.connect(b, cl, fmt.Sprintf("forced-holder-%d", round))
		name := fmt.Sprintf("forced-%d", round)
		h, r := f.delegate(b, holder, name)
		ref := vfs.Anonymous(h)
		_, err := f.svc.Write(ctx, f.writer, ref, 0, recallPayload, vfs.Unstable)
		recallStarted(b, err)
		// The recall reached the holder, so the service sends it no more,
		// and its deadline was armed before the write answered.
		select {
		case <-cl.recalled:
		case <-time.After(recallBound):
			b.Fatalf("round %d: no recall sent within %v", round, recallBound)
		}
		f.sweep(b, clock, recallLeadIn)
		// Renewed past the deadline, so the holder's lease outlives it and
		// the grant ends by the recall's deadline alone.
		if _, err := f.svc.Renew(ctx, holder, holder.Client); err != nil {
			b.Fatalf("round %d: renew the holder: %v", round, err)
		}
		rearmed := clock.Armed(openstate.SweepEvery)
		b.StartTimer()

		start := time.Now()
		clock.Advance(openstate.SweepEvery)
		select {
		case rv := <-cl.revoked:
			if rv.Reason != openstate.RevokedGrant || rv.Grant != r.Grant.ID {
				b.Fatalf("round %d: the holder was told %+v, want RevokedGrant naming %v", round, rv, r.Grant.ID)
			}
		case <-time.After(recallBound):
			b.Fatalf("round %d: the grant was not revoked within %v of its deadline", round, recallBound)
		}
		if _, err := f.svc.Write(ctx, f.writer, ref, 0, recallPayload, vfs.Unstable); err != nil {
			b.Fatalf("round %d: the write once the grant was revoked: %v", round, err)
		}
		took := time.Since(start)

		b.StopTimer()
		rec.Observe(recallOp, took, 0)
		awaitSweep(b, rearmed)
		if st, err := f.svc.Renew(ctx, holder, holder.Client); err != nil || !st.RecallableRevoked {
			b.Fatalf("round %d: the holder's renewal: %+v, %v; want RecallableRevoked", round, st, err)
		}
		f.endRound(b, round, name, h, holder, r, vfs.StateRevoked)
		if err := f.svc.Destroy(ctx, holder, holder.Client); err != nil {
			b.Fatalf("round %d: destroy the holder: %v", round, err)
		}
		removed++
		f.awaitRemoved(b, round, removed)
		round++
		b.StartTimer()
	}
	reportRecall(b, rec)
}

// sweep moves clock d, which wakes the table's sweep armed before it, and
// returns once that sweep has armed its next: its goroutine is then waiting
// again, so the next move wakes it. The sweep must be armed and waiting when
// sweep is called.
//
// decision: the sweep's arming is told by the clock's Armed of SweepEvery,
// which any wait of that length would also close. The only other is the
// service's resend of a recall or lock grant not yet sent, and each round
// waits for its recall to be sent before the clock moves. Key the wait on
// the sweep itself if another component comes to wait SweepEvery on the
// node's clock.
func (f *recallFixture) sweep(b *testing.B, clock *sim.TestClock, d time.Duration) {
	b.Helper()
	armed := clock.Armed(openstate.SweepEvery)
	clock.Advance(d)
	awaitSweep(b, armed)
}

// awaitSweep waits for armed, a sweep arming its next.
func awaitSweep(b *testing.B, armed <-chan struct{}) {
	b.Helper()
	select {
	case <-armed:
	case <-time.After(recallBound):
		b.Fatalf("no sweep armed its next within %v", recallBound)
	}
}

// removalDone is engine_removal_runs_total's label for a removal run that
// finished its file's removal.
const removalDone = "done"

// removalPoll is the pause between two looks at the engine's removal runs.
const removalPoll = time.Millisecond

// awaitRemoved waits, off the clock, until the engine's removal loop has
// finished want removals, the round's file's the last, so the removal's store
// writes are not in flight when the next round moves the clock. The engine's
// self-fence reads the same clock: a write transaction outstanding across a
// move of recallLeadIn reads as one outstanding that long with no commit,
// past the fence's bound, and the fenced node refuses the next round's write
// once the grant is revoked.
func (f *recallFixture) awaitRemoved(b *testing.B, round int, want int64) {
	b.Helper()
	backstop := time.After(recallBound)
	for {
		got := f.nc.e.Stats().RemovalRuns[removalDone]
		if got >= want {
			return
		}
		select {
		case <-backstop:
			b.Fatalf("round %d: %d removals finished within %v, want %d", round, got, recallBound, want)
		case <-time.After(removalPoll):
		}
	}
}

// endRound checks, off the clock, that the round's write landed and that
// the holder's grant is gone, the holder's read through it answered a
// StateError of kind gone; then closes the holder's open and removes the
// round's file, so neither the directory nor what the journal holds grows
// with the rounds a run makes.
func (f *recallFixture) endRound(b *testing.B, round int, name string, h vfs.Handle, holder vfs.Call, r vfs.OpenResult, gone vfs.StateKind) {
	b.Helper()
	ctx := b.Context()
	got := make([]byte, len(recallPayload))
	if rd, err := f.svc.Read(ctx, f.writer, vfs.Anonymous(h), 0, got); err != nil || string(got[:rd.N]) != string(recallPayload) {
		b.Fatalf("round %d: read back %q, %v; want %q", round, got[:rd.N], err, recallPayload)
	}
	var se *vfs.StateError
	if _, err := f.svc.Read(ctx, holder, vfs.Delegated(r.Grant.ID, h), 0, got); !errors.As(err, &se) || se.Kind != gone {
		b.Fatalf("round %d: the holder's read under its recalled delegation: %v, want StateError %v", round, err, gone)
	}
	if _, err := f.svc.Close(ctx, holder, r.Ref, vfs.Seqs{}); err != nil {
		b.Fatalf("round %d: close the holder's open: %v", round, err)
	}
	if _, err := f.svc.Unlink(ctx, f.writer, vfs.Target{H: f.root}, []byte(name)); err != nil {
		b.Fatalf("round %d: remove %s: %v", round, name, err)
	}
}
