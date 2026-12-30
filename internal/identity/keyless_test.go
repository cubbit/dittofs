package identity_test

import (
	"bytes"
	"context"
	"log/slog"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/identity"
	pid "github.com/cubbit/dittofs/pkg/identity"
	"github.com/cubbit/dittofs/pkg/secrets"
)

// anonymous is a null session's setup from client.
func anonymous(client netip.Addr) pid.KeylessSetup {
	return pid.KeylessSetup{Outcome: pid.KeylessAnonymous, Client: client}
}

// keylessServer is ntlmServer, stopped before the test ends so that none of
// its windows outlives it.
func keylessServer(t *testing.T) (*resolving, *secrets.Provider) {
	t.Helper()
	r, p := ntlmServer(t, "NAS01")
	t.Cleanup(func() { _ = r.srv.Stop(context.Background()) })
	return r, p
}

// setups is how many keyless setups events stand for: a summary its Count,
// any other one.
func setups(events []identity.LogonEvent) int {
	n := 0
	for _, e := range events {
		n += max(e.Count, 1)
	}
	return n
}

// RFC 18 §10's "keyless setups recorded", from one address: each outcome's
// first setup is one event at once, a guest's with its name; the 10,000 that
// follow within the minute are one more at its end, which counts them; and a
// minute that saw none ends the window, so the next is told at once again.
// None of it counts against a user's sign-in from there. Catches an anonymous
// session left unrecorded, a loop of them that pushes real sign-ins out of the
// record, a window that never ends, and a setup that throttles an account.
func TestKeylessSetupsAreRecordedAndFolded(t *testing.T) {
	r, p := keylessServer(t)
	r.ntlmUser(t, p, "alice", "1500", alicePassword)
	ctx := t.Context()
	begun := r.clock.Now()
	r.srv.Keyless(ctx, anonymous(addrA))
	r.srv.Keyless(ctx, pid.KeylessSetup{Outcome: pid.KeylessGuest, Name: "GUEST", Client: addrA})
	r.srv.Keyless(ctx, pid.KeylessSetup{Outcome: pid.KeylessInvalid, Client: addrA, Proof: pid.ProofSecret})
	event := func(at time.Time, outcome, name string, count int) identity.LogonEvent {
		return identity.LogonEvent{Time: at, Outcome: outcome, Mechanism: "ntlm", Protocol: "smb", Name: name, Client: addrA, Count: count}
	}
	told := func(what string, from int, want ...identity.LogonEvent) {
		t.Helper()
		wait(t, what, func() bool { return r.logons.len() >= from+len(want) })
		got := r.logons.since(from)
		if len(got) != len(want) {
			t.Fatalf("%s: %d events, want %d: %+v", what, len(got), len(want), got)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Errorf("%s: event %d = %+v, want %+v", what, i+1, got[i], want[i])
			}
		}
	}
	told("the first of each outcome", 0, event(begun, "anonymous", "", 0), event(begun, "guest", "GUEST", 0), event(begun, "invalid", "", 0))

	for range 10_000 {
		r.srv.Keyless(ctx, anonymous(addrA))
	}
	r.clock.Advance(time.Minute - time.Nanosecond)
	if n := r.clock.Pending(); n != 3 {
		t.Errorf("%d windows still run a moment before a minute is over, want all 3", n)
	}
	told("the window's repeats, a moment before its end", 3)
	r.clock.Advance(time.Nanosecond)
	told("the window's end", 3, event(begun.Add(time.Minute), "anonymous", "", 10_000))
	if got := r.signIns(t, "anonymous"); got != 10_001 {
		t.Errorf("identity_authentications_total{anonymous} = %v, want each of the 10001 setups", got)
	}
	if guest, invalid := r.signIns(t, "guest"), r.signIns(t, "invalid"); guest != 1 || invalid != 1 {
		t.Errorf("identity_authentications_total{guest} = %v, {invalid} = %v; want 1 and 1", guest, invalid)
	}
	r.signsIn(t, "alice's right password after 10001 anonymous setups", from(ntlmStep(alicePassword, "alice", "", false), addrA), false)

	// The guest's and the refusal's windows saw no more and closed, and the
	// anonymous one's second runs.
	wait(t, "the quiet windows closed", func() bool { return r.srv.KeylessWindows() == 1 })
	n := r.logons.len()
	r.srv.Keyless(ctx, anonymous(addrA))
	r.srv.Keyless(ctx, pid.KeylessSetup{Outcome: pid.KeylessGuest, Name: "guest", Client: addrA})
	told("a setup in the second window, and one after a quiet one", n, event(begun.Add(time.Minute), "guest", "guest", 0))
	r.clock.Advance(time.Minute)
	told("the second window's end", n+1, event(begun.Add(2*time.Minute), "anonymous", "", 1))
	wait(t, "the guest's second window closed", func() bool { return r.srv.KeylessWindows() == 1 })
	r.clock.Advance(time.Minute)
	wait(t, "every window closed", func() bool { return r.srv.KeylessWindows() == 0 })
	told("two quiet minutes", n+2)
}

