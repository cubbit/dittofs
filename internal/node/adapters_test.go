package node_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfsclient"
	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfswire"
	"github.com/cubbit/dittofs/internal/node"
	"github.com/cubbit/dittofs/internal/node/nodetest"
	"github.com/cubbit/dittofs/pkg/adapter"
	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv"
	"github.com/cubbit/dittofs/pkg/metadata/kv/badgerkv"
	"github.com/cubbit/dittofs/pkg/metadata/kv/kvtest"
	"github.com/cubbit/dittofs/pkg/metrics"
	"github.com/cubbit/dittofs/pkg/node/apiv1"
	"github.com/cubbit/dittofs/pkg/sim"
)

// The adapters in the node's start and stop: the real adapters nfs.New and
// smb.New build, bound on loopback as nodetest's bootstrap names it, what
// apply hands their slots from the settings' rows, one walk of the settings
// a pass reads.

var ready = answer{http.StatusOK, "ready"}

// adapterRows is the rows whose section runs the adapter at port, enabled or not,
// as a settings write leaves them: the walk reads them over the section's
// defaults.
func adapterRows(prefix string, enabled bool, port uint16) map[string]string {
	return map[string]string{
		prefix + ".enabled": strconv.FormatBool(enabled),
		prefix + ".port":    strconv.Itoa(int(port)),
	}
}

// allRows is the rows of several sections' writes in one map, as one write
// no pass can read half of.
func allRows(rows ...map[string]string) map[string]string {
	out := map[string]string{}

	for _, r := range rows {
		maps.Copy(out, r)
	}

	return out
}

// writeRows writes each row beneath the table's check, in one transaction,
// and has the node apply the settings generation it moved, as the wait a
// write on this node makes.
func writeRows(t *testing.T, h *nodetest.Harness, rows map[string]string) {
	t.Helper()
	putSettings(t, h, rows)

	if err := h.Node().Applied(t.Context()); err != nil {
		t.Fatalf("Applied: %v", err)
	}
}

// writeNodeRows writes each of the node's own rows beneath the table's
// check, in one transaction, and has the node apply the settings generation
// it moved, as writeRows does the installation's.
func writeNodeRows(t *testing.T, h *nodetest.Harness, rows map[string]string) {
	t.Helper()
	putNodeSettings(t, h, rows)

	if err := h.Node().Applied(t.Context()); err != nil {
		t.Fatalf("Applied: %v", err)
	}
}

// putNodeSettings writes each of the node's own rows, key to value, in one
// transaction, as putSettings writes the installation's.
func putNodeSettings(t *testing.T, h *nodetest.Harness, rows map[string]string) {
	t.Helper()

	scope := entity.SettingScope{Kind: entity.ScopeNode, ID: h.NodeID()}

	err := h.Store().ControlPlane().
		Write(t.Context(), entity.WriteMeta{}, func(tx entity.ControlPlaneTx) error {
			for key, value := range rows {
				old, _, err := tx.Setting(scope, key)
				if err != nil {
					return err
				}

				setting := entity.Setting{Scope: scope, Key: key, Value: []byte(value)}
				if _, err := tx.PutSetting(setting, old.Generation); err != nil {
					return err
				}
			}

			return nil
		})
	if err != nil {
		t.Fatalf("put the node's %v: %v", rows, err)
	}
}

// dialFrom connects to port on target with local as its source address, as a
// machine with several addresses sends, closed when the test ends.
func dialFrom(t *testing.T, local, target string, port uint16) net.Conn {
	t.Helper()

	d := net.Dialer{LocalAddr: &net.TCPAddr{IP: net.ParseIP(local)}, Timeout: 5 * time.Second}

	c, err := d.Dial("tcp", net.JoinHostPort(target, strconv.Itoa(int(port))))
	if err != nil {
		t.Fatalf("dialing port %d from %s: %v", port, local, err)
	}

	t.Cleanup(func() { _ = c.Close() })

	return c
}

// nfsAt is the loopback address the started node serves NFS on. A node
// set up with NFS at port 0 binds a port the system picks, which, unlike a
// port freePort named, no other socket can take before the bind.
func nfsAt(t testing.TB, h *nodetest.Harness) netip.AddrPort {
	t.Helper()
	port := h.Node().NFSPort()
	if port == 0 {
		t.Fatalf("NFS serves on no port after Start; refused: %+v", h.Node().Refused())
	}
	return netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), port)
}

// freePort is a loopback port no listener holds, from below the ephemeral
// range, so neither the node's own port-0 listeners nor any other port-0 bind
// can take it before the node binds it or the test probes it
// (node.FreeLoopbackPort).
func freePort(t *testing.T) uint16 {
	t.Helper()
	return node.FreeLoopbackPort(t)
}

// listens reports whether a dial to port on loopback connects.
func listens(port uint16) bool {
	c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 5*time.Second)
	if err != nil {
		return false
	}
	_ = c.Close()
	return true
}

// built is the adapter the node's slots built last for each protocol, as
// OnAdapter hands them.
type built struct {
	mu sync.Mutex
	by map[string]adapter.Adapter
}

func (b *built) keep(protocol string, a adapter.Adapter) adapter.Adapter {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.by == nil {
		b.by = map[string]adapter.Adapter{}
	}
	b.by[protocol] = a
	return a
}

func (b *built) last(protocol string) adapter.Adapter {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.by[protocol]
}

// heldStop is a real adapter with a fault on cue: its Stop stops the adapter,
// says so on stopped, then holds until release closes, as a drain that runs
// long. A second Stop does the same, once the first has stopped it.
type heldStop struct {
	adapter.Adapter
	stopped chan<- struct{}
	release <-chan struct{}
}

func (h heldStop) Stop(ctx context.Context) error {
	err := h.Adapter.Stop(ctx)
	h.stopped <- struct{}{}
	<-h.release
	return err
}

// deadlineStop is a real adapter whose Stop stops the adapter, says so on
// stopped, then drains until its context ends, as a drain with a request
// still running does until the drain deadline, and sends on ended how far
// the node's clock had moved when it did.
type deadlineStop struct {
	adapter.Adapter
	clock   *sim.TestClock
	stopped chan<- struct{}
	ended   chan<- time.Duration
}

func (d deadlineStop) Stop(ctx context.Context) error {
	err := d.Adapter.Stop(ctx)
	d.stopped <- struct{}{}
	<-ctx.Done()
	d.ended <- d.clock.Elapsed()
	return err
}

// endedAt is how far past start a held drain ended, failing the test if
// none has 10 s after the clock passed its deadline.
func endedAt(t *testing.T, ended <-chan time.Duration, start time.Duration) time.Duration {
	t.Helper()
	select {
	case at := <-ended:
		return at - start
	case <-time.After(10 * time.Second):
		t.Fatal("no held drain ended within 10 s of the clock reaching its deadline")
		return 0
	}
}

// waitingSidecar serves both adapters with a fault on cue: while cue is set,
// the next Sync says so on entered and returns only once its context ends,
// as a sidecar that cannot be brought to match.
type waitingSidecar struct {
	cue     atomic.Bool
	entered chan struct{}
}

func (*waitingSidecar) Name() string       { return "waiting" }
func (*waitingSidecar) Adapters() []string { return []string{"nfs", "smb"} }

func (s *waitingSidecar) Sync(ctx context.Context, _ []adapter.Serving) error {
	if s.cue.CompareAndSwap(true, false) {
		s.entered <- struct{}{}
		<-ctx.Done()
		return ctx.Err()
	}
	return nil
}

// holdingSidecar serves both adapters with a fault on cue: while cue is set,
// the next Sync hands the test the set it was given, on synced, and holds
// until release closes, as a sidecar slow to match.
type holdingSidecar struct {
	cue     atomic.Bool
	synced  chan []adapter.Serving
	release chan struct{}
}

func newHoldingSidecar() *holdingSidecar {
	return &holdingSidecar{synced: make(chan []adapter.Serving, 1), release: make(chan struct{})}
}

func (*holdingSidecar) Name() string       { return "holding" }
func (*holdingSidecar) Adapters() []string { return []string{"nfs", "smb"} }

func (s *holdingSidecar) Sync(_ context.Context, set []adapter.Serving) error {
	if s.cue.CompareAndSwap(true, false) {
		s.synced <- set
		<-s.release
	}
	return nil
}

// held is the set the held Sync was handed, failing the test if none is
// held within 10 s of what.
func (s *holdingSidecar) held(t *testing.T, what string) []adapter.Serving {
	t.Helper()
	select {
	case set := <-s.synced:
		return set
	case <-time.After(10 * time.Second):
		t.Fatalf("no sidecar Sync held within 10 s of %s", what)
		return nil
	}
}

// hears waits for the held adapter's Stop to stop it, failing the test after
// 10 s.
func hears(t *testing.T, stopped <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-stopped:
	case <-time.After(10 * time.Second):
		t.Fatalf("%s: no held Stop within 10 s", what)
	}
}

// rebuild has the node's next pass rebuild SMB at port: the settings
// generation moves, and reconcile is woken.
func rebuild(t *testing.T, h *nodetest.Harness, port uint16) {
	t.Helper()
	putSettings(t, h, adapterRows("adapters.smb", true, port))
	h.Node().Wake()
}

