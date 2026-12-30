package pool_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/remote/memory"
	"github.com/cubbit/dittofs/pkg/syncer"
	"github.com/cubbit/dittofs/pkg/syncer/pool"
)

// outageIntervals is how long the logging row keeps its store unhealthy.
const outageIntervals = 10

// newLoggedRig is newProbeRig with the syncer's lines written to w as JSON,
// at info and above, without the time, so two runs compare byte for byte.
func newLoggedRig(t *testing.T, w *bytes.Buffer) *probeRig {
	t.Helper()
	e := newCodec(t, envMax, remote.ChecksumNone)
	startEnv(t, e, 1, 1, slog.New(slog.NewJSONHandler(w, &slog.HandlerOptions{
		ReplaceAttr: func(groups []string, a slog.Attr) slog.Attr {
			if len(groups) == 0 && a.Key == slog.TimeKey {
				return slog.Attr{}
			}
			return a
		},
	})))
	return &probeRig{env: e, log: &probeLog{clock: e.clock}}
}

// outageRun is what one logged outage left: when the direction turned and
// healed, and Stats' upload half of the store at four points of it.
type outageRun struct {
	turned, healed       time.Duration
	atTurn, atEnd        syncer.StoreStats
	atHeal, afterHealing syncer.StoreStats
}

// runOutages runs one outage per entry of calls on put of one zero-key
// store, and returns the lines the syncer wrote and each outage's figures.
// Before the first outage one upload fails one try, a counted transfer
// error the first outage's line carries. Each outage fails the store's put
// probes until the direction turns, keeps it unhealthy for outageIntervals
// intervals while refusing that entry's uploads, spread evenly, then lets the
// probes pass until it is re-admitted. Each refused call's error must name
// the store and its unhealthy direction.
//
// Every probe starts on a whole second and the row polls every pollStep, so
// the turn and the re-admission it reads are the instants they happened.
func runOutages(t *testing.T, calls ...int) ([]byte, []outageRun) {
	var lines []byte
	var runs []outageRun
	synctest.Test(t, func(t *testing.T) {
		var buf bytes.Buffer
		r := newLoggedRig(t, &buf)
		a := r.join(t, "a", "a", syncer.ProbeKey{}, nil)
		p := blockOf(a.suite(t), 1, 1, 100)
		a.w.Inject(memory.Rule{Op: "put", Count: 1}, memory.Fail(remote.ErrTransient))
		if err := a.f.Upload(t.Context(), p.Name, 1, p.Attempt); err != nil {
			t.Fatalf("Upload retried past one failed try = %v, want nil", err)
		}
		if r.clock.Elapsed() >= time.Second {
			t.Fatalf("the retried upload ended at %v, want under 1s, so the row can return to the polls' grid", r.clock.Elapsed())
		}
		r.sleepTo(time.Second) // back on the polls' grid, which the retry's wait left
		for _, n := range calls {
			var run outageRun
			undo := failHealth(a, remote.DirPut, remote.ErrTransient)
			run.turned = r.turnedAt(t, a, remote.DirPut, r.clock.Elapsed()+3*interval)
			run.atTurn = storeStats(t, r.s, a.id, pool.UploadHalf)

			end := run.turned + outageIntervals*interval
			for k := range n {
				r.sleepTo(run.turned + time.Duration(k)*(end-run.turned)/time.Duration(n))
				err := a.f.Upload(t.Context(), p.Name, 1, p.Attempt)
				if err == nil || !strings.Contains(err.Error(), `store "a" is put-unhealthy`) {
					t.Fatalf("refused Upload %d = %v, want an error naming store \"a\" put-unhealthy", k, err)
				}
			}
			r.sleepTo(end)
			run.atEnd = storeStats(t, r.s, a.id, pool.UploadHalf)

			undo()
			run.healed = r.healedAt(t, a, remote.DirPut, end+pool.ReadmitCap)
			run.atHeal = storeStats(t, r.s, a.id, pool.UploadHalf)
			r.sleepTo(run.healed + interval)
			run.afterHealing = storeStats(t, r.s, a.id, pool.UploadHalf)
			runs = append(runs, run)
		}
		lines = bytes.Clone(buf.Bytes())
	})
	return lines, runs
}

