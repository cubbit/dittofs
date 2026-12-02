package api_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/node/api"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv"
	"github.com/cubbit/dittofs/pkg/metadata/kv/badgerkv"
	"github.com/cubbit/dittofs/pkg/metadata/kvstore"
	"github.com/cubbit/dittofs/pkg/metrics"
	"github.com/cubbit/dittofs/pkg/node/apiv1"
	"github.com/cubbit/dittofs/pkg/sim"
	"github.com/cubbit/dittofs/pkg/vfs/vfserr"
	"github.com/google/uuid"
)

// eventually waits until cond holds, polling it, with one generous backstop.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	backstop := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(backstop) {
			t.Fatalf("%s: never happened", what)
		}
		time.Sleep(time.Millisecond)
	}
}

func (s *served) netgroups(t *testing.T, names ...string) {
	t.Helper()
	for _, n := range names {
		if _, err := s.store.PutNetgroup(t.Context(), entity.Netgroup{Name: n, Members: []string{n + ".example"}}, 0); err != nil {
			t.Fatal(err)
		}
	}
}

type tagPage struct {
	Items []struct {
		Name    string        `json:"name"`
		Applied apiv1.Applied `json:"applied"`
	} `json:"items"`
	Next string `json:"next"`
}

// tags lists the test listing with query q, failing unless it answers 200.
func (s *served) tags(t *testing.T, q string) (names []string, next string) {
	t.Helper()
	r := s.do(t, http.MethodGet, "/api/v1/tags"+q, "")
	if r.status != http.StatusOK {
		t.Fatalf("GET tags%s: answered %d %s, want 200", q, r.status, r.body)
	}
	var p tagPage
	if err := json.Unmarshal(r.body, &p); err != nil {
		t.Fatal(err)
	}
	for _, it := range p.Items {
		names = append(names, it.Name)
	}
	return names, p.Next
}

// A listing resumes from its cursor's key: records inserted behind the
// cursor between pages are not read, and every record there when the
// listing started is read once.
func TestListingResumesFromKey(t *testing.T) {
	s := serve(t, as(entity.RoleViewer, false))
	s.netgroups(t, "b", "d", "f", "h")
	var got [][]string
	names, next := s.tags(t, "?limit=2")
	got = append(got, names)
	s.netgroups(t, "a", "c")
	for next != "" {
		if len(got) == 10 {
			t.Fatalf("listing four records two a page: still paging after %d pages, got %q", len(got), got)
		}
		names, next = s.tags(t, "?limit=2&after="+url.QueryEscape(next))
		got = append(got, names)
	}
	want := [][]string{{"b", "d"}, {"f", "h"}}
	if !slices.EqualFunc(got, want, slices.Equal) {
		t.Errorf("pages with a and c inserted behind the cursor: %q, want %q", got, want)
	}
}

// A node's connections page in the order of their Since, then Remote's text,
// then Protocol, the key a cursor resumes after, so connections accepted in
// the same instant are each read once and none is skipped (RFC 23 §4.2):
// across pages of one, the connection accepted a second earlier from the
// highest address leads, then the four accepted together, a remote that
// prefixes another's before it and one remote's NFS connection before its
// SMB one. The rows are the API's input, what the node hands it, as a
// Caller is: real clients cannot be accepted in the same instant on cue.
func TestTheConnectionsPageBySinceRemoteAndProtocol(t *testing.T) {
	at := time.Date(2026, 11, 20, 9, 0, 0, 0, time.UTC)
	rows := []apiv1.Connection{
		{Protocol: "smb", Remote: "10.0.0.2:700", Since: at},
		{Protocol: "smb", Remote: "10.0.0.1:900", Since: at},
		{Protocol: "nfs", Remote: "10.0.0.1:900", Since: at},
		{Protocol: "smb", Remote: "10.0.0.1:90", Since: at},
		{Protocol: "nfs", Remote: "10.0.0.9:1", Since: at.Add(-time.Second)},
	}
	s := serve(t, as(entity.RoleViewer, false), func(d *api.Deps) {
		d.Connections = func() []apiv1.Connection { return slices.Clone(rows) }
	})
	path := "/api/v1/nodes/" + uuid.UUID(testNode).String() + "/connections?limit=1"
	var got []string
	for next := ""; len(got) < 10; {
		r := s.do(t, http.MethodGet, path+next, "")
		var p apiv1.Page[apiv1.Connection]
		if err := json.Unmarshal(r.body, &p); r.status != http.StatusOK || err != nil {
			t.Fatalf("GET %s%s: answered %d %s", path, next, r.status, r.body)
		}
		for _, c := range p.Items {
			got = append(got, c.Protocol+" "+c.Remote)
		}
		if p.Next == "" {
			break
		}
		next = "&after=" + url.QueryEscape(p.Next)
	}
	want := []string{"nfs 10.0.0.9:1", "smb 10.0.0.1:90", "nfs 10.0.0.1:900", "smb 10.0.0.1:900", "smb 10.0.0.2:700"}
	if !slices.Equal(got, want) {
		t.Errorf("connections paged one at a time: %q, want %q", got, want)
	}
}