// Start runs the first full reconcile, then the adapters' step, then
// reconcile's loop. An enabled adapter listens from the adapters' step on,
// not at step 4 nor in the first full reconcile, so no client reaches a node
// that has not reconciled; once Start returns the node is ready (RFC 23
// §2.2, §12's "§2.2 order").
func TestAnAdapterListensOnlyFromTheAdaptersStep(t *testing.T) {
	port := freePort(t)
	type step struct {
		name    string
		listens bool
	}
	var mu sync.Mutex
	var steps []step
	h := nodetest.New(t, nodetest.Watch(), nodetest.WithNew(node.NewStepping(func(_ *node.Node, name string) {
		if strings.HasPrefix(name, "wait ") || strings.HasPrefix(name, "stop ") {
			return
		}
		l := listens(port)
		mu.Lock()
		defer mu.Unlock()
		steps = append(steps, step{name, l})
	})))
	putSettings(t, h, adapterRows("adapters.smb", true, port))
	started(t, h)

	want := []step{
		{"refuse", false},
		{"listeners", false},
		{"register", false},
		{"apply", false},
		{"engine", false},
		{"identity", false},
		{"filesystem", false},
		{"runner", false},
		{"api", false},
		{"first reconcile", false},
		{"adapters", true},
		{"reconcile", true},
	}
	mu.Lock()
	got := slices.Clone(steps)
	mu.Unlock()
	if !slices.Equal(got, want) {
		t.Errorf("start steps, and whether SMB's port took a dial after each: got %v, want %v", got, want)
	}
	api, _ := h.Node().Addrs()
	if got := get(t, api, "/health/ready"); got != ready {
		t.Errorf("readiness after Start: got %+v, want 200 ready", got)
	}
}

// An adapter refused at start, its port held, does not fail the start: the
// node is ready, NFS serves, and the refusal names SMB's record at the
// settings generation the first full reconcile read. It is retried on
// reconcile's backoff, with no counter moving: once the port is freed and the
// clock advances 1 s, SMB serves and the refusal is gone (RFC 20 §3.7, RFC 23
// §2.2, §2.3, §2.4).
func TestAnAdapterRefusedAtStartIsRetriedUntilItServes(t *testing.T) {
	h := nodetest.New(t, nodetest.Watch())
	waiting := make(chan struct{}, 1)
	h.Node().OnReconcileWait(func() {
		select {
		case waiting <- struct{}{}:
		default:
		}
	})
	configure(t, h, storeA) // a settings generation above zero for the refusal to carry
	held, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = held.Close() })
	port, nfs := uint16(held.Addr().(*net.TCPAddr).Port), freePort(t)
	putSettings(t, h, adapterRows("adapters.nfs", true, nfs))
	putSettings(t, h, adapterRows("adapters.smb", true, port))
	started(t, h)

	api, _ := h.Node().Addrs()
	if got := get(t, api, "/health/ready"); got != ready {
		t.Errorf("readiness with SMB refused at start: got %+v, want 200 ready", got)
	}
	if !listens(nfs) {
		t.Errorf("with SMB refused at start NFS's port %d takes no dial, want NFS serving", nfs)
	}
	gen := counters(t, h).Settings
	refused := h.Node().Refused()
	if len(refused) != 1 || refused[0].Record.Kind != entity.ResourceAdapter || string(refused[0].Record.ID) != "smb" || refused[0].Generation != gen {
		t.Fatalf("refused after Start with SMB's port held: %s, want smb's adapter record at settings generation %d", describe(refused), gen)
	}

	_ = held.Close()
	select {
	case <-waiting: // reconcile's first wait after Start is set on the clock
	case <-time.After(10 * time.Second):
		t.Fatal("reconcile's loop set no wait within 10 s of Start")
	}
	moved := h.Node().Moved()
	h.Clock().Advance(time.Second)
	select {
	case <-moved:
	case <-time.After(10 * time.Second):
		t.Fatal("no reconcile pass within 10 s of the clock advancing 1 s")
	}
	if got := h.Node().Refused(); len(got) != 0 {
		t.Errorf("refused after the port was freed and the clock advanced 1 s: %s, want none", describe(got))
	}
	if !listens(port) {
		t.Errorf("SMB's port %d, freed, takes no dial after the clock advanced 1 s", port)
	}
}

// Stop syncs the sidecar with the empty set while both adapters still serve,
// readiness answering draining meanwhile, and both adapters have stopped
// before the operation runner's part stops (RFC 23 §2.2's stop steps 2 and
// 3, RFC 20 §3.5).
func TestStopSyncsTheEmptySetThenStopsEveryAdapter(t *testing.T) {
	var b built
	type states struct{ nfs, smb adapter.State }
	atRunner := make(chan states, 1)
	h := nodetest.New(t, nodetest.Watch(), nodetest.WithNew(node.NewStepping(func(_ *node.Node, step string) {
		if step == "wait runner" {
			atRunner <- states{b.last("nfs").Health().State, b.last("smb").Health().State}
		}
	})))
	side := newHoldingSidecar()
	h.Node().SetSidecar(side)
	h.Node().OnAdapter(b.keep)
	putSettings(t, h, adapterRows("adapters.nfs", true, 0))
	putSettings(t, h, adapterRows("adapters.smb", true, 0))
	if err := h.Node().Start(t.Context()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	api, _ := h.Node().Addrs()

	side.cue.Store(true)
	stopped := make(chan error, 1)
	go func() { stopped <- h.Node().Stop(context.Background()) }()
	set := side.held(t, "Stop")
	during := states{b.last("nfs").Health().State, b.last("smb").Health().State}
	readiness := get(t, api, "/health/ready")
	close(side.release)
	if err := answered(t, stopped); err != nil {
		t.Fatalf("Stop: %v", err)
	}

	if len(set) != 0 {
		t.Errorf("Stop's first Sync carried %v, want the empty set", set)
	}
	if during != (states{adapter.StateServing, adapter.StateServing}) {
		t.Errorf("while Stop's first Sync ran: nfs %s, smb %s; want both serving", during.nfs, during.smb)
	}
	if readiness != draining {
		t.Errorf("readiness while the adapters stop: got %+v, want draining", readiness)
	}
	select {
	case got := <-atRunner:
		if got != (states{adapter.StateStopped, adapter.StateStopped}) {
			t.Errorf("as the runner's part stops: nfs %s, smb %s; want both stopped", got.nfs, got.smb)
		}
	default:
		t.Error("Stop never waited on the runner's part")
	}
}

// An adapter whose drain holds past the adapters' bound, the drain deadline
// plus 30 s, 130 s with drain_timeouts of 90 s and 100 s, is named not
// stopped within it, and leaves the filesystem, the engine and the store
// open under it, while reconcile, the runner and the listeners, which do not
// use it, stop. A later Stop, once it ended, closes the rest (RFC 23 §2.2).
func TestADrainPastItsBoundLeavesTheFilesystemOpen(t *testing.T) {
	var h *nodetest.Harness
	s := newSteps(t, &h)
	h = nodetest.New(t, nodetest.Watch(), nodetest.WithNew(node.NewStepping(s.stepped)))
	stoppedSMB, release := make(chan struct{}, 2), make(chan struct{})
	h.Node().OnAdapter(func(protocol string, a adapter.Adapter) adapter.Adapter {
		if protocol == "smb" {
			return heldStop{a, stoppedSMB, release}
		}
		return a
	})
	putSettings(t, h, adapterRows("adapters.nfs", true, 0))
	smb := adapterRows("adapters.smb", true, 0)
	smb["adapters.smb.drain_timeout"] = `"100s"`
	putSettings(t, h, smb)
	if err := h.Node().Start(t.Context()); err != nil {
		t.Fatalf("Start: %v", err)
	}

	stopped := make(chan error, 1)
	go func() { stopped <- h.Node().Stop(context.Background()) }()
	waitFor(t, s.waits, "adapters")
	hears(t, stoppedSMB, "the adapters' part")
	h.Clock().Advance(130 * time.Second)
	err := answered(t, stopped)
	for _, want := range []string{"stop adapters: not stopped within 2m10s", "stop filesystem: left open", "stop engine: left open", "stop store: left open"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("Stop with SMB's drain held: got %v, want it to say %q", err, want)
		}
	}
	if got, want := stopsIn(s.reported()), []string{"stop reconcile", "stop api", "stop runner", "stop listeners"}; !slices.Equal(got, want) {
		t.Errorf("parts stopped with SMB's drain held: got %v, want %v", got, want)
	}

	close(release)
	if err := h.Node().Stop(context.Background()); err != nil {
		t.Errorf("Stop once SMB's drain ended: got %v, want nil", err)
	}
}