// A refusal that made no SignIn is recorded and counted under the mechanism agreed on,
// or under none, and folded with those of the same outcome, mechanism and client alone.
// Catches a node with no key hidden behind a client's unreadable tokens, and a summary
// that names another mechanism than its setups had.
func TestRefusalsAreFoldedByMechanism(t *testing.T) {
	r, _ := keylessServer(t)
	begun := r.clock.Now()
	refusals := []struct {
		outcome   pid.KeylessOutcome
		proof     pid.ProofKind
		told, how string
	}{
		{pid.KeylessInvalid, pid.ProofNone, "invalid", "none"},
		{pid.KeylessInvalid, pid.ProofSecret, "invalid", "ntlm"},
		{pid.KeylessInvalid, pid.ProofTicket, "invalid", "kerberos"},
		{pid.KeylessUnavailable, pid.ProofNone, "unavailable", "none"},
		{pid.KeylessUnavailable, pid.ProofTicket, "unavailable", "kerberos"},
	}
	want := map[identity.LogonEvent]bool{}
	for i, c := range refusals {
		for range 2 + i { // the first, and as many more as tell its summary from the others
			r.srv.Keyless(t.Context(), pid.KeylessSetup{Outcome: c.outcome, Client: addrA, Proof: c.proof})
		}
		e := identity.LogonEvent{Time: begun, Outcome: c.told, Mechanism: c.how, Protocol: "smb", Client: addrA}
		want[e] = true
		e.Time, e.Count = begun.Add(time.Minute), 1+i
		want[e] = true
	}
	r.clock.Advance(time.Minute)
	wait(t, "the windows' ends", func() bool { return r.logons.len() >= len(want) })
	got := r.logons.since(0)
	for _, e := range got {
		if !want[e] {
			t.Errorf("an event %+v, want none like it", e)
		}
	}
	if len(got) != len(want) {
		t.Errorf("%d events, want the %d of each refusal's first and its summary", len(got), len(want))
	}
	for i, c := range refusals {
		labels := map[string]string{"protocol": "smb", "mechanism": c.how, "outcome": c.told}
		if n := r.series(t, "identity_authentications_total", labels); n != float64(2+i) {
			t.Errorf("identity_authentications_total%v = %v, want each of the %d setups", labels, n, 2+i)
		}
	}
}

// Two setups of one user's refused after SignIn accepted them, moments apart, are
// two events at once, each naming the user, the principal and the mechanism, and
// open no window; one that proved itself by a ticket says so. Both are counted as
// refused, and alice still signs in after as many of them as would throttle her.
// Catches a refused session that the record shows as a sign-in alone, one folded
// into a count that names nobody, and one held against the account.
func TestARefusedSetupIsRecordedByItself(t *testing.T) {
	r, p := keylessServer(t)
	alice := r.ntlmUser(t, p, "alice", "1500", alicePassword).Principal
	begun := r.clock.Now()
	setup := pid.KeylessSetup{Outcome: pid.KeylessRefused, Name: "alice", Client: addrA, Principal: alice, Proof: pid.ProofSecret}
	r.srv.Keyless(t.Context(), setup)
	setup.Proof = pid.ProofTicket
	r.srv.Keyless(t.Context(), setup)
	got := r.logons.since(0)
	for i, mechanism := range []string{"ntlm", "kerberos"} {
		want := identity.LogonEvent{Time: begun, Outcome: "refused", Mechanism: mechanism, Protocol: "smb", Name: "alice", Principal: alice.ID, Client: addrA}
		if len(got) != 2 || got[i] != want {
			t.Fatalf("the events = %+v, want two and event %d to be %+v", got, i+1, want)
		}
	}
	if n := r.srv.KeylessWindows(); n != 0 {
		t.Errorf("%d windows are open after them, want none", n)
	}
	for range 10 {
		r.srv.Keyless(t.Context(), setup)
	}
	if n := r.total(t, "identity_authentications_total"); n != 12 {
		t.Errorf("identity_authentications_total = %v, want the 12 setups", n)
	}
	r.signsIn(t, "alice's right password after 12 refused setups", from(ntlmStep(alicePassword, "alice", "", false), addrA), false)
}

// One anonymous setup from each of 5,000 addresses within a minute is at most
// 1,026 events, which count every one: past 1,024 clients the rest share a
// window, whose events name none. A second one from the first of them is still
// counted under its own address, one event more. Catches a flood from many
// addresses that fills the record, setups lost past the bound, and a client
// that loses its window to it.
func TestKeylessSetupsFromManyClientsAreBounded(t *testing.T) {
	r, _ := keylessServer(t)
	first := netip.MustParseAddr("10.0.0.0")
	a := first
	for range 5_000 {
		r.srv.Keyless(t.Context(), anonymous(a))
		a = a.Next()
	}
	r.srv.Keyless(t.Context(), anonymous(first))
	r.clock.Advance(time.Minute)
	wait(t, "every setup told", func() bool { return setups(r.logons.since(0)) == 5_001 })
	events := r.logons.since(0)
	if len(events) != 1_027 {
		t.Errorf("5000 clients' setups and one's second are %d events, want 1027", len(events))
	}
	unnamed, again := 0, 0
	for _, e := range events {
		switch {
		case !e.Client.IsValid():
			unnamed += max(e.Count, 1)
		case e.Client == first:
			again += e.Count
		}
	}
	if again != 1 {
		t.Errorf("the first client's second setup is told %d times under its address, want once", again)
	}
	if unnamed != 5_000-1_024 {
		t.Errorf("%d setups are told with no client, want the %d past the bound", unnamed, 5_000-1_024)
	}

	// Closed windows free their places: the shared one and the first's run on.
	wait(t, "the windows that saw no more closed", func() bool { return r.srv.KeylessWindows() == 2 })
	n := r.logons.len()
	r.srv.Keyless(t.Context(), anonymous(addrA))
	if got := r.logons.since(n); len(got) != 1 || got[0].Client != addrA {
		t.Errorf("a setup after the flood = %+v, want its own event, naming its client", got)
	}
}