// ?limit= is 100 when absent and from 1 to 1,000; next is set only when an
// item follows the page.
func TestListingLimit(t *testing.T) {
	s := serve(t, as(entity.RoleViewer, false))
	var all []string
	for i := range 101 {
		all = append(all, fmt.Sprintf("n%03d", i))
	}
	s.netgroups(t, all...)
	for _, tc := range []struct {
		q        string
		items    int
		wantNext bool
	}{
		{"", 100, true},
		{"?limit=1", 1, true},
		{"?limit=101", 101, false},
		{"?limit=1000", 101, false},
	} {
		names, next := s.tags(t, tc.q)
		if len(names) != tc.items || (next != "") != tc.wantNext {
			t.Errorf("GET tags%s: %d items, next %q; want %d items, next set %v", tc.q, len(names), next, tc.items, tc.wantNext)
		}
	}
	for _, q := range []string{"?limit=0", "?limit=1001", "?limit=-1", "?limit=ten", "?limit=1&limit=2", "?after=AQ&after=AQ"} {
		r := s.do(t, http.MethodGet, "/api/v1/tags"+q, "")
		field, _, _ := bytes.Cut([]byte(q[1:]), []byte("="))
		if p := r.problem(t); r.status != http.StatusBadRequest || p.Field != string(field) {
			t.Errorf("GET tags%s: answered %d field %q, want 400 naming %s", q, r.status, p.Field, field)
		}
	}
}

// A listing offers filters on the fields it indexes only: any other query
// parameter is refused, naming it.
func TestListingRefusesUnindexedFilter(t *testing.T) {
	s := serve(t, as(entity.RoleViewer, false))
	for _, q := range []string{"members", "wait", "Name"} {
		r := s.do(t, http.MethodGet, "/api/v1/tags?"+q+"=x", "")
		if p := r.problem(t); r.status != http.StatusBadRequest || p.Field != q {
			t.Errorf("GET tags?%s=x: answered %d field %q, want 400 naming %s", q, r.status, p.Field, q)
		}
	}
}

// With several query parameters at fault, the 400 names the first in name
// order, every time: a listing's and a read's alike.
func TestFirstBadParameterNamed(t *testing.T) {
	s := serve(t, as(entity.RoleViewer, false))
	for _, path := range []string{"/api/v1/tags", knobAt(uuid.NewString())} {
		for range 20 {
			r := s.do(t, http.MethodGet, path+"?d=1&c=1&b=1&a=1", "")
			if p := r.problem(t); r.status != http.StatusBadRequest || p.Field != "a" {
				t.Fatalf("GET %s?d=1&c=1&b=1&a=1: answered %d field %q, want 400 naming a", path, r.status, p.Field)
			}
		}
	}
}

// A name filter answers a list of zero or one.
func TestNameFilter(t *testing.T) {
	s := serve(t, as(entity.RoleViewer, false))
	s.netgroups(t, "b", "d", "f")
	for _, tc := range []struct {
		name string
		want []string
	}{{"d", []string{"d"}}, {"e", nil}, {"z", nil}} {
		if got, next := s.tags(t, "?name="+tc.name); !slices.Equal(got, tc.want) || next != "" {
			t.Errorf("GET tags?name=%s: %q next %q, want %q and no next", tc.name, got, next, tc.want)
		}
	}
	if r := s.do(t, http.MethodGet, "/api/v1/tags?name=e", ""); !bytes.Contains(r.body, []byte(`"items":[]`)) {
		t.Errorf("GET tags?name=e: answered %s, want an empty items list", r.body)
	}
}

// A secret-bearing field reads as the reference it was sealed under and
// its version, never the value written.
func TestSecretReadsAsReference(t *testing.T) {
	s := serve(t, as(entity.RoleOperator, false))
	id := uuid.NewString()
	const secret = "hunter2"
	if r := s.do(t, http.MethodPut, "/api/v1/vaults/"+id, `{"spec":{"password":"`+secret+`"}}`, "If-None-Match", "*"); r.status != http.StatusOK {
		t.Fatalf("PUT vault: answered %d %s", r.status, r.body)
	}

	g := s.firstGen(t, id, "vault")
	r := s.do(t, http.MethodGet, "/api/v1/vaults/"+id, "")
	if r.status != http.StatusOK || bytes.Contains(r.body, []byte(secret)) ||
		!bytes.Contains(r.body, []byte(`"password":"sealed:`)) || !bytes.Contains(r.body, []byte(`"generation":`+strconv.FormatUint(g, 10)+`,`)) {
		t.Errorf("GET vault: answered %d %s, want 200 with the sealed reference at generation %d and never the password", r.status, r.body, g)
	}
}