// The adapters drain until the drain deadline, the step's start plus the
// longest drain_timeout, 100 s here, on the node's clock, and no sooner: SMB,
// draining until its context ends, still drains 31 s in, past the 30 s every
// other part is given, and 99 s in, the filesystem's part not stopped, and
// ends at 100 s, when Stop goes on inside the step's bound (RFC 23 §2.2).
// Each move of the clock waits for the operation runner's turn it wakes, so
// what else the move woke has had that long to run.
func TestTheAdaptersDrainUntilTheDeadline(t *testing.T) {
	var h *nodetest.Harness
	s := newSteps(t, &h)
	h = nodetest.New(t, nodetest.Watch(), nodetest.WithNew(node.NewStepping(s.stepped)))
	turned := make(chan struct{}, 1)
	h.Node().OnRunnerTurn(func(context.Context) {
		select {
		case turned <- struct{}{}:
		default:
		}
	})
	stoppedSMB, ended := make(chan struct{}, 1), make(chan time.Duration, 1)
	h.Node().OnAdapter(func(protocol string, a adapter.Adapter) adapter.Adapter {
		if protocol == "smb" {
			return deadlineStop{a, h.Clock(), stoppedSMB, ended}
		}
		return a
	})
	putSettings(t, h, adapterRows("adapters.nfs", true, 0))
	smb := adapterRows("adapters.smb", true, 0)
	smb["adapters.smb.drain_timeout"] = `"100s"`
	putSettings(t, h, smb)
	if err := h.Node().Start(t.Context()); err != nil {
		t.Fatalf("Start: %v", err)
	}

	stopped := make(chan error, 1)
	go func() { stopped <- h.Node().Stop(context.Background()) }()
	waitFor(t, s.waits, "adapters") // the deadline is set as the step starts
	hears(t, stoppedSMB, "the adapters' part")
	start := h.Clock().Elapsed()
	for _, d := range []time.Duration{31 * time.Second, 68 * time.Second} {
		select {
		case <-turned:
		default:
		}
		h.Clock().Advance(d)
		select {
		case <-turned:
		case <-time.After(10 * time.Second):
			t.Fatalf("%v into the step the operation runner has not turned, want it running past the adapters' part", h.Clock().Elapsed()-start)
		}
		if slices.Contains(s.reported(), "stop filesystem") {
			t.Fatalf("%v into the step the filesystem's part has stopped, want it open while SMB drains", h.Clock().Elapsed()-start)
		}
	}
	h.Clock().Advance(time.Second)
	if got := endedAt(t, ended, start); got != 100*time.Second {
		t.Errorf("SMB's drain ended %v into the step, want at the deadline, 100 s", got)
	}
	if err := answered(t, stopped); err != nil {
		t.Errorf("Stop with SMB draining until the deadline: got %v, want nil", err)
	}
	want := []string{"stop reconcile", "stop adapters", "stop api", "stop runner", "stop filesystem", "stop budgets", "stop identity", "stop engine", "stop listeners", "stop store"}
	if got := stopsIn(s.reported()); !slices.Equal(got, want) {
		t.Errorf("parts stopped: got %v, want %v", got, want)
	}
}

// A pass rebuilding SMB for a new port waits on the old adapter's drain,
// held here, reporting reconcile's loop idle every 10 s on the node's clock,
// so 90 s into the drain the node is live; once the drain ends SMB serves on
// the new port (RFC 25 §3.5, RFC 23 §2.3). NFS stays disabled: an accept
// loop reports on the runtime's clock, which the test does not move.
//
// Before each move of the clock every watched loop is parked on it: the drain
// wait, the runner, the status writer and the sweep have each set their next
// wait since the last move. A loop that set its wait only after a move would
// be due at a later move than the one the liveness check follows.
func TestARebuildWaitingOnADrainKeepsTheNodeLive(t *testing.T) {
	h := nodetest.New(t, nodetest.Watch())
	stoppedSMB, release := make(chan struct{}, 4), make(chan struct{})
	var b built
	h.Node().OnAdapter(func(p string, a adapter.Adapter) adapter.Adapter { return b.keep(p, heldStop{a, stoppedSMB, release}) })
	// Where each loop last set its wait, on the clock's Elapsed; -1 before.
	var drain, runner, status, sweep atomic.Int64
	for _, at := range []*atomic.Int64{&drain, &runner, &status, &sweep} {
		at.Store(-1)
	}
	set := func(at *atomic.Int64) { at.Store(int64(h.Clock().Elapsed())) }
	h.Node().OnDrainWait(func() { set(&drain) })
	h.Node().OnRunnerTurn(func(context.Context) { set(&runner) })
	h.Node().OnStatus(func(entity.NodeStatus, bool) { set(&status) })
	h.Node().OnSweep(func([]metadata.Swept) { set(&sweep) })
	// The new port is 0, read back once bound, so no other socket can take it
	// during the drain.
	from := freePort(t)
	putSettings(t, h, adapterRows("adapters.smb", true, from))
	started(t, h)
	end := sync.OnceFunc(func() { close(release) })
	t.Cleanup(end)

	rebuild(t, h, 0)
	hears(t, stoppedSMB, "the rebuild")
	api, _ := h.Node().Addrs()
	base := int64(h.Clock().Elapsed())
	wait(t, "every loop parked as the drain starts", func() bool {
		return drain.Load() == base && runner.Load() == base && status.Load() >= 0 && sweep.Load() >= 0
	})
	// The sweep waits 30 s from its turn, the others less than a move: each of
	// them turns at every move, the sweep within the last 30 s.
	for i := 1; i <= 9; i++ {
		h.Clock().Advance(10 * time.Second)
		at := base + int64(i)*int64(10*time.Second)
		wait(t, fmt.Sprintf("the drain wait, runner and status writer parked at %v and the sweep after %v, %d s into the drain",
			time.Duration(at), time.Duration(at)-sweepInterval, 10*i), func() bool {
			return drain.Load() == at && runner.Load() == at && status.Load() == at && sweep.Load() > at-int64(sweepInterval)
		})
		if got := get(t, api, "/health/live"); got != (answer{http.StatusOK, "live"}) {
			t.Fatalf("liveness %d s into the drain: got %v, want 200 live", 10*i, got)
		}
	}
	end()
	wait(t, "SMB serving on its new port", func() bool {
		at := b.last("smb").Addrs()[adapter.Socket{Service: "smb", Network: "tcp"}]
		return len(at) == 1 && at[0].Port() != from && listens(at[0].Port())
	})
	if listens(from) {
		t.Errorf("after the rebuild SMB's old port %d takes a dial", from)
	}
}

// A Stop while a pass waits on a rebuild's drain stops reconcile within its
// bound, the clock still, and does not cut the drain short: the old adapter
// drains on to stop step 2's deadline, 90 s, its drain_timeout, and the
// adapters' part joins it, stopping that adapter again (RFC 23 §2.2, RFC 20
// §3.4).
func TestAStopJoinsTheDrainOfARebuild(t *testing.T) {
	var h *nodetest.Harness
	s := newSteps(t, &h)
	h = nodetest.New(t, nodetest.Watch(), nodetest.WithNew(node.NewStepping(s.stepped)))
	stoppedSMB, ended := make(chan struct{}, 2), make(chan time.Duration, 2)
	var first atomic.Bool
	h.Node().OnAdapter(func(protocol string, a adapter.Adapter) adapter.Adapter {
		if protocol == "smb" && first.CompareAndSwap(false, true) { // the adapter the rebuild replaces
			return deadlineStop{a, h.Clock(), stoppedSMB, ended}
		}
		return a
	})

	putSettings(t, h, adapterRows("adapters.smb", true, 0))
	if err := h.Node().Start(t.Context()); err != nil {
		t.Fatalf("Start: %v", err)
	}

	rebuild(t, h, freePort(t))
	hears(t, stoppedSMB, "the rebuild")
	stopped := make(chan error, 1)
	go func() { stopped <- h.Node().Stop(context.Background()) }()
	waitFor(t, s.waits, "adapters")
	hears(t, stoppedSMB, "the adapters' part")
	start := h.Clock().Elapsed()
	for _, d := range []time.Duration{31 * time.Second, 58 * time.Second, time.Second} {
		h.Clock().Advance(d)
	}
	for range 2 {
		if got := endedAt(t, ended, start); got != 90*time.Second {
			t.Errorf("a Stop of the rebuild's old adapter ended its drain %v into stop step 2, want at its deadline, 90 s", got)
		}
	}
	if err := answered(t, stopped); err != nil {
		t.Errorf("Stop during the rebuild: got %v, want nil", err)
	}
}

// A sidecar Sync that a rebuild's drain holds, one that returns only once its
// context ends, ends with stop step 2's drain deadline and holds the step no
// longer: once the clock reaches the deadline Stop finishes inside the step's
// bound, NFS and both of SMB's ports stopped (RFC 23 §2.2, RFC 20 §3.5).
func TestARebuildsSyncEndsByTheDrainDeadline(t *testing.T) {
	var h *nodetest.Harness
	s := newSteps(t, &h)
	h = nodetest.New(t, nodetest.Watch(), nodetest.WithNew(node.NewStepping(s.stepped)))
	side := &waitingSidecar{entered: make(chan struct{}, 1)}
	h.Node().SetSidecar(side)
	nfs, from, to := freePort(t), freePort(t), freePort(t)
	putSettings(t, h, adapterRows("adapters.nfs", true, nfs))
	putSettings(t, h, adapterRows("adapters.smb", true, from))
	if err := h.Node().Start(t.Context()); err != nil {
		t.Fatalf("Start: %v", err)
	}

	side.cue.Store(true)
	rebuild(t, h, to)
	select {
	case <-side.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the rebuild synced no sidecar within 10 s")
	}
	stopped := make(chan error, 1)
	go func() { stopped <- h.Node().Stop(context.Background()) }()
	waitFor(t, s.waits, "adapters") // the deadline is set as the step starts
	h.Clock().Advance(90 * time.Second)
	if err := answered(t, stopped); err != nil {
		t.Errorf("Stop with the rebuild's Sync held: got %v, want nil", err)
	}
	for _, p := range []struct {
		name string
		port uint16
	}{{"NFS's", nfs}, {"SMB's old", from}, {"SMB's new", to}} {
		if listens(p.port) {
			t.Errorf("after Stop %s port %d takes a dial", p.name, p.port)
		}
	}
}