// The addresses of one IPv6 /64 share a window, whose summary names the /64;
// so do an IPv4 address and its IPv6-mapped form. Catches a host that fills
// the record from its 2^64 addresses.
func TestKeylessSetupsFoldAPrefix(t *testing.T) {
	for _, tc := range []struct{ first, second, summary string }{
		{"2001:db8:1:2::7", "2001:db8:1:2:aaaa::9", "2001:db8:1:2::"},
		{"192.0.2.10", "::ffff:192.0.2.10", "192.0.2.10"},
	} {
		t.Run(tc.first, func(t *testing.T) {
			r, _ := keylessServer(t)
			r.srv.Keyless(t.Context(), anonymous(netip.MustParseAddr(tc.first)))
			r.srv.Keyless(t.Context(), anonymous(netip.MustParseAddr(tc.second)))
			r.clock.Advance(time.Minute)
			wait(t, "both setups told", func() bool { return setups(r.logons.since(0)) == 2 })
			got := r.logons.since(0)
			if len(got) != 2 || got[0].Client.String() != tc.first || got[1].Client.String() != tc.summary || got[1].Count != 1 {
				t.Errorf("%s then %s = %+v; want the first at once and one summary of 1 naming %s", tc.first, tc.second, got, tc.summary)
			}
		})
	}
}

// Setups from many connections at once, while windows end and the server
// stops, are each told once: the events count every setup once a Stop that runs
// beside none has returned. Catches a count lost or told twice as its window
// ends, and one Stop drops or leaves a goroutine to tell.
func TestKeylessSetupsAreEachToldOnce(t *testing.T) {
	r, _ := keylessServer(t)
	const callers, each = 16, 500
	var all sync.WaitGroup
	for c := range callers {
		all.Go(func() {
			for i := range each {
				r.srv.Keyless(context.Background(), anonymous([]netip.Addr{addrA, addrB}[(c+i)%2]))
			}
		})
	}
	over := make(chan struct{})
	go func() { all.Wait(); close(over) }()
	for stopped := false; ; {
		r.clock.Advance(time.Minute)
		if !stopped && r.logons.len() > 4 {
			stopped = true
			if err := r.srv.Stop(t.Context()); err != nil {
				t.Fatal(err)
			}
		}
		select {
		case <-over:
			if err := r.srv.Stop(t.Context()); err != nil {
				t.Fatal(err)
			}
			if got := setups(r.logons.since(0)); got != callers*each {
				t.Errorf("the events count %d setups once Stop has returned, want %d", got, callers*each)
			}
			return
		default:
		}
	}
}

// Every window still open is told by the time Stop returns, 1,000 of them here,
// so a node that goes down loses no count. Catches a Stop that leaves them to
// goroutines of their own.
func TestStopTellsEveryKeylessWindow(t *testing.T) {
	r, _ := keylessServer(t)
	const clients, each = 1000, 3
	for i := range clients * each {
		c := i % clients
		r.srv.Keyless(t.Context(), anonymous(netip.AddrFrom4([4]byte{10, 0, byte(c >> 8), byte(c)})))
	}
	if err := r.srv.Stop(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := setups(r.logons.since(0)); got != clients*each {
		t.Errorf("the events count %d setups once Stop has returned, want %d", got, clients*each)
	}
}

// A summary's log line carries its count and its client, and one that names no
// client says so by carrying none. Catches an invalid address written as one.
func TestLogLinesOfKeylessSetups(t *testing.T) {
	var out bytes.Buffer
	sink := identity.LogLines(slog.New(slog.NewTextHandler(&out, nil)))
	sink.Logon(t.Context(), &identity.LogonEvent{Outcome: "anonymous", Client: addrA, Count: 7})
	sink.Logon(t.Context(), &identity.LogonEvent{Outcome: "guest", Name: "GUEST"})
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 2 || !strings.Contains(lines[0], "client="+addrA.String()) || !strings.Contains(lines[0], "count=7") {
		t.Fatalf("a summary's line = %q, want its client and count", lines)
	}
	if strings.Contains(lines[1], "client=") || strings.Contains(lines[1], "count=") || strings.Contains(lines[1], "GUEST") {
		t.Errorf("an event with no client, count 0 and a name = %q, want none of them", lines[1])
	}
}