type polled struct {
	reply
	err error
}

// poll sends GET path under ctx in the background and delivers its answer.
func (s *served) poll(ctx context.Context, path string) <-chan polled {
	ch := make(chan polled, 1)
	go func() {
		r, err := s.send(ctx, http.MethodGet, path, "")
		ch <- polled{r, err}
	}()
	return ch
}

// settle waits until the poll ch answers or parks, the clock then holding
// more than parked waits, and returns its answer, the zero one if it parked.
func (s *served) settle(t *testing.T, what string, ch <-chan polled, parked int) polled {
	t.Helper()
	var p polled
	eventually(t, what+" answers or parks", func() bool {
		select {
		case p = <-ch:
			return true
		default:
			return s.clock.Pending() > parked
		}
	})
	return p
}

func answered(t *testing.T, what string, ch <-chan polled) polled {
	t.Helper()
	select {
	case p := <-ch:
		return p
	case <-time.After(10 * time.Second):
		t.Fatalf("%s: no answer", what)
		return polled{}
	}
}

func (s *served) putKnob(t *testing.T, id, value string, expect uint64) uint64 {
	t.Helper()
	sid, err := entity.ParseShareID(id)
	if err != nil {
		t.Fatal(err)
	}

	setting := entity.Setting{
		Scope: entity.SettingScope{Kind: entity.ScopeNode, ID: sid},
		Key:   "knob",
		Value: []byte(`{"value":"` + value + `"}`),
	}

	g, err := s.store.PutSetting(t.Context(), setting, expect)
	if err != nil {
		t.Fatal(err)
	}

	return g
}

// A parked poll re-reads once a second on the API's clock: a change made
// while it is parked is answered on the next second's advance, and with
// none it answers what it read once its wait has passed.
func TestParkedPollAnswersOnTheClock(t *testing.T) {
	s := serve(t, as(entity.RoleViewer, false))
	id := uuid.NewString()
	g := s.putKnob(t, id, "a", 0)
	base := s.clock.Pending()

	ch := s.poll(t.Context(), knobAt(id)+"?wait=30s")
	eventually(t, "the poll parks", func() bool { return s.clock.Pending() == base+1 })
	b := s.putKnob(t, id, "b", g)
	select {
	case p := <-ch:
		t.Fatalf("poll answered %d %s before the clock moved, want it parked", p.status, p.body)
	default:
	}
	s.clock.Advance(time.Second)

	want := fmt.Sprintf(`{"generation":%d,"spec":{"value":"b"}}`, b)

	p := answered(t, "poll after the change and a second", ch)
	if p.err != nil || p.status != http.StatusOK || string(p.body) != want {
		t.Errorf("poll after the change: answered %d %s err %v, want 200 at generation %d",
			p.status, p.body, p.err, b)
	}

	ch = s.poll(t.Context(), knobAt(id)+"?wait=5s")
	eventually(t, "the second poll parks", func() bool { return s.clock.Pending() == base+1 })
	s.clock.Advance(5 * time.Second)

	p = answered(t, "poll past its wait", ch)
	if p.err != nil || p.status != http.StatusOK || string(p.body) != want {
		t.Errorf("poll past its wait: answered %d %s err %v, want 200 with the unchanged knob", p.status, p.body, p.err)
	}
}

// A parked poll re-reads under the context its first read had, which
// carries its caller.
func TestParkedPollReReadsAsItsCaller(t *testing.T) {
	s := serve(t, as(entity.RoleViewer, false))
	id := uuid.NewString()
	g := s.putKnob(t, id, "a", 0)
	base := s.clock.Pending()
	ch := s.poll(t.Context(), "/api/v1/readers/"+id+"?wait=30s")
	eventually(t, "the poll parks", func() bool { return s.clock.Pending() == base+1 })
	b := s.putKnob(t, id, "b", g)
	s.clock.Advance(time.Second)

	want := fmt.Sprintf(`{"generation":%d,"spec":{"value":"b"},"role":"viewer"}`, b)
	if p := answered(t, "poll after the change", ch); p.err != nil || p.status != http.StatusOK || string(p.body) != want {
		t.Errorf("poll answered by a re-read: answered %d %s err %v, want 200 %s", p.status, p.body, p.err, want)
	}
}