// A pass held past reconcile's bound, here in a sidecar's Sync after a live
// change, leaves the adapters open, rather than stopping them under it, and
// what they use; a later Stop, once the Sync returned, stops the rest (RFC
// 23 §2.2).
func TestAPassHeldPastItsBoundLeavesTheAdaptersOpen(t *testing.T) {
	var h *nodetest.Harness
	s := newSteps(t, &h)
	h = nodetest.New(t, nodetest.Watch(), nodetest.WithNew(node.NewStepping(s.stepped)))
	side := newHoldingSidecar()
	h.Node().SetSidecar(side)
	putSettings(t, h, adapterRows("adapters.smb", true, 0))
	if err := h.Node().Start(t.Context()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	end := sync.OnceFunc(func() { close(side.release) })
	t.Cleanup(end)

	side.cue.Store(true)
	putSettings(t, h, map[string]string{"adapters.smb.idle_timeout": `"16m"`})
	h.Node().Wake()
	side.held(t, "the live change")
	stopped := make(chan error, 1)
	go func() { stopped <- h.Node().Stop(context.Background()) }()
	waitFor(t, s.waits, "reconcile")
	h.Clock().Advance(30 * time.Second) // reconcile's bound
	err := answered(t, stopped)
	for _, want := range []string{"stop reconcile: not stopped within 30s", "stop adapters: left open", "stop filesystem: left open", "stop store: left open"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("Stop with a pass held in a Sync: got %v, want it to say %q", err, want)
		}
	}

	end()
	if err := h.Node().Stop(context.Background()); err != nil {
		t.Errorf("Stop once the Sync returned: got %v, want nil", err)
	}
}

// New refuses an adapters.listen entry that is not an IP address, or that
// overlaps one listed before it, as a repeat or beside its family's
// unspecified address, naming the key and the indexes, never the value, and
// closes the KV it was handed (RFC 13 §6, Appendix C).
func TestNewRefusesAnAdaptersListenItCannotBind(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		listen []string
		want   string
	}{
		{"not an address", []string{"192.0.2.1", "nas.example"}, "node: adapters.listen[1]: not an IP address"},
		{"a repeat", []string{"192.0.2.1", "192.0.2.1"}, "node: adapters.listen[1]: overlaps adapters.listen[0]"},
		{"a repeat, IPv4-mapped", []string{"192.0.2.1", "::ffff:192.0.2.1"}, "node: adapters.listen[1]: overlaps adapters.listen[0]"},
		{"beside 0.0.0.0", []string{"0.0.0.0", "192.0.2.1"}, "node: adapters.listen[1]: overlaps adapters.listen[0]"},
		{"beside ::", []string{"192.0.2.1", "2001:db8::1", "::"}, "node: adapters.listen[2]: overlaps adapters.listen[1]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			db, err := badgerkv.Open(badgerkv.Options{})
			if err != nil {
				t.Fatal(err)
			}
			b := listening("127.0.0.1:0", "127.0.0.1:0")
			b.Adapters.Listen = tc.listen
			_, err = node.New(node.Config{
				Bootstrap: b, KV: db, Clock: sim.NewTestClock(time.Unix(0, 0)), Metrics: metrics.New("test", "test"),
				Logger: slog.New(slog.NewTextHandler(t.Output(), nil)),
			})
			if err == nil || err.Error() != tc.want {
				t.Fatalf("New with adapters.listen %q: got %v, want %q", tc.listen, err, tc.want)
			}
			for _, v := range tc.listen {
				if strings.Contains(err.Error(), v) {
					t.Errorf("the refusal %q prints %q, which may come from the environment", err, v)
				}
			}
			if err := db.View(t.Context(), func(kv.Reader) error { return nil }); err == nil {
				t.Error("the KV after a refused New: a View succeeded, want it closed")
			}
		})
	}
}

// An unset adapters.listen binds every interface: 0.0.0.0, and :: beside it
// where a tcp6 socket opens on this host (RFC 13 Appendix C).
func TestAnUnsetAdaptersListenBindsEveryInterface(t *testing.T) {
	want := []netip.Addr{netip.IPv4Unspecified()}
	if l, err := net.Listen("tcp6", "[::]:0"); err == nil {
		_ = l.Close()
		want = append(want, netip.IPv6Unspecified())
	}
	var b built
	h := nodetest.New(t, nodetest.Watch(), nodetest.WithNew(func(cfg node.Config) (*node.Node, error) {
		cfg.Bootstrap.Adapters.Listen = nil
		return node.New(cfg)
	}))
	h.Node().OnAdapter(b.keep)
	putSettings(t, h, adapterRows("adapters.smb", true, 0))
	started(t, h)

	var got []netip.Addr
	for _, at := range b.last("smb").Addrs()[adapter.Socket{Service: "smb", Network: "tcp"}] {
		got = append(got, at.Addr())
	}
	slices.SortFunc(got, netip.Addr.Compare)
	if !slices.Equal(got, want) {
		t.Errorf("SMB with adapters.listen unset is bound on %v, want %v", got, want)
	}
}

// An adapter on the API's or the metrics listener's port is refused by RFC
// 13 §6's port rule before it is built, not by its bind: each refusal names
// the port as theirs.
func TestAnAdapterOnTheAPIsOrTheMetricsPortIsRefused(t *testing.T) {
	apiAddr, metAddr := freeAddr(t), freeAddr(t)
	h := nodetest.New(t, nodetest.Watch(), nodetest.WithNew(func(cfg node.Config) (*node.Node, error) {
		cfg.Bootstrap.API.Listen = []string{apiAddr}
		cfg.Bootstrap.Metrics.Listen = metAddr
		return node.New(cfg)
	}))
	putSettings(t, h, adapterRows("adapters.nfs", true, netip.MustParseAddrPort(apiAddr).Port()))
	putSettings(t, h, adapterRows("adapters.smb", true, netip.MustParseAddrPort(metAddr).Port()))
	started(t, h)

	refused := h.Node().Refused()
	var names []string
	for _, r := range refused {
		if strings.Contains(string(r.Error), "is the API's or the metrics listener's port") {
			names = append(names, string(r.Record.ID))
		}
	}
	slices.Sort(names)
	if !slices.Equal(names, []string{"nfs", "smb"}) {
		t.Errorf("refused with NFS on the API's port and SMB on the metrics listener's: %s, want both by the port rule", describe(refused))
	}
}

// lostListener is a real adapter with a fault on cue: while cue is set, its
// Health names adapter_listener_lost, as an adapter's does once a listener's
// Accept has kept failing for 60 s (RFC 20 §6.4).
type lostListener struct {
	adapter.Adapter
	cue *atomic.Bool
}

func (l lostListener) Health() adapter.Health {
	h := l.Adapter.Health()
	if l.cue.Load() {
		h.Conditions = append(h.Conditions, "adapter_listener_lost")
	}
	return h
}

// failingStop is a real adapter with a fault on cue: while cue is set, its
// Stop stops the adapter and then fails, as a drain that abandoned a request
// still running does.
type failingStop struct {
	adapter.Adapter
	cue *atomic.Bool
}

func (f failingStop) Stop(ctx context.Context) error {
	err := f.Adapter.Stop(ctx)
	if f.cue.Load() {
		return errors.Join(err, errors.New("the drain abandoned a request still running"))
	}
	return err
}

// failingSidecar serves both adapters with a fault on cue: while cue is set,
// its Sync fails, as a sidecar that cannot be brought to match; while it is
// clear, each Sync succeeds and says so on synced.
type failingSidecar struct {
	cue    atomic.Bool
	synced chan struct{}
}

func (*failingSidecar) Name() string       { return "failing" }
func (*failingSidecar) Adapters() []string { return []string{"nfs", "smb"} }

func (s *failingSidecar) Sync(context.Context, []adapter.Serving) error {
	if s.cue.Load() {
		return errors.New("the sidecar cannot be synced")
	}
	select {
	case s.synced <- struct{}{}:
	default:
	}
	return nil
}

// nodeID is the harness's node as a condition's subject names it.
func nodeID(h *nodetest.Harness) string {
	id := h.NodeID()
	return fmt.Sprintf("%x", id[:])
}

// healthNow is the conditions GET /api/v1/health answers on the node's API
// at api, read at each call.
func healthNow(t *testing.T, api string) []apiv1.Condition {
	t.Helper()
	var got apiv1.Health
	getJSON(t, api, "/api/v1/health", &got)
	return got.Conditions
}

// heldPort is a loopback port a listener the test holds is bound to, and
// that listener, closed when the test ends if the test has not closed it.
func heldPort(t *testing.T) (uint16, net.Listener) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	return uint16(l.Addr().(*net.TCPAddr).Port), l
}