// decodeLines decodes each JSON line of b.
func decodeLines(t *testing.T, b []byte) []map[string]any {
	t.Helper()
	var out []map[string]any
	dec := json.NewDecoder(bytes.NewReader(b))
	for {
		var m map[string]any
		if err := dec.Decode(&m); err != nil {
			if errors.Is(err, io.EOF) {
				return out
			}
			t.Fatalf("decode log line: %v in %q", err, b)
		}
		out = append(out, m)
	}
}

// checkKeys fails t unless line holds exactly want's keys with want's values.
func checkKeys(t *testing.T, which string, line, want map[string]any) {
	t.Helper()
	if len(line) != len(want) {
		t.Errorf("%s line has keys %v, want exactly %v", which, line, want)
	}
	for k, v := range want {
		if got, ok := line[k]; !ok || got != v {
			t.Errorf("%s line %s = %v (present %t), want %v", which, k, got, ok, v)
		}
	}
}

// "§2.8 logging": an outage kept for ten intervals under a thousand refused
// calls writes one error line when put turns unhealthy and one info line when
// it turns healthy, each with the keys RFC 3 §2.8's lines carry, and nothing
// else at info or above; ten and ten thousand refused calls write the same
// bytes but the count (RFC 3 §2.8, S16). Stats shows the outage at both its ends: Healthy false
// and Unhealthy growing while it lasts, Transitions up by two over it, and
// Unhealthy holding still once it ends (RFC 3 §2.12).
func TestOutageLogsTwoLinesAndShowsInStats(t *testing.T) {
	prof.Watch(t, prof.Options{})
	out, runs := runOutages(t, 1000)
	run := runs[0]

	lines := decodeLines(t, out)
	if len(lines) != 2 {
		t.Fatalf("an outage under 1000 refused calls wrote %d lines, want 2:\n%s", len(lines), out)
	}
	for _, k := range []string{"probe_error", "transfer_error"} {
		if got, _ := lines[0][k].(string); !strings.Contains(got, remote.ErrTransient.Error()) {
			t.Errorf("error line %s = %q, want the failed call's error, containing %q", k, got, remote.ErrTransient.Error())
		}
		delete(lines[0], k)
	}
	checkKeys(t, "error", lines[0], map[string]any{
		"level": "ERROR", "msg": "store unhealthy", "store": "a", "direction": "put", "backoff": float64(backoff1),
	})
	checkKeys(t, "info", lines[1], map[string]any{
		"level": "INFO", "msg": "store healthy", "store": "a", "direction": "put",
		"unhealthy_for": float64(run.healed - run.turned), "refused": float64(1000),
	})

	if run.atTurn.Healthy || run.atTurn.Transitions != 1 || run.atTurn.Unhealthy != 0 {
		t.Errorf("Stats at the turn: Healthy %t, Transitions %d, Unhealthy %v; want false, 1, 0", run.atTurn.Healthy, run.atTurn.Transitions, run.atTurn.Unhealthy)
	}
	if want := outageIntervals * interval; run.atEnd.Healthy || run.atEnd.Transitions != 1 || run.atEnd.Unhealthy != want {
		t.Errorf("Stats %d intervals into the outage: Healthy %t, Transitions %d, Unhealthy %v; want false, 1, %v", outageIntervals, run.atEnd.Healthy, run.atEnd.Transitions, run.atEnd.Unhealthy, want)
	}
	want := run.healed - run.turned
	for _, c := range []struct {
		when string
		ss   syncer.StoreStats
	}{{"at the re-admission", run.atHeal}, {"an interval after it", run.afterHealing}} {
		if !c.ss.Healthy || c.ss.Transitions != 2 || c.ss.Unhealthy != want {
			t.Errorf("Stats %s: Healthy %t, Transitions %d, Unhealthy %v; want true, 2, %v", c.when, c.ss.Healthy, c.ss.Transitions, c.ss.Unhealthy, want)
		}
	}
	if run.afterHealing.Refused.Unhealthy != 1000 {
		t.Errorf("Refused.Unhealthy = %d, want 1000, one per refused call", run.afterHealing.Refused.Unhealthy)
	}

	refused := regexp.MustCompile(`"refused":\d+`)
	few, _ := runOutages(t, 10)
	many, _ := runOutages(t, 10000)
	if !bytes.Contains(few, []byte(`"refused":10}`)) || !bytes.Contains(many, []byte(`"refused":10000}`)) {
		t.Fatalf("the info lines do not carry their counts, 10 and 10000:\n%s\n%s", few, many)
	}
	if a, b := refused.ReplaceAll(few, nil), refused.ReplaceAll(many, nil); !bytes.Equal(a, b) {
		t.Errorf("an outage under 10 and under 10000 refused calls wrote different lines besides the count:\n%s\n%s", few, many)
	}
}