// A read the store holds where no context reaches it, as the embedded
// store's reads are, is answered 503 unavailable with Retry-After once the
// call's bound has passed, and keeps its call slot until the store lets it
// go. Catches a call that waits on a hung store for as long as the store
// keeps it, and a slot given back while its call still runs in the store,
// which would let a hung store hold more calls than the node admits.
func TestReadTheStoreHoldsIsRefusedAtItsBoundAndKeepsItsSlot(t *testing.T) {
	disk := newOnDisk(t)
	bound := sim.NewTestClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	s := serve(t, as(entity.RoleViewer, false), disk.use, func(d *api.Deps) { d.Bound = bound.After })
	held := sim.NewTestClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	// Only the store's next call is held, the read's, so the scrape below
	// reads the store.
	sched, err := sim.NewSchedule(1, held, sim.Rule{Op: "*", Key: "*", Count: 1, Action: sim.FaultAction{Delay: time.Hour}})
	if err != nil {
		t.Fatal(err)
	}
	release := sync.OnceFunc(func() { held.Advance(time.Hour) })
	t.Cleanup(release)
	disk.fault.SetFault(sched)
	inFlight := func() float64 { return sample(t, s.reg, "dittofs_api_calls_in_flight", nil) }

	ch := s.poll(t.Context(), knobAt(uuid.NewString()))
	eventually(t, "the read is held in the store, its bound armed", func() bool { return held.Pending() == 1 && bound.Pending() == 1 })
	bound.Advance(8 * time.Second)
	p := answered(t, "GET knob with its read held, 8 s on the bound's clock", ch)
	if p.err != nil || p.status != http.StatusServiceUnavailable || p.problem(t).Code != apiv1.CodeUnavailable || p.header.Get("Retry-After") != "1" {
		t.Fatalf("GET knob with its read held: answered %d %s Retry-After %q err %v, want 503 unavailable with Retry-After 1", p.status, p.body, p.header.Get("Retry-After"), p.err)
	}
	if n := inFlight(); n != 1 {
		t.Errorf("dittofs_api_calls_in_flight with the answered call still held in the store: %v, want 1", n)
	}
	release()
	eventually(t, "the held call gives its slot back once the store lets it go", func() bool { return inFlight() == 0 })
}

// A parked poll is not held to the call's bound: with the bound long passed
// while it is parked, it still answers the change it waited for. Catches a
// bound that ends a parked poll's context, or answers it 503.
func TestParkedPollOutlastsTheCallBound(t *testing.T) {
	bound := sim.NewTestClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	s := serve(t, as(entity.RoleViewer, false), func(d *api.Deps) { d.Bound = bound.After })
	id := uuid.NewString()
	g := s.putKnob(t, id, "a", 0)
	base := s.clock.Pending()

	ch := s.poll(t.Context(), knobAt(id)+"?wait=30s")
	eventually(t, "the poll parks", func() bool { return s.clock.Pending() == base+1 })
	bound.Advance(time.Minute)
	b := s.putKnob(t, id, "b", g)
	s.clock.Advance(time.Second)

	want := fmt.Sprintf(`{"generation":%d,"spec":{"value":"b"}}`, b)
	p := answered(t, "the parked poll after its call's bound, a change and a second", ch)
	if p.err != nil || p.status != http.StatusOK || string(p.body) != want {
		t.Errorf("the parked poll after its call's bound: answered %d %s err %v, want 200 at generation %d", p.status, p.body, p.err, b)
	}
}

// A parked poll's wait is timed on the clock's elapsed time: a step of the
// wall clock back does not stretch it, and one forward does not cut it short.
func TestParkedPollIgnoresWallClockSteps(t *testing.T) {
	s := serve(t, as(entity.RoleViewer, false))
	id := uuid.NewString()
	s.putKnob(t, id, "a", 0)
	base := s.clock.Pending()

	ch := s.poll(t.Context(), knobAt(id)+"?wait=5s")
	eventually(t, "the poll parks", func() bool { return s.clock.Pending() == base+1 })
	s.clock.Jump(-time.Hour)
	s.clock.Advance(5 * time.Second)
	if p := answered(t, "a 5s poll after the wall clock stepped back an hour", ch); p.err != nil || p.status != http.StatusOK {
		t.Errorf("a 5s poll after the wall clock stepped back an hour and 5s passed: answered %d %s err %v, want 200", p.status, p.body, p.err)
	}

	ch = s.poll(t.Context(), knobAt(id)+"?wait=30s")
	eventually(t, "the second poll parks", func() bool { return s.clock.Pending() == base+1 })
	s.clock.Jump(time.Hour)
	s.clock.Advance(time.Second)
	if p := s.settle(t, "a 30s poll after the wall clock stepped forward an hour", ch, base); p.status != 0 {
		t.Errorf("a 30s poll after the wall clock stepped forward an hour and 1s passed: answered %d %s, want it parked", p.status, p.body)
	}
}