// An adapter refused at configured, SMB on a port the test holds, raises
// adapter_refused on the node naming SMB, its cause the bind's error, and
// leaves the node ready; once the port is freed and SMB serves, the status
// written carries it no more (RFC 20 §3.7, RFC 25 §3.4, §3.6).
func TestAnAdapterRefusedAtConfiguredRaisesAdapterRefusedUntilItServes(t *testing.T) {
	h := nodetest.New(t, nodetest.Watch(), nodetest.WithNew(node.NewAuthenticating(admin)))
	turns := watchStatus(h)
	port, held := heldPort(t)
	putSettings(t, h, adapterRows("adapters.smb", true, port))
	started(t, h)

	refused := storedCondition{Name: "adapter_refused", Scope: "node", ID: nodeID(h), Subject: "smb"}
	if got := conditionsOf(t, awaitTurn(t, turns).s); !slices.Contains(got, refused) {
		t.Errorf("the status with SMB's port held carries %v, want %v", got, refused)
	}
	api, _ := h.Node().Addrs()
	if got := get(t, api, "/health/ready"); got != ready {
		t.Errorf("readiness with SMB refused: got %+v, want 200 ready", got)
	}
	bind := fmt.Sprintf("127.0.0.1:%d", port)
	if got := healthNow(t, api); !slices.ContainsFunc(got, func(c apiv1.Condition) bool {
		return c.Name == "adapter_refused" && c.Subject == "smb" && strings.Contains(c.Cause, bind)
	}) {
		t.Errorf("GET /api/v1/health with SMB's port held: %+v, want adapter_refused naming smb, its cause the bind of %s", got, bind)
	}

	_ = held.Close()
	moved := h.Node().Moved()
	h.Node().Wake()
	select {
	case <-moved:
	case <-time.After(10 * time.Second):
		t.Fatal("no reconcile pass within 10 s of the wake")
	}
	turnAt(t, h, turns, "without adapter_refused once SMB serves", func(tr statusTurn) bool {
		return !slices.Contains(conditionsOf(t, tr.s), refused)
	})
	if got := conditionsOf(t, readStatus(t, h)); slices.Contains(got, refused) {
		t.Errorf("the status written once SMB serves carries %v, want no %v", got, refused)
	}
}

// A refusal raises no adapter_refused while the adapter serves, SMB's port
// changed to one the test holds and its old port served again, nor once it
// is disabled, its Stop failing: the condition stands only for an enabled
// adapter nothing serves (RFC 20 §3.7, RFC 25 §3.9).
func TestARefusalRaisesNoAdapterRefusedWhileServingOrDisabled(t *testing.T) {
	h := nodetest.New(t, nodetest.Watch(), nodetest.WithNew(node.NewAuthenticating(admin)))
	var stopFails atomic.Bool
	h.Node().OnAdapter(func(_ string, a adapter.Adapter) adapter.Adapter { return failingStop{a, &stopFails} })
	port := freePort(t)
	putSettings(t, h, adapterRows("adapters.smb", true, port))
	started(t, h)
	api, _ := h.Node().Addrs()
	named := func(c apiv1.Condition) bool { return c.Name == "adapter_refused" }

	other, _ := heldPort(t)
	writeRows(t, h, adapterRows("adapters.smb", true, other))
	if got := h.Node().Refused(); len(got) != 1 || string(got[0].Record.ID) != "smb" || !listens(port) {
		t.Fatalf("SMB's port changed to a held one: refused %s, its old port %d taking a dial %t; want smb refused, serving on its old port", describe(got), port, listens(port))
	}
	if got := healthNow(t, api); slices.ContainsFunc(got, named) {
		t.Errorf("GET /api/v1/health with SMB refused while it serves: %+v, want no adapter_refused", got)
	}

	stopFails.Store(true)
	writeRows(t, h, adapterRows("adapters.smb", false, port))
	if got := h.Node().Refused(); len(got) != 1 || string(got[0].Record.ID) != "smb" || listens(port) {
		t.Fatalf("SMB disabled, its Stop failing: refused %s, its port %d taking a dial %t; want smb refused, stopped", describe(got), port, listens(port))
	}
	if got := healthNow(t, api); slices.ContainsFunc(got, named) {
		t.Errorf("GET /api/v1/health with SMB disabled, its Stop failing: %+v, want no adapter_refused", got)
	}
}

// A running adapter whose Health names adapter_listener_lost raises it on
// the node naming the adapter, and turns readiness not_ready, NFS as SMB;
// both are read at each evaluation, so once its Health no longer names it
// both clear (RFC 20 §3.7, RFC 25 §3.4, §3.6).
func TestALostListenerTurnsTheNodeNotReady(t *testing.T) {
	for _, protocol := range []string{"nfs", "smb"} {
		t.Run(protocol, func(t *testing.T) {
			h := nodetest.New(t, nodetest.Watch())
			turns := watchStatus(h)
			var cue atomic.Bool
			h.Node().OnAdapter(func(_ string, a adapter.Adapter) adapter.Adapter { return lostListener{a, &cue} })
			putSettings(t, h, adapterRows("adapters."+protocol, true, 0))
			started(t, h)
			api, _ := h.Node().Addrs()

			lost := storedCondition{Name: "adapter_listener_lost", Scope: "node", ID: nodeID(h), Subject: protocol}
			carries := func(tr statusTurn) bool { return slices.Contains(conditionsOf(t, tr.s), lost) }
			cue.Store(true)
			turnAt(t, h, turns, "carrying "+lost.Name, carries)
			if got := get(t, api, "/health/ready"); got != notReady {
				t.Errorf("readiness with %s's listener lost: got %+v, want 503 not_ready", protocol, got)
			}

			cue.Store(false)
			turnAt(t, h, turns, "without "+lost.Name, func(tr statusTurn) bool { return !carries(tr) })
			if got := get(t, api, "/health/ready"); got != ready {
				t.Errorf("readiness once %s's listener is back: got %+v, want 200 ready", protocol, got)
			}
		})
	}
}

// A sidecar whose Sync fails raises sidecar_failed on the node naming it,
// and nothing else: both adapters serve and the node stays ready. Once a
// retry of its Sync succeeds, the condition clears (RFC 20 §3.5, §3.7; RFC
// 25 §3.9).
func TestAFailingSidecarFailsOnlyItself(t *testing.T) {
	h := nodetest.New(t, nodetest.Watch(), nodetest.WithNew(node.NewAuthenticating(admin)))
	side := &failingSidecar{synced: make(chan struct{}, 1)}
	side.cue.Store(true)
	h.Node().SetSidecar(side)
	nfs, smb := freePort(t), freePort(t)
	putSettings(t, h, adapterRows("adapters.nfs", true, nfs))
	putSettings(t, h, adapterRows("adapters.smb", true, smb))
	started(t, h)
	api, _ := h.Node().Addrs()

	failed := apiv1.Condition{Name: "sidecar_failed", Scope: "node", ID: nodeID(h), Subject: "failing"}
	if got := healthNow(t, api); !slices.Equal(got, []apiv1.Condition{failed}) {
		t.Errorf("GET /api/v1/health with the sidecar failing: %+v, want only %+v", got, failed)
	}
	if !listens(nfs) || !listens(smb) {
		t.Errorf("with the sidecar failing NFS's port %d takes a dial: %t, SMB's %d: %t; want both serving", nfs, listens(nfs), smb, listens(smb))
	}
	if got := get(t, api, "/health/ready"); got != ready {
		t.Errorf("readiness with the sidecar failing: got %+v, want 200 ready", got)
	}

	side.cue.Store(false)
	select {
	case <-side.synced:
	case <-time.After(10 * time.Second):
		t.Fatal("no retry of the sidecar's Sync succeeded within 10 s")
	}
	wait(t, "no condition once a retry of the sidecar's Sync succeeded", func() bool { return len(healthNow(t, api)) == 0 })
}

// A port rebuild leaves the node ready while neither of SMB's adapters
// serves, the old one stopped with its Stop held and the new one not yet
// started: once started, only a lost listener turns the node not_ready (RFC
// 23 §3.4, RFC 25 §3.6).
func TestARebuildLeavesTheNodeReady(t *testing.T) {
	h := nodetest.New(t, nodetest.Watch())
	stoppedSMB, release := make(chan struct{}, 2), make(chan struct{})
	h.Node().OnAdapter(func(_ string, a adapter.Adapter) adapter.Adapter { return heldStop{a, stoppedSMB, release} })
	putSettings(t, h, adapterRows("adapters.smb", true, 0))
	started(t, h)
	end := sync.OnceFunc(func() { close(release) })
	t.Cleanup(end)

	rebuild(t, h, freePort(t))
	hears(t, stoppedSMB, "the rebuild")
	api, _ := h.Node().Addrs()
	if got := get(t, api, "/health/ready"); got != ready {
		t.Errorf("readiness while SMB is rebuilt: got %+v, want 200 ready", got)
	}
}

// adapterStates is each adapter of s as its protocol and state, in the
// status's order.
func adapterStates(s entity.NodeStatus) []string {
	var out []string
	for _, a := range s.Adapters {
		out = append(out, a.Protocol+" "+a.State.String())
	}
	return out
}

// statesAre is a status turn check: the adapters' states are want.
func statesAre(want ...string) func(statusTurn) bool {
	return func(tr statusTurn) bool { return slices.Equal(adapterStates(tr.s), want) }
}