// A second outage's error line carries no transfer error from before the
// re-admission, its info line counts the calls refused in it alone, and
// Stats adds its time and transitions to the first's, during it and after it
// (RFC 3 §2.8, §2.12).
func TestSecondOutageLogsOnlyItsOwnRefusals(t *testing.T) {
	prof.Watch(t, prof.Options{})
	out, runs := runOutages(t, 3, 5)

	lines := decodeLines(t, out)
	if len(lines) != 4 {
		t.Fatalf("two outages wrote %d lines, want 4:\n%s", len(lines), out)
	}
	for k, want := range []float64{3, 5} {
		if lines[2*k]["level"] != "ERROR" || lines[2*k+1]["level"] != "INFO" {
			t.Errorf("outage %d's lines at %v then %v, want ERROR then INFO", k+1, lines[2*k]["level"], lines[2*k+1]["level"])
		}
		if got := lines[2*k+1]["refused"]; got != want {
			t.Errorf("outage %d's info line refused = %v, want %v, the calls refused in it", k+1, got, want)
		}
	}
	if got, ok := lines[2]["transfer_error"]; !ok || got != nil {
		t.Errorf("second outage's transfer_error = %v (present %t), want null: the only transfer error came before the first re-admission", got, ok)
	}
	first := runs[0].healed - runs[0].turned
	if mid := runs[1].atEnd; mid.Healthy || mid.Transitions != 3 || mid.Unhealthy != first+outageIntervals*interval {
		t.Errorf("Stats %d intervals into the second outage: Healthy %t, Transitions %d, Unhealthy %v; want false, 3, %v", outageIntervals, mid.Healthy, mid.Transitions, mid.Unhealthy, first+outageIntervals*interval)
	}
	last := runs[1].afterHealing
	if want := first + runs[1].healed - runs[1].turned; last.Transitions != 4 || last.Unhealthy != want {
		t.Errorf("Stats after two outages: Transitions %d, Unhealthy %v; want 4, %v", last.Transitions, last.Unhealthy, want)
	}
}

// heldLines is a slog.Handler that keeps each line's message, holding the
// lines whose message is hold until release closes.
type heldLines struct {
	hold    string
	release chan struct{}
	mu      sync.Mutex
	msgs    []string
}

func (h *heldLines) Enabled(context.Context, slog.Level) bool { return true }
func (h *heldLines) WithAttrs([]slog.Attr) slog.Handler       { return h }
func (h *heldLines) WithGroup(string) slog.Handler            { return h }

func (h *heldLines) Handle(_ context.Context, r slog.Record) error {
	if r.Message == h.hold {
		<-h.release
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.msgs = append(h.msgs, r.Message)
	return nil
}

// A store whose window tripped it on denials, so n is above one, is
// re-admitted by its own probes, and the sink holds that re-admission's line
// while the first put after it is denied, which turns put unhealthy again at
// once. The lines still come in the order of the turns, the re-admission's
// before the new outage's, so the log does not end on a healthy store that
// refuses puts (RFC 3 §2.8).
func TestTurnLinesKeepTheTurnsOrder(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		h := &heldLines{hold: "store healthy", release: make(chan struct{})}
		release := sync.OnceFunc(func() { close(h.release) })
		defer release()
		e := newCodec(t, envMax, remote.ChecksumNone)
		startEnv(t, e, 1, 1, slog.New(h))
		r := &probeRig{env: e, log: &probeLog{clock: e.clock}}
		a := r.join(t, "a", "a", syncer.ProbeKey{}, nil)
		r.tripByWindow(t, a)
		r.healedAt(t, a, remote.DirPut, r.clock.Elapsed()+pool.ReadmitCap)
		synctest.Wait() // the re-admission's line is held in the sink

		undo := a.w.Inject(memory.Rule{Op: "put", Count: 1}, memory.Fail(denied(remote.CauseAccess)))
		defer undo()
		p := blockOf(a.suite(t), 0, 1, trafficBlock)
		errc := make(chan error, 1)
		go func() { errc <- a.f.Upload(t.Context(), p.Name, 1, p.Attempt) }()
		synctest.Wait() // the denied put's turn waits for the re-admission's line
		var err error
		select {
		case err = <-errc:
			t.Errorf("Upload returned %v while the re-admission's line was held, want it held behind that line by its turn", err)
			release()
		default:
			release()
			err = <-errc
		}
		if !errors.Is(err, remote.ErrDenied) {
			t.Fatalf("Upload after the re-admission = %v, want its denial", err)
		}
		synctest.Wait()

		h.mu.Lock()
		got := slices.Clone(h.msgs)
		h.mu.Unlock()
		got = slices.DeleteFunc(got, func(m string) bool { return m != "store healthy" && m != "store unhealthy" })
		want := []string{"store unhealthy", "store healthy", "store unhealthy"}
		if !slices.Equal(got, want) {
			t.Errorf("lines %q, want %q: a turn's line comes after the line of the turn before it", got, want)
		}
	})
}