// ?wait= is a duration above 0 and at most 60 s, given once, and a read
// takes no other query parameter.
func TestWaitBounds(t *testing.T) {
	s := serve(t, as(entity.RoleViewer, false))
	for _, tc := range []struct{ q, field string }{
		{"wait=61s", "wait"}, {"wait=0s", "wait"}, {"wait=-1s", "wait"}, {"wait=soon", "wait"},
		{"wait=5s&wait=junk", "wait"}, {"wiat=5s", "wiat"},
	} {
		// Settled, so a wait accepted in error parks and is reported, not
		// waited out.
		r := s.settle(t, "GET knob?"+tc.q, s.poll(t.Context(), knobAt(uuid.NewString())+"?"+tc.q), s.clock.Pending())
		var p apiv1.Problem
		if err := json.Unmarshal(r.body, &p); err != nil || r.status != http.StatusBadRequest || p.Field != tc.field {
			t.Errorf("GET knob?%s: answered %d %s, want 400 naming %s", tc.q, r.status, r.body, tc.field)
		}
	}
	if r := s.do(t, http.MethodGet, knobAt(uuid.NewString()), ""); r.status != http.StatusOK || string(r.body) != `{"generation":0,"spec":{"value":""}}` {
		t.Errorf("GET knob with no wait: answered %d %s, want 200 at once", r.status, r.body)
	}
}

// A node parks at most 256 polls and refuses the next 503 unavailable. A
// parked poll holds no call slot, so the 256 park past the bound of 64
// calls. They are parked one at a time, since 256 first reads at once would
// meet that bound, and no dial then outruns the listener's accept backlog.
func TestParkedPollsAreBounded(t *testing.T) {
	s := serve(t, as(entity.RoleViewer, false))
	id := uuid.NewString()
	base := s.clock.Pending()
	var parked []<-chan polled
	for i := range 256 {
		parked = append(parked, s.poll(t.Context(), knobAt(id)+"?wait=30s"))
		eventually(t, "poll "+strconv.Itoa(i+1)+" parks", func() bool { return s.clock.Pending() == base+i+1 })
	}
	next := s.poll(t.Context(), knobAt(id)+"?wait=30s")
	refused := s.settle(t, "the 257th poll", next, base+256)
	s.clock.Advance(30 * time.Second)
	if refused.status == 0 {
		refused = answered(t, "the 257th poll", next)
	}
	var p apiv1.Problem
	if err := json.Unmarshal(refused.body, &p); err != nil || refused.status != http.StatusServiceUnavailable || p.Code != apiv1.CodeUnavailable {
		t.Errorf("the 257th poll: answered %d %s, want 503 unavailable", refused.status, refused.body)
	}
	for i, ch := range parked {
		if p := answered(t, "a parked poll", ch); p.status != http.StatusOK {
			t.Errorf("parked poll %d past its wait: answered %d %s, want 200", i, p.status, p.body)
		}
	}
	// Each answered poll gave its slot back, so the next one parks.
	if early := s.settle(t, "a poll after the 256 drained", s.poll(t.Context(), knobAt(id)+"?wait=30s"), base); early.status != 0 {
		t.Errorf("a poll after the 256 drained: answered %d %s, want it parked", early.status, early.body)
	}
}

// A parked poll outlives the read and write timeouts that bound every other
// call.
func TestParkedPollOutlivesTimeouts(t *testing.T) {
	const timeout = 200 * time.Millisecond
	s := serveWith(t, as(entity.RoleViewer, false), func(srv *api.Server) {
		srv.SetWriteTimeout(timeout)
		srv.ShortenReadTimeout(timeout)
	})
	id := uuid.NewString()
	g := s.putKnob(t, id, "a", 0)
	base := s.clock.Pending()
	ch := s.poll(t.Context(), knobAt(id)+"?wait=30s")
	eventually(t, "the poll parks", func() bool { return s.clock.Pending() == base+1 })
	// The timeouts are the HTTP server's, on the wall clock, which no test
	// clock moves: this bounded wait is the assertion that the parked poll
	// is still held past them.
	<-time.After(3 * timeout)

	b := s.putKnob(t, id, "b", g)
	s.clock.Advance(time.Second)

	want := fmt.Sprintf(`{"generation":%d,"spec":{"value":"b"}}`, b)
	if p := answered(t, "poll past the timeouts", ch); p.err != nil ||
		p.status != http.StatusOK || string(p.body) != want {
		t.Errorf("poll parked past the timeouts: answered %d %s err %v, want 200 at generation %d",
			p.status, p.body, p.err, b)
	}
}