// The node's status carries each adapter's state from its slot, a disabled
// one's too (RFC 23 §3.4, RFC 20 §3.1): with SMB serving and NFS disabled,
// NFS stopped and SMB serving; while SMB's disable drains it, SMB draining,
// naming no port; once that drain ends, both stopped; and NFS enabled on a
// port another socket holds, refused with nothing serving it, NFS configured.
func TestTheStatusCarriesEachAdaptersState(t *testing.T) {
	h := nodetest.New(t, nodetest.Watch())
	stopped, release := make(chan struct{}, 1), make(chan struct{})
	h.Node().OnAdapter(func(protocol string, a adapter.Adapter) adapter.Adapter {
		if protocol == "smb" {
			return heldStop{Adapter: a, stopped: stopped, release: release}
		}
		return a
	})
	ch := watchStatus(h)
	putSettings(t, h, adapterRows("adapters.smb", true, 0))
	started(t, h)
	t.Cleanup(func() { close(release) }) // before the node's Stop, which runs after it
	turnAt(t, h, ch, "SMB serving, NFS disabled", statesAre("nfs stopped", "smb serving"))

	putSettings(t, h, adapterRows("adapters.smb", false, 0))
	h.Node().Wake()
	hears(t, stopped, "SMB disabled")
	if tr := turnAt(t, h, ch, "SMB's drain held", statesAre("nfs stopped", "smb draining")); adapterOf(tr.s, "smb").Port != 0 {
		t.Errorf("SMB draining names port %d, want none, as it no longer accepts", adapterOf(tr.s, "smb").Port)
	}
	release <- struct{}{}
	caughtUp(t, h)
	turnAt(t, h, ch, "SMB's drain ended", statesAre("nfs stopped", "smb stopped"))

	held, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = held.Close() })
	putSettings(t, h, adapterRows("adapters.nfs", true, uint16(held.Addr().(*net.TCPAddr).Port)))
	h.Node().Wake()
	caughtUp(t, h)
	turnAt(t, h, ch, "NFS refused on a held port", statesAre("nfs configured", "smb stopped"))
}

// adapterOf is s's adapter of protocol, the zero one when s has none.
func adapterOf(s entity.NodeStatus, protocol string) entity.AdapterStatus {
	for _, a := range s.Adapters {
		if a.Protocol == protocol {
			return a
		}
	}
	return entity.AdapterStatus{}
}

// The node's status carries the settings generation each adapter runs (RFC
// 23 §3.4): a pass that applies moves it to the generation the pass read; a
// move to a port another socket holds, the API's, drains the old adapter,
// fails the new one's start and serves the last settings that served again,
// so it leaves the generation those run, and names the port the adapter
// started again bound, while the refusal names the newer generation (RFC 23
// §3.4).
func TestTheStatusCarriesTheGenerationEachAdapterRuns(t *testing.T) {
	h := nodetest.New(t, nodetest.Watch())
	var b built
	h.Node().OnAdapter(b.keep)
	ch := watchStatus(h)
	configure(t, h, storeA) // a settings generation above zero
	putSettings(t, h, adapterRows("adapters.smb", true, 0))
	started(t, h)
	servingAt := func(gen uint64) func(statusTurn) bool {
		return func(tr statusTurn) bool {
			a := adapterOf(tr.s, "smb")
			return a.State == entity.AdapterServing && a.Generation == gen
		}
	}
	turnAt(t, h, ch, "SMB serving after Start", servingAt(counters(t, h).Settings))

	configure(t, h, [16]byte{0: 's', 15: 3})
	h.Node().Wake()
	caughtUp(t, h)
	runs := counters(t, h).Settings
	turnAt(t, h, ch, "a pass at a newer settings generation", servingAt(runs))

	api, _ := h.Node().Addrs()
	putSettings(t, h, adapterRows("adapters.smb", true, netip.MustParseAddrPort(api).Port()))
	h.Node().Wake()
	caughtUp(t, h)
	refusedAt := counters(t, h).Settings
	tr := turnAt(t, h, ch, "SMB's move to the API's port refused, the last settings serving again", func(tr statusTurn) bool {
		return slices.ContainsFunc(tr.s.Refused, func(r entity.RefusedRecord) bool {
			return r.Record.Kind == entity.ResourceAdapter && string(r.Record.ID) == "smb" && r.Generation == refusedAt
		})
	})
	servedOn := b.last("smb").Addrs()[adapter.Socket{Service: "smb", Network: "tcp"}]
	if len(servedOn) != 1 {
		t.Fatalf("SMB started again is bound at %v, want one address", servedOn)
	}
	if got := adapterOf(tr.s, "smb"); got.State != entity.AdapterServing || got.Generation != runs || got.Port != servedOn[0].Port() {
		t.Errorf("SMB with its move to generation %d refused and its last settings serving again: got %+v, want serving at generation %d, the one those run, on port %d", refusedAt, got, runs, servedOn[0].Port())
	}
}

// The node's status names the port each serving adapter bound, the one its
// own listener reports, and the API reads it back (RFC 23 §3.4): SMB at port
// 0 names the port the system picked; moved to another port, it names that
// one; disabled, and NFS never enabled, they name none.
func TestTheStatusAndTheAPINameThePortEachAdapterBound(t *testing.T) {
	h := nodetest.New(t, nodetest.Watch(), nodetest.WithNew(node.NewAuthenticating(admin)))
	var b built
	h.Node().OnAdapter(b.keep)
	ch := watchStatus(h)
	putSettings(t, h, adapterRows("adapters.smb", true, 0))
	started(t, h)
	api, _ := h.Node().Addrs()
	bound := func() uint16 {
		at := b.last("smb").Addrs()[adapter.Socket{Service: "smb", Network: "tcp"}]
		if len(at) == 0 {
			t.Fatal("SMB's adapter is bound nowhere")
		}
		return at[0].Port()
	}
	// portsAre checks that the status turn tr and the API name port for SMB
	// and none for NFS.
	portsAre := func(what string, tr statusTurn, port uint16) {
		t.Helper()
		if got := adapterOf(tr.s, "smb").Port; got != port {
			t.Errorf("%s: the status names SMB's port %d, want %d", what, got, port)
		}
		if got := adapterOf(tr.s, "nfs").Port; got != 0 {
			t.Errorf("%s: the status names NFS's port %d, want none, NFS disabled", what, got)
		}
		var got apiv1.Adapter
		getJSON(t, api, "/api/v1/adapters/smb", &got)
		if len(got.Status.Nodes) != 1 || got.Status.Nodes[0].Port != port {
			t.Errorf("%s: the API reads SMB's nodes %+v, want one naming port %d", what, got.Status.Nodes, port)
		}
	}

	serving := func(port uint16) func(statusTurn) bool {
		return func(tr statusTurn) bool {
			a := adapterOf(tr.s, "smb")
			return tr.wrote && a.State == entity.AdapterServing && a.Port == port
		}
	}
	picked := bound()
	if picked == 0 {
		t.Fatal("SMB at port 0 bound port 0, want the port the system picked")
	}
	portsAre("SMB serving at port 0", turnAt(t, h, ch, "SMB serving at the port it picked", serving(picked)), picked)

	moved := freePort(t)
	putSettings(t, h, adapterRows("adapters.smb", true, moved))
	h.Node().Wake()
	caughtUp(t, h)
	if got := bound(); got != moved {
		t.Fatalf("SMB moved to port %d bound %d", moved, got)
	}
	portsAre("SMB moved", turnAt(t, h, ch, "SMB serving at the port it moved to", serving(moved)), moved)

	putSettings(t, h, adapterRows("adapters.smb", false, moved))
	h.Node().Wake()
	caughtUp(t, h)
	portsAre("SMB disabled", turnAt(t, h, ch, "SMB stopped", func(tr statusTurn) bool {
		return tr.wrote && adapterOf(tr.s, "smb").State == entity.AdapterStopped
	}), 0)
}

// A restarted node reads ready only once the store holds this start's
// status (RFC 23 §2.2 step 10, §3.4): with the new start's first status
// write held, Start waits on it and readiness answers starting, though SMB,
// at port 0, already serves on a new port; once the write commits, Start
// returns, the node is ready, and the API names the port this start bound,
// not the last start's, which the test holds so no start can bind it again.
func TestARestartedNodeReadsReadyOnlyOnceItsStatusIsThisStarts(t *testing.T) {
	var f *kvtest.FaultKV
	h := nodetest.New(t, nodetest.Watch(), nodetest.WithNew(func(cfg node.Config) (*node.Node, error) {
		f = kvtest.NewFaultKV(cfg.KV)
		cfg.KV = f
		return node.NewAuthenticating(admin)(cfg)
	}))
	var b built
	// The rows stay in the store across the restart.
	serve := func() { h.Node().OnAdapter(b.keep) }
	bound := func() uint16 {
		t.Helper()
		at := b.last("smb").Addrs()[adapter.Socket{Service: "smb", Network: "tcp"}]
		if len(at) == 0 {
			t.Fatal("SMB's adapter is bound nowhere")
		}
		return at[0].Port()
	}
	smbPort := func(api string) uint16 {
		t.Helper()
		var got apiv1.Adapter
		getJSON(t, api, "/api/v1/adapters/smb", &got)
		if len(got.Status.Nodes) != 1 {
			t.Fatalf("the API reads SMB's nodes %+v, want one", got.Status.Nodes)
		}
		return got.Status.Nodes[0].Port
	}

	serve()
	putSettings(t, h, adapterRows("adapters.smb", true, 0))
	started(t, h)
	api, _ := h.Node().Addrs()
	last := bound()
	if got := smbPort(api); got != last {
		t.Errorf("first start: the API names SMB's port %d, want %d, the one it bound", got, last)
	}

	h.Restart(t)
	held, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", last))
	if err != nil {
		t.Fatalf("hold the last start's port %d: %v", last, err)
	}
	defer func() { _ = held.Close() }()
	serve()
	write := sim.NewTestClock(time.Unix(0, 0))
	setFault(t, f, write, sim.Rule{Op: kvtest.OpSet, Key: statusKey(h), Count: 1, Action: sim.FaultAction{Delay: time.Hour}})
	defer write.Advance(time.Hour) // a failed test's Stop finds no write held
	done := make(chan error, 1)
	// The first start's cleanup stops h.Node(), by then this node.
	go func() { done <- h.Node().Start(t.Context()) }()
	deadline := time.Now().Add(20 * time.Second)
	for write.Pending() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the restart's first status write did not reach the store within 20 s")
		}
		<-time.After(time.Millisecond)
	}
	api, _ = h.Node().Addrs()
	if got := bound(); got == last || got == 0 {
		t.Fatalf("SMB at port 0 after the restart bound %d, want a port other than the last start's %d", got, last)
	}
	// The bounded wait is the assertion: a Start that does not wait on its
	// first status write returns as soon as its loops start.
	select {
	case err := <-done:
		t.Fatalf("Start returned (%v) while its first status write was held, want it to wait on the write", err)
	case <-time.After(200 * time.Millisecond):
	}
	if got := get(t, api, "/health/ready"); got != starting {
		t.Errorf("readiness while the restart's first status write is held: got %+v, want 503 starting", got)
	}

	write.Advance(time.Hour)
	if err := <-done; err != nil {
		t.Fatalf("Start once its first status write committed: %v", err)
	}
	waitReady(t, h)
	if got := get(t, api, "/health/ready"); got != ready {
		t.Fatalf("readiness once Start returned: got %+v, want 200 ready", got)
	}
	if got, want := smbPort(api), bound(); got != want {
		t.Errorf("the restarted node, ready: the API names SMB's port %d, want %d, the one this start bound, not the last start's %d", got, want, last)
	}
}