// With a re-admission's line held in the sink, a denied put of the same
// store turns it again and waits for that line. A put of that store ending
// meanwhile, and a put to another store, still return on a pool of two
// workers: the wait holds only the turn's own worker, not the store's health
// lock, which every ending try takes (RFC 3 §2.8).
func TestAHeldLineHoldsNoOtherPut(t *testing.T) {
	prof.Watch(t, prof.Options{})
	// A real timer, run outside the bubble and armed once the puts are
	// awaited: a try blocked on a lock stops the bubble's clock, so no wait
	// on it could end. The puts awaited need no bubble time. The bounded wait
	// is the assertion.
	const backstopAfter = 10 * time.Second
	start, backstop := make(chan struct{}), make(chan struct{})
	arm := sync.OnceFunc(func() { close(start) })
	t.Cleanup(arm)
	go func() {
		<-start
		time.AfterFunc(backstopAfter, func() { close(backstop) })
	}()
	synctest.Test(t, func(t *testing.T) {
		h := &heldLines{hold: "store healthy", release: make(chan struct{})}
		release := sync.OnceFunc(func() { close(h.release) })
		defer release()
		e := newCodec(t, envMax, remote.ChecksumNone)
		startEnv(t, e, 2, 1, slog.New(h))
		r := &probeRig{env: e, log: &probeLog{clock: e.clock}}
		a := r.join(t, "a", "a", syncer.ProbeKey{}, nil)
		b := r.join(t, "b", "b", syncer.ProbeKey{}, nil)
		r.tripByWindow(t, a)
		r.healedAt(t, a, remote.DirPut, r.clock.Elapsed()+pool.ReadmitCap)
		synctest.Wait() // the re-admission's line is held in the sink

		upload := func(m member, j int) <-chan error {
			p := blockOf(m.suite(t), j, 1, trafficBlock)
			errc := make(chan error, 1)
			go func() { errc <- m.f.Upload(t.Context(), p.Name, 1, p.Attempt) }()
			return errc
		}
		ended := make(chan struct{})
		undoHold := a.w.Inject(memory.Rule{Op: "put", Count: 1}, memory.Hold(memory.End, ended))
		defer undoHold()
		running := upload(a, 2)
		synctest.Wait() // a's first put holds a worker, before the store
		undoDeny := a.w.Inject(memory.Rule{Op: "put", Count: 1}, memory.Fail(denied(remote.CauseAccess)))
		defer undoDeny()
		turning := upload(a, 3)
		synctest.Wait() // the denied put's turn waits for the held line
		close(ended)
		other := upload(b, 0)
		arm()
		for _, c := range []struct {
			name string
			errc <-chan error
		}{{"a's running put", running}, {"b's put", other}} {
			select {
			case err := <-c.errc:
				if err != nil {
					t.Errorf("%s = %v, want nil", c.name, err)
				}
			case <-backstop:
				t.Errorf("%s did not return in %v while a's turn waited for the held line, want it to (or it waited on bubble time, which stops here)", c.name, backstopAfter)
			}
		}
		select {
		case err := <-turning:
			t.Errorf("a's denied put returned %v while the line before its turn was held, want it held", err)
		default:
		}
		release()
		if err := <-turning; !errors.Is(err, remote.ErrDenied) {
			t.Errorf("a's denied put = %v, want its denial", err)
		}
	})
}