// A read reads the store: a second node over the same store reads a write
// the first one made, with nothing between them but the store.
func TestReadOnAnotherNode(t *testing.T) {
	disk := newOnDisk(t)
	second, err := kvstore.Open(t.Context(), disk.fault)
	if err != nil {
		t.Fatal(err)
	}
	caller, _ := one(entity.RoleOperator)
	first := serve(t, caller, disk.use)
	// The second node is the API alone, since a test watches one harness.
	srv := api.NewWithTestRows(api.Deps{Addr: "127.0.0.1:0", MetricsAddr: "127.0.0.1:0", Metrics: metrics.New("test", "test"),
		Logger: slog.New(slog.NewTextHandler(t.Output(), nil)), Authenticate: caller, Live: func() bool { return true }, Ready: func() string { return "ready" },
		Store: second.ControlPlane(), Clock: first.clock, Node: testNode})
	addr, _, err := srv.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := srv.Stop(context.Background()); err != nil {
			t.Errorf("Stop: %v", err)
		}
	})
	other := &served{url: "http://" + addr.String(), client: first.client}
	id := uuid.NewString()
	if r := other.do(t, http.MethodGet, knobAt(id), ""); r.status != http.StatusOK || string(r.body) != `{"generation":0,"spec":{"value":""}}` {
		t.Fatalf("GET knob on the second node before the write: answered %d %s, want 200 at generation 0", r.status, r.body)
	}

	r := first.do(t, http.MethodPut, knobAt(id), `{"spec":{"value":"on"}}`, "If-None-Match", "*")
	if r.status != http.StatusOK {
		t.Fatalf("PUT knob on the first node: answered %d %s", r.status, r.body)
	}
	// The PUT answers the written record's tag as its ETag, and the tag a
	// read hands out is the generation.
	quoted, err := strconv.Unquote(r.header.Get("ETag"))
	if err != nil {
		t.Fatal(err)
	}

	g, err := strconv.ParseUint(quoted, 10, 64)
	if err != nil {
		t.Fatal(err)
	}

	want := fmt.Sprintf(`{"generation":%d,"spec":{"value":"on"}}`, g)

	r = other.do(t, http.MethodGet, knobAt(id), "")
	if r.status != http.StatusOK || string(r.body) != want {
		t.Errorf("GET knob on the second node: answered %d %s, want 200 at generation %d",
			r.status, r.body, g)
	}
}

// A GET answers its record's tag as its ETag, which a PUT's If-Match then
// names.
func TestReadETag(t *testing.T) {
	s := serve(t, as(entity.RoleOperator, false))
	id := uuid.NewString()
	g := s.putKnob(t, id, "a", 0)
	r := s.do(t, http.MethodGet, knobAt(id), "")

	want := fmt.Sprintf(`"%d"`, g)
	if r.status != http.StatusOK || r.header.Get("ETag") != want {
		t.Fatalf("GET knob: answered %d %s ETag %q, want 200 ETag %s",
			r.status, r.body, r.header.Get("ETag"), want)
	}
	if p := s.do(t, http.MethodPut, knobAt(id), `{"spec":{"value":"b"}}`, "If-Match", r.header.Get("ETag")); p.status != http.StatusOK {
		t.Errorf("PUT knob with the ETag GET read: answered %d %s, want 200", p.status, p.body)
	}
}

// A first read that already answers the wait answers at once, never
// parking, and a row may take a wait word that names no duration.
func TestWaitAlreadyDone(t *testing.T) {
	s := serve(t, as(entity.RoleViewer, false))
	id := uuid.NewString()
	g := s.putKnob(t, id, api.KnobOn, 0)
	base := s.clock.Pending()
	p := s.settle(t, "GET knob?wait=on with the knob on", s.poll(t.Context(), knobAt(id)+"?wait="+api.KnobOn), base)

	wantOn := fmt.Sprintf(`{"generation":%d,"spec":{"value":"on"}}`, g)
	if p.err != nil || p.status != http.StatusOK || string(p.body) != wantOn ||
		s.clock.Pending() != base {
		t.Fatalf("GET knob?wait=on with the knob on: answered %d %s err %v, "+
			"%d waits on the clock; want 200 at generation %d and %d waits",
			p.status, p.body, p.err, s.clock.Pending(), g, base)
	}

	other := uuid.NewString()
	off := s.putKnob(t, other, "off", 0)
	ch := s.poll(t.Context(), knobAt(other)+"?wait="+api.KnobOn)
	eventually(t, "the poll on the knob that is off parks", func() bool { return s.clock.Pending() == base+1 })
	on := s.putKnob(t, other, api.KnobOn, off)
	s.clock.Advance(time.Second)

	wantTurnedOn := fmt.Sprintf(`{"generation":%d,"spec":{"value":"on"}}`, on)
	if p := answered(t, "poll once the knob is on", ch); p.err != nil ||
		p.status != http.StatusOK || string(p.body) != wantTurnedOn {
		t.Errorf("GET knob?wait=on once the knob turned on: answered %d %s err %v, "+
			"want 200 at generation %d",
			p.status, p.body, p.err, on)
	}
}