// The rows on the settings table run the adapters, and only them: the enabled
// row set starts SMB serving, one set false stops it, and one set again has
// it serving once more (RFC 20 section 3.1, RFC 23 section 2.3).
func TestEnableDisableByRows(t *testing.T) {
	h := nodetest.New(t, nodetest.Watch())
	port := freePort(t)
	putSettings(t, h, adapterRows("adapters.smb", true, port))
	started(t, h)

	if !listens(port) {
		t.Fatalf("the enabled row set: SMB's port %d takes no dial, want it serving", port)
	}

	writeRows(t, h, adapterRows("adapters.smb", false, port))

	if listens(port) {
		t.Errorf(
			"the enabled row set false: SMB's port %d still takes a dial, want it stopped",
			port,
		)
	}

	writeRows(t, h, adapterRows("adapters.smb", true, port))

	if !listens(port) {
		t.Errorf(
			"the enabled row set again: SMB's port %d takes no dial, want a new adapter serving",
			port,
		)
	}
}

// The port row is a restart-class change read from the walk at every pass:
// SMB moves to the port the row names, its old port refusing, while an NFS
// connection opened before keeps being answered, one adapter alone changing
// (RFC 23 section 3.4).
func TestPortRowMovesAdapter(t *testing.T) {
	h := nodetest.New(t, nodetest.Watch())
	nfs, from, to := freePort(t), freePort(t), freePort(t)
	putSettings(t, h,
		allRows(adapterRows("adapters.nfs", true, nfs), adapterRows("adapters.smb", true, from)))
	started(t, h)
	client := dialled(t, nfs)
	ch := watchStatus(h)

	putSettings(t, h, adapterRows("adapters.smb", true, to))
	h.Node().Wake()
	caughtUp(t, h)

	gen := counters(t, h).Settings
	tr := turnAt(t, h, ch, "the status holding the port row's generation",
		func(tr statusTurn) bool { return tr.s.Settings == gen })

	if len(tr.s.RestartPending) != 0 {
		t.Errorf("restart pending once SMB moved: %d records, want none, its slot rebuilt it",
			len(tr.s.RestartPending))
	}

	if !listens(to) {
		t.Errorf("the port row: SMB's new port %d takes no dial, want SMB serving there", to)
	}

	if listens(from) {
		t.Errorf("after the move SMB's old port %d takes a dial, want it refusing", from)
	}

	if err := node.Negotiate(dialled(t, to), 1); err != nil {
		t.Errorf("a NEGOTIATE on the port the row names: %v", err)
	}

	if _, err := node.Null(client, 1, 3); err != nil {
		t.Errorf("an NFSv3 NULL on the connection opened before the move: %v", err)
	}
}

// The port row moved onto a port a listener holds is refused, named on SMB's
// record, and SMB keeps serving on the port it served on (RFC 23 section 2.3,
// RFC 13 section 6).
func TestHeldPortRowRefused(t *testing.T) {
	h := nodetest.New(t, nodetest.Watch())
	port := freePort(t)
	held, _ := heldPort(t)
	putSettings(t, h, adapterRows("adapters.smb", true, port))
	started(t, h)

	writeRows(t, h, adapterRows("adapters.smb", true, held))

	refused := h.Node().Refused()

	want := entity.ResourceRef{Kind: entity.ResourceAdapter, ID: []byte("smb")}
	if len(refused) != 1 || refused[0].Record.Kind != want.Kind ||
		!bytes.Equal(refused[0].Record.ID, want.ID) {
		t.Fatalf(
			"the port row onto a held port: %s, want SMB's adapter record refused",
			describe(refused),
		)
	}

	if !listens(port) {
		t.Errorf("after the refusal SMB's port %d takes no dial, want it serving on the old port",
			port)
	}
}

// RFC 5531's number the NFS NULL calls read as PROG_MISMATCH.
const progMismatch = 2

// The versions row is live, read at every pass and handed the running adapter
// by Reconfigure: a connection accepted after its Max was lowered is refused
// the version it asks, PROG_MISMATCH naming the range served, while one
// accepted before keeps the versions it had (RFC 20 section 3.6).
func TestVersionsRowLive(t *testing.T) {
	h := nodetest.New(t, nodetest.Watch())
	port := freePort(t)
	putSettings(t, h, adapterRows("adapters.nfs", true, port))
	started(t, h)
	before := dialled(t, port)

	if _, err := node.Null(before, 1, 3); err != nil {
		t.Fatalf("an NFSv3 NULL before the row: %v", err)
	}

	writeRows(t, h, map[string]string{"adapters.nfs.versions": `{"min":"3","max":"3"}`})

	got, err := node.Null(dialled(t, port), 2, 4)
	if err != nil || !slices.Equal(got, []uint32{progMismatch, 3, 3}) {
		t.Errorf("an NFSv4 NULL on a connection accepted after: %v, %v; want PROG_MISMATCH",
			got, err)
	}

	got, err = node.Null(before, 3, 4)
	if err != nil || len(got) == 0 || got[0] == progMismatch {
		t.Errorf(
			"an NFSv4 NULL on the connection accepted before: %v, %v; want answered, not refused",
			got,
			err,
		)
	}
}

// The impl_id row is live, with no restart: EXCHANGE_ID on a connection
// accepted after it was written answers the members it names and the defaults
// of those it omits, while a connection accepted before keeps the id it had
// (RFC 20 section 3.6, RFC 21 section 3.3).
func TestImplIDRowLive(t *testing.T) {
	h := nodetest.New(t, nodetest.Watch())
	port := freePort(t)
	putSettings(t, h, adapterRows("adapters.nfs", true, port))
	started(t, h)

	dial := func() *nfsclient.Client {
		t.Helper()

		addr := netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), port)

		c, err := nfsclient.Dial(t.Context(), addr)
		if err != nil {
			t.Fatalf("dial the node's NFS port: %v", err)
		}

		t.Cleanup(func() {
			_ = c.Close()
		})

		return c
	}

	implID := func(name string, seconds uint64) []byte {
		var w nfswire.Writer
		w.Uint32(1) // one entry
		w.String("dittofs.io")
		w.String(name)
		w.Uint64(seconds)
		w.Uint32(0)

		return w.Bytes()
	}

	answers := func(c *nfsclient.Client, what string, want []byte) {
		t.Helper()

		call := v4Call(1, rootSys, exchangeID4("impl-id", sp4None))

		body := replyOf(t, sendRPC(t, c, call), what)
		if st, _ := result4(t, body, what); st != nfsOK {
			t.Fatalf("%s: status %d, want NFS4_OK", what, st)
		}

		if !bytes.HasSuffix(body, want) {
			t.Errorf("%s: the reply is %x, want it to end with %x", what, body, want)
		}
	}

	fixed := implID("DittoFS", 0)
	before := dial()
	answers(before, "EXCHANGE_ID before the row", fixed)

	writeRows(t, h, map[string]string{
		"adapters.nfs.impl_id": `{"name":"Filer 9","date":{"seconds":1700000000}}`,
	})

	answers(dial(), "EXCHANGE_ID on a connection accepted after", implID("Filer 9", 1700000000))
	answers(before, "EXCHANGE_ID on the connection accepted before", fixed)
}

// namesOnly fails the test unless refused names the records want, each once,
// and no other.
func namesOnly(
	t *testing.T,
	what string,
	refused []entity.RefusedRecord,
	want ...entity.ResourceRef,
) {
	t.Helper()

	got := make([]entity.ResourceRef, len(refused))
	for i, r := range refused {
		got[i] = r.Record
	}

	ok := len(got) == len(want)
	for _, ref := range want {
		ok = ok && hasRef(got, ref)
	}

	if !ok {
		t.Fatalf("%s: %s, want the records %v and no other", what, describe(refused), want)
	}
}

