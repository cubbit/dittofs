package identity

import (
	"context"
	"net/netip"
	"sync"
	"time"

	"github.com/cubbit/dittofs/pkg/identity"
)

// The keyless setups' folding (RFC 18 §3.6): at most two events per outcome,
// mechanism and client each keylessWindow, for keylessBound of them at once.
const (
	keylessWindow = time.Minute
	keylessBound  = 1024
)

// Keyless counts a setup and records its logon event, folded with the others of
// its outcome, mechanism and client if it made no SignIn. It asks and tells the
// throttle nothing: no credential was checked, and none names an account, or
// SignIn has told it of the one it accepted.
//
// decision: the event of a setup refused after SignIn is not folded. It comes
// after one of SignIn's, which is not either, so it at most doubles what one
// client writes to the record, and it alone says whose session was refused.
// Overturned if refused setups are seen pushing other sign-ins off the record.
//
// decision: with no Deps.Logons the setup is counted and its event lost, where
// SignIn refuses: the adapter decided this setup itself, so nothing is left to
// refuse. Overturned if identity comes to decide it.
func (s *Server) Keyless(ctx context.Context, k identity.KeylessSetup) {
	oc := outcomeInvalid
	switch k.Outcome {
	case identity.KeylessAnonymous:
		oc = outcomeAnonymous
	case identity.KeylessGuest:
		oc = outcomeGuest
	case identity.KeylessRefused:
		oc = outcomeRefused
	case identity.KeylessUnavailable:
		oc = outcomeUnavailable
	}
	ev := LogonEvent{
		Time: s.deps.Clock.Now(), Outcome: string(oc), Mechanism: "none", Protocol: "smb",
		Name: k.Name, Principal: k.Principal.ID, Client: k.Client,
	}
	switch {
	case k.Proof == identity.ProofTicket:
		ev.Mechanism = "kerberos"
	case k.Proof == identity.ProofSecret, oc == outcomeAnonymous, oc == outcomeGuest:
		ev.Mechanism = "ntlm"
	}
	s.signIns.WithLabelValues(ev.Protocol, ev.Mechanism, ev.Outcome).Inc()
	switch {
	case s.deps.Logons == nil:
	case oc == outcomeRefused:
		s.deps.Logons.Logon(ctx, &ev)
	default:
		s.keyless.record(ctx, &ev)
	}
}

// keylessFold emits the first setup of an outcome, a mechanism and a client at
// once, and counts those that follow into one event at the end of each
// keylessWindow that saw any. A window that saw none closes, and the next setup
// is a first again.
//
// ponytail: each open window is a goroutine, at most keylessBound and one per
// outcome and mechanism of them. Run them all on one, over the windows in the
// order they end, when a node under a flood of anonymous setups shows them in a
// profile.
type keylessFold struct {
	sink  LogonSink
	clock Clock
	mu    sync.Mutex // held for run and every run's windows and clients
	run   *keylessRun
}

// keylessRun is the windows opened between two drops.
type keylessRun struct {
	windows map[keylessKey]*int // the setups counted since each window's last event
	clients int                 // the windows that name a client
	stop    chan struct{}       // closed by drop
	open    sync.WaitGroup
}

// keylessKey is what a window folds: an outcome by a mechanism, and the client
// address as the throttle counts one, or the zero Addr for every client past
// keylessBound.
type keylessKey struct {
	outcome, mechanism string
	client             netip.Addr
}

func newKeylessFold(sink LogonSink, clock Clock) *keylessFold {
	return &keylessFold{sink: sink, clock: clock, run: newKeylessRun()}
}

func newKeylessRun() *keylessRun {
	return &keylessRun{windows: map[keylessKey]*int{}, stop: make(chan struct{})}
}

// record emits ev, or counts it into its window.
func (f *keylessFold) record(ctx context.Context, ev *LogonEvent) {
	if f.opens(ev) {
		f.sink.Logon(ctx, ev)
	}
}

// opens reports whether ev is the first of a window, which it opens; if not,
// it is counted. Past keylessBound, ev loses its client.
func (f *keylessFold) opens(ev *LogonEvent) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, k := f.run, keylessKey{outcome: ev.Outcome, mechanism: ev.Mechanism, client: throttleUnit(ev.Client)}
	if r.windows[k] == nil && r.clients >= keylessBound {
		k.client, ev.Client = netip.Addr{}, netip.Addr{}
	}
	if n := r.windows[k]; n != nil {
		*n++
		return false
	}
	n := new(int)
	r.windows[k] = n
	if k.client.IsValid() {
		r.clients++
	}
	end := f.clock.After(keylessWindow)
	r.open.Go(func() { f.watch(r, k, n, end) })
	return true
}

// watch is one window of r, from its first setup until a keylessWindow passes
// with none, or until r is dropped.
func (f *keylessFold) watch(r *keylessRun, k keylessKey, n *int, end <-chan struct{}) {
	for open := true; open; {
		select {
		case <-end:
		case <-r.stop:
			open = false
		}
		f.mu.Lock()
		saw := *n
		*n = 0
		if saw == 0 {
			open = false
			delete(r.windows, k)
			if k.client.IsValid() {
				r.clients--
			}
		}
		if open {
			end = f.clock.After(keylessWindow)
		}
		f.mu.Unlock()
		if saw > 0 {
			f.sink.Logon(context.Background(), &LogonEvent{Time: f.clock.Now(), Outcome: k.outcome, Mechanism: k.mechanism, Protocol: "smb", Client: k.client, Count: saw})
		}
	}
}

// drop closes every window, telling first what each had counted, and returns
// once they are closed.
func (f *keylessFold) drop() {
	f.mu.Lock()
	r := f.run
	f.run = newKeylessRun()
	f.mu.Unlock()
	close(r.stop)
	r.open.Wait()
}