// Stop answers a parked poll with its last read rather than waiting out
// its wait.
func TestStopAnswersParkedPoll(t *testing.T) {
	var srv *api.Server
	s := serveWith(t, as(entity.RoleViewer, false), func(v *api.Server) { srv = v })
	id := uuid.NewString()
	g := s.putKnob(t, id, "a", 0)
	base := s.clock.Pending()
	ch := s.poll(t.Context(), knobAt(id)+"?wait=30s")
	eventually(t, "the poll parks", func() bool { return s.clock.Pending() == base+1 })
	// The poll waits on the test clock, which nothing advances, so this
	// bounded wait is the assertion that Stop does not wait the poll out.
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := srv.Stop(ctx); err != nil {
		t.Errorf("Stop with a parked poll: %v, want nil", err)
	}

	wantA := fmt.Sprintf(`{"generation":%d,"spec":{"value":"a"}}`, g)
	if p := answered(t, "the parked poll on Stop", ch); p.err != nil ||
		p.status != http.StatusOK || string(p.body) != wantA {
		t.Errorf("parked poll on Stop: answered %d %s err %v, want 200 with its last read", p.status, p.body, p.err)
	}
}

// A node with no clock refuses a read that would park 503 unavailable.
func TestWaitWithNoClock(t *testing.T) {
	s := serve(t, as(entity.RoleViewer, false), func(d *api.Deps) { d.Clock = nil })
	p := answered(t, "GET knob?wait=5s with no clock", s.poll(t.Context(), knobAt(uuid.NewString())+"?wait=5s"))
	if p.err != nil || p.status != http.StatusServiceUnavailable || p.problem(t).Code != apiv1.CodeUnavailable {
		t.Errorf("GET knob?wait=5s with no clock: answered %d %s err %v, want 503 unavailable", p.status, p.body, p.err)
	}
}

// A first read that fails under ?wait= answers its error at once, never
// parking.
func TestWaitFirstReadFails(t *testing.T) {
	disk := newOnDisk(t)
	s := serve(t, as(entity.RoleViewer, false), disk.use)
	sched, err := sim.NewSchedule(1, nil, sim.Rule{Op: "*", Key: "*", Action: sim.FaultAction{Err: vfserr.ErrUnavailable}})
	if err != nil {
		t.Fatal(err)
	}
	disk.fault.SetFault(sched)
	base := s.clock.Pending()
	p := s.settle(t, "GET knob?wait=30s with the store faulted", s.poll(t.Context(), knobAt(uuid.NewString())+"?wait=30s"), base)
	if p.err != nil || p.status != http.StatusServiceUnavailable || p.problem(t).Code != apiv1.CodeUnavailable || s.clock.Pending() != base {
		t.Errorf("GET knob?wait=30s with the store faulted: answered %d %s err %v, %d waits on the clock; want 503 unavailable and %d waits", p.status, p.body, p.err, s.clock.Pending(), base)
	}
}

// A node with no store answers a read and a listing 503 unavailable, and
// one with no node statuses a listing.
func TestReadsWithNoStore(t *testing.T) {
	for _, tc := range []struct {
		name, path string
		edit       func(*api.Deps)
	}{
		{"a read with no store", knobAt(uuid.NewString()), func(d *api.Deps) { d.Store = nil }},
		{"a listing with no store", "/api/v1/tags", func(d *api.Deps) { d.Store = nil }},
		{"a listing with no node statuses", "/api/v1/tags", func(d *api.Deps) { d.Nodes = nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := serve(t, as(entity.RoleViewer, false), tc.edit)
			if r, err := s.send(t.Context(), http.MethodGet, tc.path, ""); err != nil || r.status != http.StatusServiceUnavailable || r.problem(t).Code != apiv1.CodeUnavailable {
				t.Errorf("%s: answered %d %s err %v, want 503 unavailable", tc.name, r.status, r.body, err)
			}
		})
	}
}

// A parked poll whose caller goes away ends its call.
func TestCancelledPollEnds(t *testing.T) {
	s := serve(t, as(entity.RoleViewer, false))
	id := uuid.NewString()
	base := s.clock.Pending()
	ctx, cancel := context.WithCancel(t.Context())
	ch := s.poll(ctx, knobAt(id)+"?wait=30s")
	eventually(t, "the poll parks", func() bool { return s.clock.Pending() == base+1 })
	cancel()
	if p := answered(t, "the cancelled poll", ch); !errors.Is(p.err, context.Canceled) {
		t.Fatalf("cancelled poll: answered %d %s err %v, want the client's cancellation", p.status, p.body, p.err)
	}
	eventually(t, "the cancelled poll's call ends", func() bool {
		for _, sp := range s.spans.Ended() {
			if sp.Name() == "GET /api/v1/knobs/{id}" {
				return true
			}
		}
		return false
	})
}