// A row the section's own shape refuses keeps the adapter serving on its last
// good settings: nothing is handed the defaults in the refused value's place,
// the walk's refusal is reported on the setting's record, and, retried by no
// pass on its own, it waits for the settings generation to move (RFC 13
// section 6, RFC 23 section 2.3).
func TestRefusedSectionKeepsRunning(t *testing.T) {
	h := nodetest.New(t, nodetest.Watch())

	var applies atomic.Int64

	h.Node().OnApply(func(metadata.Counters) { applies.Add(1) })

	armed := armWaits(h)

	port := freePort(t)

	putSettings(t, h, adapterRows("adapters.smb", true, port))
	started(t, h)
	client := dialled(t, port)

	writeRows(t, h, map[string]string{"adapters.smb.drain_timeout": `"1s"`})

	refused := h.Node().Refused()
	installation := entity.SettingScope{Kind: entity.ScopeInstallation}

	namesOnly(t, "a drain_timeout row the section refuses", refused,
		entity.SettingRef(installation, "adapters.smb.drain_timeout"),
		entity.SettingRef(installation, "adapters.smb.enabled"),
		entity.SettingRef(installation, "adapters.smb.port"))

	if err := node.Negotiate(client, 1); err != nil {
		t.Errorf("a NEGOTIATE once the row is refused: %v, want SMB still serving", err)
	}

	refusedAt, settled := refused[0].Generation, applies.Load()

	for range 3 {
		walkTurn(t, h, armed)
	}

	if got := applies.Load(); got != settled {
		t.Errorf("%d applies once the row stood refused, want %d, none: it is not retried",
			got, settled)
	}

	refused = h.Node().Refused()
	if len(refused) != 3 || refused[0].Generation != refusedAt {
		t.Errorf(
			"after the clock advanced: %s, want the three refusals at generation %d, unchanged",
			describe(refused), refusedAt)
	}
}

// A row the node's own record writes and its shape refuses is reported on
// that record, at the node's scope, beside the installation's rows of the
// section the node's value is read over, as the walk names every row of a
// value it refuses, and the adapter keeps serving on its last good settings
// (RFC 23 section 2.4, RFC 13 section 6).
func TestARefusedNodeRowIsReportedOnTheNodeRecord(t *testing.T) {
	h := nodetest.New(t, nodetest.Watch())
	port := freePort(t)
	putSettings(t, h, adapterRows("adapters.smb", true, port))
	started(t, h)
	client := dialled(t, port)

	writeNodeRows(t, h, map[string]string{"adapters.smb.enabled": `not json`})

	installation := entity.SettingScope{Kind: entity.ScopeInstallation}
	namesOnly(t, "a row the node wrote and the walk refused", h.Node().Refused(),
		entity.SettingRef(
			entity.SettingScope{Kind: entity.ScopeNode, ID: h.NodeID()}, "adapters.smb.enabled"),
		entity.SettingRef(installation, "adapters.smb.enabled"),
		entity.SettingRef(installation, "adapters.smb.port"))

	if err := node.Negotiate(client, 1); err != nil {
		t.Errorf("a NEGOTIATE once the node's row is refused: %v, want SMB still serving", err)
	}
}

// With no row of theirs, neither adapter is built or listens:
// the node's own API is all a node with no enabled adapter serves (RFC 20
// section 3.6, RFC 23 section 2.2).
func TestAdaptersOffByDefault(t *testing.T) {
	var b built

	newRecording := func(cfg node.Config) (*node.Node, error) {
		n, err := node.New(cfg)
		if err == nil {
			n.OnAdapter(b.keep)
		}

		return n, err
	}
	h := nodetest.New(t, nodetest.Watch(), nodetest.WithNew(newRecording))
	ch := watchStatus(h)
	started(t, h)
	api, _ := h.Node().Addrs()

	if got := get(t, api, "/health/ready"); got != ready {
		t.Errorf("readiness with no adapter enabled: got %+v, want ready", got)
	}

	builtAdapters := map[string]adapter.Adapter{"nfs": b.last("nfs"), "smb": b.last("smb")}

	for protocol, a := range builtAdapters {
		if a != nil {
			t.Errorf("the %s adapter was built with no row of its section, want none", protocol)
		}
	}

	if got := h.Node().Refused(); len(got) != 0 {
		t.Errorf("with no adapter enabled: %s, want no refusal", describe(got))
	}

	turnAt(t, h, ch, "written with no adapter enabled, both stopped",
		func(tr statusTurn) bool { return tr.wrote && statesAre("nfs stopped", "smb stopped")(tr) })
}

// connected dials from local, its NEGOTIATE answered, and holds the
// connection open for the node to count, closed when the test ends.
func connected(t *testing.T, id uint64, local, target string, port uint16) net.Conn {
	t.Helper()
	c := dialFrom(t, local, target, port)

	if err := node.Negotiate(c, id); err != nil {
		t.Errorf("a NEGOTIATE from %s under message ID %d: %v", local, id, err)
	}

	return c
}

// connection_limit above the node's bound fails the node's start, the first
// apply naming the key and the bound (RFC 13 section 6, RFC 24 section 4.4).
func TestLimitAboveBoundAtStart(t *testing.T) {
	h := nodetest.New(t, nodetest.Watch())
	putNodeSettings(t, h, map[string]string{"connection_limit": "4097"})
	err := h.Node().Start(t.Context())
	t.Cleanup(func() { h.Stop(t) })

	if err == nil || !strings.Contains(err.Error(), "connection_limit") ||
		!strings.Contains(err.Error(), "4096") {
		t.Fatalf("Start with connection_limit 4,097: %v, want the key and the bound named", err)
	}
}

// connection_limit written beneath the check with a value the shape refuses,
// as a record that predates the rule: the start is not failed, the row is
// reported refused on the node's exact record and the status carries it, no
// enabled adapter serves, under the derived limit or any other, and the
// adapters' rows are refused with it, so none reads applied (RFC 23 section
// 2.4). A repair above the node's bound is refused and still serves none.
// Deleting the row applies the default and serves them, and a value written
// then is the limit in force (RFC 13 section 6).
func TestLimitShapeRefusedAtStartServesNoAdapter(t *testing.T) {
	h := nodetest.New(t, nodetest.Watch())
	nfsPort, smbPort := freePort(t), freePort(t)
	rows := allRows(
		adapterRows("adapters.nfs", true, nfsPort),
		adapterRows("adapters.smb", true, smbPort))
	putSettings(t, h, rows)
	putNodeSettings(t, h, map[string]string{"connection_limit": "0"})
	ch := watchStatus(h)
	started(t, h)

	ofNode := entity.SettingRef(
		entity.SettingScope{Kind: entity.ScopeNode, ID: h.NodeID()}, "connection_limit")

	want := []entity.ResourceRef{ofNode}
	for key := range rows {
		want = append(want, entity.SettingRef(installationScope, key))
	}

	namesOnly(t, "a connection_limit row the shape refuses", h.Node().Refused(), want...)

	turnAt(t, h, ch, "carrying the refused row, both adapters stopped", func(tr statusTurn) bool {
		return tr.wrote && statesAre("nfs stopped", "smb stopped")(tr) &&
			slices.ContainsFunc(tr.s.Refused, func(r entity.RefusedRecord) bool {
				return r.Record.Kind == ofNode.Kind && bytes.Equal(r.Record.ID, ofNode.ID)
			})
	})

	unserved := func(what string) {
		t.Helper()

		for protocol, port := range map[string]uint16{"nfs": nfsPort, "smb": smbPort} {
			if listens(port) {
				t.Errorf("%s: %s listens on port %d, want no adapter served",
					what, protocol, port)
			}
		}
	}

	unserved("with the connection_limit row refused at start")

	writeNodeRows(t, h, map[string]string{"connection_limit": "4097"})
	namesOnly(t, "a repair above the node's bound", h.Node().Refused(), want...)
	unserved("after a repair above the node's bound")

	deleteNodeSetting(t, h, "connection_limit")

	if got := h.Node().Refused(); len(got) != 0 {
		t.Errorf("after the row is deleted: %s, want no refusal", describe(got))
	}

	// The connection stays open: it is the one the address may hold at 2.
	if err := node.Negotiate(dialled(t, smbPort), 1); err != nil {
		t.Errorf("a NEGOTIATE under the default: %v, want SMB serving", err)
	}

	if !listens(nfsPort) {
		t.Errorf("under the default: nothing listens on NFS's port %d, want it serving", nfsPort)
	}

	writeNodeRows(t, h, map[string]string{"connection_limit": "2"})

	if err := node.Negotiate(dialled(t, smbPort), 2); err == nil {
		t.Error("a second connection from one address answered at the limit 2, want it closed")
	}
}

// deleteNodeSetting deletes the node's own row key beneath the table's
// check, and has the node apply the settings generation it moved.
func deleteNodeSetting(t *testing.T, h *nodetest.Harness, key string) {
	t.Helper()

	scope := entity.SettingScope{Kind: entity.ScopeNode, ID: h.NodeID()}

	err := h.Store().ControlPlane().
		Write(t.Context(), entity.WriteMeta{}, func(tx entity.ControlPlaneTx) error {
			row, _, err := tx.Setting(scope, key)
			if err != nil {
				return err
			}

			return tx.DeleteSetting(scope, key, row.Generation)
		})
	if err != nil {
		t.Fatalf("delete the node's %s: %v", key, err)
	}

	if err := h.Node().Applied(t.Context()); err != nil {
		t.Fatalf("Applied: %v", err)
	}
}

// dialled is an open connection to port on loopback, closed when the test
// ends.
func dialled(t *testing.T, port uint16) net.Conn {
	t.Helper()

	c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 5*time.Second)
	if err != nil {
		t.Fatalf("dial port %d: %v", port, err)
	}

	t.Cleanup(func() { _ = c.Close() })

	return c
}