// A cursor naming a key outside its listing's range is refused, naming
// after; one inside it resumes there.
func TestCursorOutsideListing(t *testing.T) {
	s := serve(t, as(entity.RoleViewer, false))
	s.netgroups(t, "b", "d")
	cursor := func(key string) string {
		return base64.RawURLEncoding.EncodeToString(append([]byte{1}, key...))
	}
	for _, key := range []string{"0", api.TagsTo, "~"} {
		r := s.do(t, http.MethodGet, "/api/v1/tags?after="+cursor(key), "")
		if r.status != http.StatusBadRequest || r.problem(t).Field != "after" {
			t.Errorf("GET tags after %q: answered %d %s, want 400 naming after", key, r.status, r.body)
		}
	}
	if names, _ := s.tags(t, "?after="+cursor("b")); !slices.Equal(names, []string{"d"}) {
		t.Errorf("GET tags after b: %q, want [d]", names)
	}
}

// A page reads every registered node's status once, whatever its size, and
// each item's applied is computed from them: with three nodes more, each a
// record and a status, a page of one item and a page of fifty each scan six
// rows more, where a read per item would scan six more per item. A status
// whose node has no record, as a removed node leaves, counts in neither
// number.
func TestListingReadsNodeStatusesOncePerPage(t *testing.T) {
	db, err := badgerkv.Open(badgerkv.Options{NodeID: testNode})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("close the KV: %v", err)
		}
	})
	c := &kv.Counting{KV: db}
	if err := kvstore.Init(t.Context(), c, uuid.New()); err != nil {
		t.Fatal(err)
	}
	st, err := kvstore.Open(t.Context(), c)
	if err != nil {
		t.Fatal(err)
	}
	s := serve(t, as(entity.RoleViewer, false), func(d *api.Deps) { d.Store, d.Nodes = st.ControlPlane(), st.Nodes() })
	var names []string
	for i := range 60 {
		names = append(names, fmt.Sprintf("n%02d", i))
	}
	s.netgroups(t, names...)
	nodes := 0
	addNodes := func(n int) {
		for range n {
			id := entity.NodeID(uuid.New())
			if _, err := st.RaiseNodeEpoch(t.Context(), id); err != nil {
				t.Fatal(err)
			}
			if err := st.Nodes().PutNodeStatus(t.Context(), entity.NodeStatus{Node: id}); err != nil {
				t.Fatal(err)
			}
		}
		nodes += n
	}
	if err := st.Nodes().PutNodeStatus(t.Context(), entity.NodeStatus{Node: entity.NodeID(uuid.New())}); err != nil {
		t.Fatal(err)
	}
	scanned := func(q string) int {
		c.Take()
		r := s.do(t, http.MethodGet, "/api/v1/tags"+q, "")
		var p tagPage
		if err := json.Unmarshal(r.body, &p); r.status != http.StatusOK || err != nil {
			t.Fatalf("GET tags%s: answered %d %s", q, r.status, r.body)
		}
		for _, it := range p.Items {
			if want := (apiv1.Applied{Nodes: nodes, Of: nodes}); it.Applied != want {
				t.Errorf("GET tags%s: %s applied %+v, want %+v", q, it.Name, it.Applied, want)
			}
		}
		return c.Take().Scanned
	}
	addNodes(3)
	for _, q := range []string{"?limit=1", "?limit=50"} {
		before := scanned(q)
		addNodes(3)
		if got := scanned(q) - before; got != 6 {
			t.Errorf("GET tags%s: three nodes more scanned %d rows more, want 6, one read of them per page", q, got)
		}
	}
}

// Close answers a parked poll its last read at once, without the clock
// moving, returns once it has, and refuses a call after it 503 while the
// listener stays open.
func TestCloseReleasesParkedPollsAndRefusesCalls(t *testing.T) {
	var srv *api.Server
	s := serveWith(t, as(entity.RoleViewer, false), func(x *api.Server) { srv = x })
	id := uuid.NewString()
	g := s.putKnob(t, id, "a", 0)
	base := s.clock.Pending()

	ch := s.poll(t.Context(), knobAt(id)+"?wait=60s")
	eventually(t, "the poll parks", func() bool { return s.clock.Pending() == base+1 })
	closed := make(chan error, 1)
	go func() { closed <- srv.Close(t.Context()) }()

	want := fmt.Sprintf(`{"generation":%d,"spec":{"value":"a"}}`, g)
	if p := answered(t, "the parked poll once Close ran", ch); p.err != nil || p.status != http.StatusOK || string(p.body) != want {
		t.Errorf("the parked poll once Close ran: answered %d %s err %v, want 200 %s", p.status, p.body, p.err, want)
	}
	select {
	case err := <-closed:
		if err != nil {
			t.Errorf("Close: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Close: not returned within 10 s of its only call answering")
	}
	r := s.do(t, http.MethodGet, knobAt(id), "")
	if r.status != http.StatusServiceUnavailable || r.problem(t).Code != apiv1.CodeUnavailable {
		t.Errorf("a read after Close: answered %d %s, want 503 unavailable", r.status, r.body)
	}
}
