package node_test

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	dto "github.com/prometheus/client_model/go"

	iidentity "github.com/cubbit/dittofs/internal/identity"
	"github.com/cubbit/dittofs/internal/node"
	"github.com/cubbit/dittofs/internal/node/nodetest"
	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	merrs "github.com/cubbit/dittofs/pkg/metadata/errors"
	"github.com/cubbit/dittofs/pkg/metadata/kv"
	"github.com/cubbit/dittofs/pkg/metadata/kv/keys"
	"github.com/cubbit/dittofs/pkg/metadata/kv/kvtest"
	"github.com/cubbit/dittofs/pkg/node/apiv1"
	"github.com/cubbit/dittofs/pkg/sim"
	vfs "github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfserr"
)

// failSets fails every set of a key pattern matches with the store
// unreachable.
func failSets(pattern string) sim.Rule {
	return sim.Rule{Op: kvtest.OpSet, Key: pattern, Action: sim.FaultAction{Err: vfserr.ErrUnavailable}}
}

// §2.1, API writes only records, its fault half, and §6 audit's one commit:
// a share create answers 503 when the share's own key cannot be written,
// leaving no share and no applied audit record, the refusal audited in its
// own write; and answers 503 when the audit record's key cannot be written,
// leaving no share, as the change and its record commit together. Neither
// leaves a binding once the store answers again and the node has reconciled
// through every counter. Catches a handler that binds a share itself, and a
// change committed apart from its audit record.
func TestWiredShareCreateWithItsCommitFaulted(t *testing.T) {
	onBackends(t, func(t *testing.T, memory bool) {
		w := newWired(t, memory, nil)
		ns := w.apiNamespace(t, w.admin.token, w.apiStore(t, w.admin.token))
		caughtUp(t, w.h)
		shares, bound := w.shareIDs(t), boundShares(w.h)
		create := func(what, pattern string) {
			t.Helper()
			body := apiv1.NewShare{Spec: apiv1.ShareSpec{Name: "faulted", Path: "/faulted", Namespace: uuid.UUID(ns).String()}, ExportPolicy: exportPolicy}
			restore := w.faulting(t, failSets(pattern))
			r := w.send(t, http.MethodPost, "/api/v1/shares", w.operator.token, body, idemKey()...)
			restore()
			wantStatus(t, "POST /api/v1/shares with "+what+" faulted", r, http.StatusServiceUnavailable, apiv1.CodeUnavailable)
			if got := w.shareIDs(t); !slices.Equal(got, shares) {
				t.Errorf("shares listed after the create with %s faulted: %v, want %v, none created", what, got, shares)
			}
		}
		create("the share's key", "S‖*")
		create("the audit record's key", "AU‖*")

		outcomes := map[string]int{}
		for _, rec := range w.auditsBy(t, w.admin.token, w.operator.p) {
			if rq := requestOf(t, rec); rq.Method == http.MethodPost && rq.Path == "/api/v1/shares" {
				outcomes[rec.Outcome]++
			}
		}
		if want := map[string]int{"refused: unavailable": 1}; !maps.Equal(outcomes, want) {
			t.Errorf("audit records of the two faulted creates, by outcome: %v, want %v: the first refusal alone, the second's record unwritable", outcomes, want)
		}

		w.h.Node().Wake()
		caughtUp(t, w.h)
		if got := w.shareIDs(t); !slices.Equal(got, shares) {
			t.Errorf("shares listed after a full reconcile: %v, want %v", got, shares)
		}
		if got := boundShares(w.h); !slices.Equal(got, bound) {
			t.Errorf("shares bound after a full reconcile: %v, want %v, no binding for either faulted create", got, bound)
		}
	})
}

// §2.2 order, its API clause: an operation readable before Stop reads
// through the API once reconcile stopped, once the adapters stopped and
// while the API's own stop is waited on; once the API stopped, step 3's
// first half, the same read is refused 503 while the runner's and
// identity's stops are waited on, so no call reaches either once it has
// stopped, and the health row still answers. Catches an API that stops
// before the drain it reports, or after the parts its calls reach.
func TestWiredAPIStopsAcceptingCallsAtStopStep3(t *testing.T) {
	onBackends(t, func(t *testing.T, memory bool) {
		type probed struct{ op, health int }
		var (
			mu    sync.Mutex
			read  = map[string]probed{}
			probe func() probed
		)
		steps := []string{"stop reconcile", "stop adapters", "wait api", "stop api", "wait runner", "wait identity"}
		stepped := func(_ *node.Node, step string) {
			mu.Lock()
			p := probe
			mu.Unlock()
			if p != nil && slices.Contains(steps, step) {
				got := p()
				mu.Lock()
				read[step] = got
				mu.Unlock()
			}
		}
		w := newWired(t, memory, node.NewStepping(stepped))
		op := entity.Operation{ID: entity.OperationID(uuid.New()), Kind: string(apiv1.OpUserDelete),
			Target: entity.ResourceRef{Kind: entity.ResourceUser, ID: make([]byte, len(entity.PrincipalID{}))}, State: entity.OpPending}
		if _, err := w.h.Store().ControlPlane().PutOperation(t.Context(), op, 0); err != nil {
			t.Fatalf("create the operation: %v", err)
		}
		path := "/api/v1/operations/" + uuid.UUID(op.ID).String()
		if r := w.send(t, http.MethodGet, path, w.viewer.token, nil); r.status != http.StatusOK {
			t.Fatalf("GET the operation before Stop: answered %d %s, want 200", r.status, r.body)
		}
		status := func(path string) int {
			r, err := w.try(t.Context(), http.MethodGet, path, w.viewer.token, nil)
			if err != nil {
				return 0
			}
			return r.status
		}
		mu.Lock()
		probe = func() probed { return probed{status(path), status("/api/v1/health")} }
		mu.Unlock()
		if err := w.h.Node().Stop(t.Context()); err != nil {
			t.Fatalf("Stop: %v", err)
		}
		mu.Lock()
		defer mu.Unlock()
		for i, step := range steps {
			want := http.StatusOK
			if i >= slices.Index(steps, "stop api") {
				want = http.StatusServiceUnavailable
			}
			got, ok := read[step]
			switch {
			case !ok:
				t.Errorf("no probe at %s, want one", step)
			case got.op != want:
				t.Errorf("GET the operation at %s: answered %d, want %d", step, got.op, want)
			case got.health != http.StatusOK:
				t.Errorf("GET /api/v1/health at %s: answered %d, want 200 until the listeners close", step, got.health)
			}
		}
	})
}

// §2.5 health, its API clause: GET /api/v1/health without a token answers
// 401, while a viewer reads it. Catches grace state or names leaked to an
// anonymous caller.
func TestWiredHealthNeedsAToken(t *testing.T) {
	onBackends(t, func(t *testing.T, memory bool) {
		w := newWired(t, memory, nil)
		wantStatus(t, "GET /api/v1/health without a token", w.send(t, http.MethodGet, "/api/v1/health", "", nil), http.StatusUnauthorized, apiv1.CodeUnauthenticated)
		if r := w.send(t, http.MethodGet, "/api/v1/health", w.viewer.token, nil); r.status != http.StatusOK {
			t.Errorf("GET /api/v1/health as a viewer: answered %d %s, want 200", r.status, r.body)
		}
	})
}

// §8.1, a record the node refuses to build, through the API: a share whose
// namespace names a remote store no setting configures is committed, and its
// status read through the API counts the node refusing it and applying it
// nowhere. Catches a 201 with the failure only in a log.
func TestWiredRefusedShareReadsRefused(t *testing.T) {
	onBackends(t, func(t *testing.T, memory bool) {
		var ch <-chan statusTurn
		w := newWired(t, memory, func(cfg node.Config) (*node.Node, error) {
			n, err := node.New(cfg)
			if err == nil {
				turns := make(chan statusTurn, 1024)
				n.OnStatus(func(s entity.NodeStatus, wrote bool) { offer(turns, statusTurn{s, wrote}) })
				ch = turns
			}
			return n, err
		})
		// decision: the share and its namespace are written through the
		// store, as the API's namespace create refuses a store no setting
		// configures, which is the refusal this row reads. Kept while the
		// API refuses it, which it always should.
		sh := createShare(t, w.h, "nowhere", storeB)
		// The pass that refuses the share can outlast many status turns on
		// a loaded host, so wait for reconcile to pass the share's position
		// first, then drop the turns that wait released.
		caughtUp(t, w.h)
		drain(ch)
		// The API counts a node's refusal once the node's status has reached
		// the share's position and lists it refused: the turn that holds both
		// has committed it, or carries an earlier commit equal to it.
		turnAt(t, w.h, ch, "refusing share nowhere", func(tr statusTurn) bool {
			return tr.s.ShareList >= sh.Position && slices.ContainsFunc(tr.s.Refused, func(r entity.RefusedRecord) bool {
				return r.Record.Kind == entity.ResourceShare && entity.ShareID(r.Record.ID) == sh.ID
			})
		})
		path := "/api/v1/shares/" + sh.ID.String()
		var got apiv1.Share
		if r := w.send(t, http.MethodGet, path, w.viewer.token, nil); r.status != http.StatusOK || json.Unmarshal(r.body, &got) != nil {
			t.Fatalf("GET the refused share: answered %d %s, want 200", r.status, r.body)
		}
		if got.Status.Refused != 1 || got.Status.Applied == nil || got.Status.Applied.Nodes != 0 || got.Status.Applied.Of != 1 {
			t.Errorf("the refused share's status: refused %d, applied %+v; want refused by 1, applied on 0 of 1", got.Status.Refused, got.Status.Applied)
		}
	})
}

// healthBehind reports whether GET /api/v1/health, read as c, names
// config_generation_behind of the settings counter.
func (w *wired) healthBehind(t *testing.T, c account) bool {
	t.Helper()
	r := w.send(t, http.MethodGet, "/api/v1/health", c.token, nil)
	var h apiv1.Health
	if r.status != http.StatusOK || json.Unmarshal(r.body, &h) != nil {
		t.Fatalf("GET /api/v1/health: answered %d %s, want 200", r.status, r.body)
	}
	return slices.ContainsFunc(h.Conditions, func(c apiv1.Condition) bool {
		return c.Name == "config_generation_behind" && c.Subject == "settings"
	})
}

// The condition a node behind raises reaches an admin through
// /api/v1/health: config_generation_behind of the settings counter is named
// while the frozen node lags, and cleared once it catches up. When it is
// raised is TestStatusRaisesBehindOnAFrozenApply's. Catches a condition never
// raised or never cleared through the API.
func TestWiredBehindReadThroughHealth(t *testing.T) {
	onBackends(t, func(t *testing.T, memory bool) {
		// Only a pass that read past the settings counter as it stood
		// before the change is held: one a store watch starts before the
		// change commits goes on with the old counters.
		var frozen atomic.Bool
		var past uint64
		reached, release := make(chan metadata.Counters, 1), make(chan struct{})
		w := newWired(t, memory, node.NewPausing(func(c metadata.Counters) {
			if frozen.Load() && c.Settings > past {
				reached <- c
				<-release
			}
		}))
		defer func() {
			if frozen.Swap(false) {
				close(release)
			}
		}()
		caughtUp(t, w.h)
		if w.healthBehind(t, w.admin) {
			t.Fatal("config_generation_behind named before any change")
		}

		past = counters(t, w.h).Settings
		frozen.Store(true)
		// decision: the change is written through the store, as another
		// node's write: the API's own write waits for this node, frozen
		// here, to apply it. Kept until a second node writes it.
		configure(t, w.h, storeA)
		want := counters(t, w.h).Settings
		w.h.Node().Wake()
		if c := awaitRead(t, reached); c.Settings != want {
			t.Fatalf("frozen pass read settings %d, want the change at %d", c.Settings, want)
		}
		w.h.Clock().Advance(time.Minute)
		if !w.healthBehind(t, w.admin) {
			t.Error("config_generation_behind not named while the node lags by a minute")
		}

		frozen.Store(false)
		close(release)
		caughtUp(t, w.h)
		if w.healthBehind(t, w.admin) {
			t.Error("config_generation_behind still named once the node caught up")
		}
	})
}

// §5.2 roles, its secret clause: an operator cannot reach the admin's
// password or the signing key through any route that writes a secret or the
// admin's record. Its PATCH, PUT, DELETE and :set-password of the admin,
// under the admin's own ETag, answer 404, as the admin is hidden from it; its
// token creation for the admin and its keytab write are refused; its own
// store credential write and its password change carrying the admin's
// password reach only what it holds. After them the admin's record, its
// password's version and the signing key's version are unchanged, and the
// admin signs in with its password. Catches a privileged credential replaced
// through a secret write, and an account with a role an operator may edit.
func TestWiredOperatorReachesNoAdminCredential(t *testing.T) {
	onBackends(t, func(t *testing.T, memory bool) {
		w := newWired(t, memory, nil)
		// Seeded by its endpoint as the API writes it, so the API sees a
		// store: under a bare key the credential's PUT answers 404 to every
		// role, and its row could not fail.
		configureJSON(t, w.h, storeA)
		in, err := w.h.Store().Installation(t.Context())
		if err != nil {
			t.Fatalf("read the installation: %v", err)
		}
		before := w.stored(t, w.admin.p)
		password, signing := versionOf(t, w.authNode, before.Password), versionOf(t, w.authNode, in.SigningKey)
		admin := userPath(w.admin.p)
		get := w.send(t, http.MethodGet, admin, w.admin.token, nil)
		var spec apiv1.User
		if get.status != http.StatusOK || json.Unmarshal(get.body, &spec) != nil {
			t.Fatalf("GET the admin as the admin: answered %d %s, want 200", get.status, get.body)
		}
		tag := get.header.Get("ETag")
		hidden := []struct {
			method, path string
			body         any
			hdr          []string
		}{
			{http.MethodPatch, admin, json.RawMessage(`{"spec":{"disabled":true,"email":"taken@example.com"}}`), []string{"If-Match", tag}},
			{http.MethodPut, admin, map[string]any{"spec": apiv1.UserSpec{Name: spec.Spec.Name, Role: spec.Spec.Role, Disabled: true}}, []string{"If-Match", tag}},
			{http.MethodDelete, admin, nil, append([]string{"If-Match", tag}, idemKey()...)},
			{http.MethodPost, admin + ":set-password", apiv1.SetPassword{Password: "taken over"}, nil},
		}
		for _, c := range hidden {
			wantStatus(t, "the operator's "+c.method+" "+c.path, w.send(t, c.method, c.path, w.operator.token, c.body, c.hdr...), http.StatusNotFound, codeNotFound)
		}
		// Each body is one the route accepts from an admin, so only the
		// operator's role refuses it: the admin's tokens are hidden from it, as
		// the admin's record is, and the keytab's PUT is an admin's. The
		// settings table's per-key role refuses the keytab to an operator too,
		// naming the key; the route refuses it first, naming none, and this row
		// holds the route's check.
		for _, c := range []struct {
			method, path string
			body         any
			hdr          []string
			status       int
			code         apiv1.Code
		}{
			{http.MethodPost, admin + "/api-tokens", apiv1.APITokenSpec{Expires: w.h.Clock().Now().Add(time.Hour)}, nil, http.StatusNotFound, codeNotFound},
			{http.MethodPut, "/api/v1/installation/keytab", map[string]any{"spec": map[string]any{"value": keytabOf(t, "cifs/nas.ad.example")}}, []string{"If-None-Match", "*"}, http.StatusForbidden, apiv1.CodeForbidden},
		} {
			r := w.send(t, c.method, c.path, w.operator.token, c.body, c.hdr...)
			wantStatus(t, "the operator's "+c.method+" "+c.path, r, c.status, c.code)
			if p := r.problem(t); p.Field != "" {
				t.Errorf("the operator's %s %s: refused naming %s, want the route's refusal, naming no field", c.method, c.path, p.Field)
			}
		}
		// An operator holds these routes. The store credential's PUT passes
		// the operator's role and is refused today by the store's capability
		// check, 409 unproven as the error table answers it, so the row fails
		// the day the role refuses it or the write applies, and then needs a
		// write that does. The password change is an operator's own,
		// with its current password: it applies, to that operator's record,
		// and the versions below show it reached nothing else.
		wantStatus(t, "the operator's PUT of a store credential", w.send(t, http.MethodPut, "/api/v1/stores/"+uuid.UUID(storeA).String()+"/credential", w.operator.token,
			map[string]any{"spec": apiv1.CredentialSpec{Value: []byte(`{"access_key_id":"AKIDFAKE","secret_access_key":"taken over"}`)}}, "If-None-Match", "*"), http.StatusConflict, "unproven")
		const opPassword = "the operator's password"
		op := w.h.Account(t, "changing-operator", opPassword, entity.RoleOperator)
		opBefore := versionOf(t, w.authNode, w.stored(t, op).Password)
		if r := w.send(t, http.MethodPost, "/api/v1/auth/password", w.tokens(t, "changing-operator", opPassword).Access, apiv1.PasswordChange{Current: opPassword, New: "taken over"}); r.status != http.StatusOK {
			t.Errorf("the operator's change of its own password: answered %d %s, want 200", r.status, r.body)
		}
		if got := versionOf(t, w.authNode, w.stored(t, op).Password); got == opBefore {
			t.Errorf("the operator's password version after its change: %d, want it changed from %d", got, opBefore)
		}

		after := w.stored(t, w.admin.p)
		if after.Disabled != before.Disabled || after.Email != before.Email || after.Generation != before.Generation {
			t.Errorf("the admin after the operator's writes: disabled %v, email %q, generation %d; want %v, %q, %d unchanged",
				after.Disabled, after.Email, after.Generation, before.Disabled, before.Email, before.Generation)
		}
		if got := versionOf(t, w.authNode, after.Password); got != password {
			t.Errorf("the admin's password version after the operator's writes: %d, want %d", got, password)
		}
		if got := versionOf(t, w.authNode, in.SigningKey); got != signing {
			t.Errorf("the signing key's version after the operator's writes: %d, want %d", got, signing)
		}
		w.tokens(t, "admin", adminPassword)
	})
}

// throttled is a node whose API listens where set leaves its bootstrap's
// listen and socket, holding five viewer accounts, user0 to user4, each with
// its own password.
func throttled(t *testing.T, memory bool, set func(cfg *node.Config)) (*nodetest.Harness, []entity.Principal) {
	t.Helper()
	opts := []nodetest.Option{nodetest.WithNew(func(cfg node.Config) (*node.Node, error) {
		set(&cfg)
		return node.New(cfg)
	})}
	if memory {
		opts = append(opts, nodetest.InMemory())
	}
	h := nodetest.New(t, opts...)
	var ps []entity.Principal
	for i := range 5 {
		ps = append(ps, h.Account(t, accountName(i), accountName(i)+"'s password", entity.RoleViewer))
	}
	started(t, h)
	return h, ps
}

func accountName(i int) string { return "user" + strconv.Itoa(i) }

// signInVia signs name in with password through c at base, and returns the
// status it answered.
func signInVia(t *testing.T, c *http.Client, base, name, password string) int {
	t.Helper()
	b, _ := json.Marshal(apiv1.SignIn{Name: name, Password: password})
	resp, err := c.Post(base+"/api/v1/auth/sign-in", "application/json", strings.NewReader(string(b)))
	if err != nil {
		t.Fatalf("sign %s in at %s: %v", name, base, err)
	}
	_ = resp.Body.Close()
	return resp.StatusCode
}

// fromAddr is a client whose connections leave from local.
func fromAddr(local net.IP) *http.Client {
	d := &net.Dialer{LocalAddr: &net.TCPAddr{IP: local}}
	return &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{DisableKeepAlives: true, DialContext: d.DialContext}}
}

// sprayed fails a sign-in for each of the five accounts through c at base,
// each answered 401, and then signs user0 in with its own password, returning
// what that sixth attempt answered.
func sprayed(t *testing.T, c *http.Client, base string) int {
	t.Helper()
	for i := range 5 {
		if got := signInVia(t, c, base, accountName(i), "wrong"); got != http.StatusUnauthorized {
			t.Fatalf("failed sign-in %d, for %s: answered %d, want 401", i+1, accountName(i), got)
		}
	}
	return signInVia(t, c, base, accountName(0), accountName(0)+"'s password")
}

// dialsFrom reports whether a connection can leave from local for a listener
// on 127.0.0.1.
func dialsFrom(t *testing.T, local net.IP) bool {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	c, err := (&net.Dialer{LocalAddr: &net.TCPAddr{IP: local}, Timeout: 5 * time.Second}).Dial("tcp", l.Addr().String())
	if err != nil {
		return false
	}
	_ = c.Close()
	return true
}

// §5.3 throttling, its loopback and local-socket clauses, through the
// node's own listeners: five failed sign-ins for five accounts from
// 127.0.0.6, from ::1, and from 127.0.0.1 each make the sixth from that
// source answer 429, a loopback address being a source like any other; five
// for one account through the local socket leave the sixth checked, and
// write no source or pair count. Catches a listener that loses the caller's
// address.
//
// decision: ::ffff:127.0.0.1 is not sprayed apart from 127.0.0.1. On a
// listener of both families the platform hands the node an IPv4 peer as
// 127.0.0.1 whatever spelling the client dialled, so no client here can make
// the node see the mapped spelling; entity.SourceKey's own test holds the
// two spellings to one source. Withdraw this if the node ever reads a peer
// address the platform has not already unmapped.
func TestWiredLoopbackSignInsThrottled(t *testing.T) {
	onBackends(t, func(t *testing.T, memory bool) {
		t.Run("127.0.0.6", func(t *testing.T) {
			if !dialsFrom(t, net.ParseIP("127.0.0.6")) {
				t.Skip("this host does not route 127.0.0.6 to loopback; on macOS, sudo ifconfig lo0 alias 127.0.0.6")
			}
			h, _ := throttled(t, memory, func(*node.Config) {})
			addr, _ := h.Node().Addrs()
			if got := sprayed(t, fromAddr(net.ParseIP("127.0.0.6")), "http://"+addr); got != http.StatusTooManyRequests {
				t.Errorf("the sixth sign-in from 127.0.0.6: answered %d, want 429", got)
			}
		})
		t.Run("::1", func(t *testing.T) {
			l, err := net.Listen("tcp", "[::1]:0")
			if err != nil {
				t.Skipf("this host has no IPv6 loopback to listen on: %v", err)
			}
			_ = l.Close()
			h, _ := throttled(t, memory, func(cfg *node.Config) { cfg.Bootstrap.API.Listen = []string{"[::1]:0"} })
			addr, _ := h.Node().Addrs()
			if got := sprayed(t, fromAddr(nil), "http://"+addr); got != http.StatusTooManyRequests {
				t.Errorf("the sixth sign-in from ::1: answered %d, want 429", got)
			}
		})
		t.Run("127.0.0.1", func(t *testing.T) {
			h, _ := throttled(t, memory, func(*node.Config) {})
			addr, _ := h.Node().Addrs()
			if got := sprayed(t, fromAddr(nil), "http://"+addr); got != http.StatusTooManyRequests {
				t.Errorf("the sixth sign-in from 127.0.0.1: answered %d, want 429", got)
			}
		})
		t.Run("local socket", func(t *testing.T) {
			// decision: the socket's directory is made outside t.TempDir(),
			// against the rule that a test writes only under it, because a
			// socket's path is capped near 104 bytes on some hosts and a
			// subtest's t.TempDir() can pass that. The cleanup below removes
			// it. Withdraw it if t.TempDir() paths come under the cap.
			dir, err := os.MkdirTemp("", "dfs")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.RemoveAll(dir) })
			path := filepath.Join(dir, "api.sock")
			var raw kv.KV
			_, ps := throttled(t, memory, func(cfg *node.Config) { cfg.Bootstrap.API.Socket = path; raw = cfg.KV })
			// Every sign-in count row, whatever source it names, against want:
			// the socket writes no source's count or pair, under any address.
			counted := func(when string, want ...[]byte) {
				t.Helper()
				got := slices.Sorted(maps.Keys(rawRows(t, raw, []byte{keys.KindSF})))
				var wants []string
				for _, k := range want {
					wants = append(wants, string(k))
				}
				if !slices.Equal(got, wants) {
					t.Errorf("sign-in count rows %s: %x, want %x", when, got, wants)
				}
			}
			c := &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{DisableKeepAlives: true,
				DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
					return (&net.Dialer{}).DialContext(ctx, "unix", path)
				}}}
			for i := range 5 {
				if got := signInVia(t, c, "http://node", accountName(0), "wrong"); got != http.StatusUnauthorized {
					t.Fatalf("failed sign-in %d on the socket: answered %d, want 401", i+1, got)
				}
			}
			counted("after five failures on the socket", keys.ID([]byte{keys.KindSF, keys.SFAccount}, ps[0].ID[:]))
			if got := signInVia(t, c, "http://node", accountName(0), accountName(0)+"'s password"); got != http.StatusOK {
				t.Errorf("the sixth sign-in on the socket, with the password: answered %d, want 200, checked", got)
			}
			counted("after the sixth sign-in on the socket")
		})
	})
}

// storeCodes answers each of the metadata store's error codes, as §4.7's
// table answers them: its status and its code.
var storeCodes = map[merrs.ErrorCode]struct {
	status int
	code   string
}{
	merrs.ErrNotFound: {404, "not_found"}, merrs.ErrAccessDenied: {403, "access_denied"}, merrs.ErrAuthRequired: {403, "auth_required"},
	merrs.ErrPermissionDenied: {403, "permission_denied"}, merrs.ErrAlreadyExists: {409, "already_exists"}, merrs.ErrNotEmpty: {409, "not_empty"},
	merrs.ErrIsDirectory: {400, "is_directory"}, merrs.ErrNotDirectory: {400, "not_directory"}, merrs.ErrInvalidArgument: {400, "invalid_argument"},
	merrs.ErrIOError: {500, "io_error"}, merrs.ErrNoSpace: {409, "no_space"}, merrs.ErrQuotaExceeded: {409, "quota_exceeded"},
	merrs.ErrReadOnly: {409, "read_only"}, merrs.ErrNotSupported: {400, "not_supported"}, merrs.ErrInvalidHandle: {400, "invalid_handle"},
	merrs.ErrStaleHandle: {409, "stale_handle"}, merrs.ErrLocked: {409, "locked"},
	merrs.ErrPrivilegeRequired: {403, "privilege_required"}, merrs.ErrNameTooLong: {400, "name_too_long"}, merrs.ErrDeadlock: {409, "deadlock"},
	merrs.ErrGracePeriod: {503, "grace_period"}, merrs.ErrLockConflict: {409, "lock_conflict"},
	merrs.ErrConflict: {409, "conflict"}, merrs.ErrCrossShare: {400, "cross_share"},
}

// §4.7 error table, and §8.1's store-unreachable row, through the API of a
// wired node: each value of the API's own set and of the components' sets
// that a call can provoke here answers its status and code; each error of
// the metadata store's own seam, the KV's errors and the store's codes,
// injected on the store's reads of one share, answers its own as that
// share's GET, a 503 among them with Retry-After, the store unreachable
// (vfserr.ErrUnavailable) answering 503 unavailable; and after them all
// api_unmapped_errors_total is 0. Catches an error with no row, and a store
// failure answered as anything but itself.
//
// decision: some values are neither provoked nor injected here. The
// filesystem's and the engine's errors (vfserr's file-operation values, the
// entity errors of the file tree) are raised by components this node's API
// reaches through no route; of the settings table's refusals, unknown_key
// is reached here and wrong_scope by the node's own setting rows, while
// required, bound_setting, secret_ref, newer_schema and format_version wait
// for a section of the node's table that raises them; of the secret provider's,
// only the store's unproven is reached; joined needs
// a joined installation; managed and not_a_copy are raised by no route yet;
// a KV conflict reaches no caller bare, and only contention makes one. Each
// is answered by the problem table, which the API's own test holds total; a
// fault seam per component on node.Config is what would reach them here.
// Withdraw an entry once a route or a seam on this node raises it.
func TestWiredErrorTable(t *testing.T) {
	onBackends(t, func(t *testing.T, memory bool) {
		w := newWired(t, memory, nil)
		sh := w.apiShare(t, w.admin.token, "a", w.apiStore(t, w.admin.token))
		share := "/api/v1/shares/" + sh.ID.String()
		op, admin, viewer := w.operator.token, w.admin.token, w.viewer.token

		// The provoked rows run in order: each may set up the next.
		r := w.send(t, http.MethodPost, "/api/v1/users", admin, map[string]any{"spec": apiv1.UserSpec{Name: "gina"}}, "Idempotency-Key", "gina")
		if r.status != http.StatusCreated {
			t.Fatalf("create gina: answered %d %s, want 201", r.status, r.body)
		}
		gina, _ := entity.ParsePrincipalID(strings.TrimPrefix(r.header.Get("Location"), "/api/v1/users/"))
		pending := entity.Operation{ID: entity.OperationID(uuid.New()), Kind: string(apiv1.OpUserDelete),
			Target: entity.ResourceRef{Kind: entity.ResourceUser, ID: gina[:]}, State: entity.OpRunning}
		if _, err := w.h.Store().ControlPlane().PutOperation(t.Context(), pending, 0); err != nil {
			t.Fatalf("put a running deletion of gina: %v", err)
		}
		// decision: the running deletion and the machine are written
		// through the store, as no route makes either: a route's deletion
		// is the runner's to move, and a machine comes only from a domain
		// join. Kept until a route makes them.
		machine := entity.Principal{Kind: entity.PrincipalMachine, ID: entity.NewPrincipalID()}
		if _, err := w.h.Store().ControlPlane().PutUser(t.Context(), entity.User{Principal: machine, IDs: entity.ProtocolIDs{{Scheme: entity.SchemeKerberos, Value: "host/m.example.com@EXAMPLE.COM"}}}, 0, entity.Alloc{}); err != nil {
			t.Fatalf("put the machine: %v", err)
		}
		changer := w.h.Account(t, "hank", "hank's password", entity.RoleViewer)
		w.change(t, changer, func(tx entity.ControlPlaneTx, u *entity.User) error {
			u.MustChange = true
			_, err := tx.PutUser(*u, u.Generation, entity.Alloc{})
			return err
		})
		hank := w.tokens(t, "hank", "hank's password").Access
		etag := func(path string) string { return w.send(t, http.MethodGet, path, admin, nil).header.Get("ETag") }
		adminPath := userPath(w.admin.p)
		opPath := "/api/v1/operations/" + uuid.UUID(pending.ID).String()
		grant := share + "/grants/" + uuid.UUID(machine.ID).String()

		for _, c := range []struct {
			what   string
			send   func() authReply
			status int
			code   apiv1.Code
		}{
			{"no token", func() authReply { return w.send(t, http.MethodGet, "/api/v1/shares", "", nil) }, 401, apiv1.CodeUnauthenticated},
			{"a viewer's share create", func() authReply {
				return w.send(t, http.MethodPost, "/api/v1/shares", viewer, nil, idemKey()...)
			}, 403, apiv1.CodeForbidden},
			{"a share that does not exist", func() authReply { return w.send(t, http.MethodGet, "/api/v1/shares/"+uuid.NewString(), viewer, nil) }, 404, "not_found"},
			{"an unknown field", func() authReply {
				return w.send(t, http.MethodPost, "/api/v1/groups", op, json.RawMessage(`{"bogus":1}`), idemKey()...)
			}, 400, "invalid"},
			{"a PATCH with no If-Match", func() authReply {
				return w.send(t, http.MethodPatch, share, op, json.RawMessage(`{"spec":{}}`))
			}, 428, apiv1.CodePreconditionRequired},
			{"a PATCH under a stale If-Match", func() authReply {
				return w.send(t, http.MethodPatch, share, op, json.RawMessage(`{"spec":{}}`), "If-Match", `"999999"`)
			}, 412, apiv1.CodeGenerationMismatch},
			{"a key reused with another body", func() authReply {
				return w.send(t, http.MethodPost, "/api/v1/users", admin, map[string]any{"spec": apiv1.UserSpec{Name: "ivan"}}, "Idempotency-Key", "gina")
			}, 422, apiv1.CodeIdempotencyMismatch},
			{"a cancel", func() authReply {
				return w.send(t, http.MethodPost, opPath+":cancel", admin, nil, idemKey()...)
			}, 409, apiv1.CodeNotCancellable},
			{"a delete of a user whose deletion runs", func() authReply {
				p := "/api/v1/users/" + uuid.UUID(gina).String()
				return w.send(t, http.MethodDelete, p, op, nil, append([]string{"If-Match", etag(p)}, idemKey()...)...)
			}, 409, apiv1.CodeOperationRunning},
			{"the last admin deleted", func() authReply {
				return w.send(t, http.MethodDelete, adminPath, admin, nil, append([]string{"If-Match", etag(adminPath)}, idemKey()...)...)
			}, 409, apiv1.CodeLastAdmin},
			{"a machine granted", func() authReply {
				return w.send(t, http.MethodPut, grant, op, json.RawMessage(`{"spec":{"access":"read"}}`), "If-None-Match", "*")
			}, 400, "invalid"},
			{"a call before the password changes", func() authReply { return w.send(t, http.MethodGet, "/api/v1/shares", hank, nil) }, 403, apiv1.CodePasswordChangeRequired},
			{"a setting no section reads", func() authReply {
				return w.send(t, http.MethodPut, "/api/v1/settings/gc.schedule", admin, json.RawMessage(`{"spec":{"value":"weekly"}}`), "If-None-Match", "*")
			}, 400, "unknown_key"},
			{"a store's first credential, its capability unchecked", func() authReply {
				configureJSON(t, w.h, storeD)
				return w.send(t, http.MethodPut, "/api/v1/stores/"+uuid.UUID(storeD).String()+"/credential", admin,
					map[string]any{"spec": apiv1.CredentialSpec{Value: []byte(`{"access_key_id":"AKIDFAKE","secret_access_key":"a credential"}`)}}, "If-None-Match", "*")
			}, 409, "unproven"},
		} {
			wantStatus(t, c.what, c.send(), c.status, c.code)
		}
		if _, found, err := w.h.Store().ControlPlane().ShareGrant(t.Context(), sh.ID, machine); err != nil || found {
			t.Errorf("the machine's grant after its refused PUT: found %v (%v), want none written", found, err)
		}

		// Every call on a key naming the share fails with err, as keys.Describe
		// names an ID by its first four bytes.
		id := "*" + hex.EncodeToString(sh.ID[:4]) + "*"
		inject := func(what string, err error, status int, code apiv1.Code) {
			t.Helper()
			restore := w.faulting(t, sim.Rule{Op: "*", Key: id, Action: sim.FaultAction{Err: err}})
			r := w.send(t, http.MethodGet, share, viewer, nil)
			restore()
			what = "GET a share with its read failing " + what
			wantStatus(t, what, r, status, code)
			if status == http.StatusServiceUnavailable && r.header.Get("Retry-After") == "" {
				t.Errorf("%s: answered 503 with no Retry-After", what)
			}
		}
		for c := merrs.ErrorCode(1); !strings.HasPrefix(c.String(), "Unknown("); c++ {
			want, ok := storeCodes[c]
			if !ok {
				t.Errorf("store code %v: no row in the test's table", c)
				continue
			}
			inject(c.String(), &merrs.StoreError{Code: c, Message: "injected"}, want.status, apiv1.Code(want.code))
		}
		for _, c := range []struct {
			err    error
			status int
			code   apiv1.Code
		}{
			{kv.ErrNotFound, 404, "not_found"}, {kv.ErrTooLarge, 400, "too_large"}, {kv.ErrUncommittedVersion, 500, "uncommitted_version"},
			{kv.ErrClosed, 503, "closed"}, {vfserr.ErrUnavailable, 503, apiv1.CodeUnavailable},
			{context.DeadlineExceeded, 503, apiv1.CodeUnavailable}, {context.Canceled, 503, apiv1.CodeUnavailable},
		} {
			inject(c.err.Error(), c.err, c.status, c.code)
		}
		if r := w.send(t, http.MethodGet, share, viewer, nil); r.status != http.StatusOK {
			t.Errorf("GET the share once the store answers: %d %s, want 200", r.status, r.body)
		}

		// Five failed sign-ins from this address for one account throttle the
		// next, so this row runs last.
		w.h.Account(t, "jo", "jo's password", entity.RoleViewer)
		var last authReply
		for range 6 {
			last = w.signIn(t, "jo", "wrong")
		}
		wantStatus(t, "a sign-in past its wait", last, http.StatusTooManyRequests, apiv1.CodeThrottled)

		if n := series(t, w.h, "dittofs_api_unmapped_errors_total", ""); n != 0 {
			t.Errorf("dittofs_api_unmapped_errors_total after the error table: %v, want 0", n)
		}
	})
}

// gate is a fault's clock whose every wait ends when the gate is closed,
// whenever it was asked for.
type gate chan struct{}

func (g gate) After(time.Duration) <-chan struct{} { return g }

// §8.1's store-unreachable row for a store that hangs rather than fails,
// through the API of a wired node: with the store's reads of one share held
// where no context reaches them, the share's GET answers 503 unavailable
// with Retry-After once the call's bound has passed on the node's clock, and
// the share reads again once the store lets its calls go. Catches a call
// that waits on a dead store for as long as the store keeps it.
func TestWiredHungStoreAnswersWithinTheBound(t *testing.T) {
	onBackends(t, func(t *testing.T, memory bool) {
		w := newWired(t, memory, nil)
		sh := addShare(t, w.h)
		share := "/api/v1/shares/" + sh.ID.String()

		// The fault's delay waits on a gate of its own, so the node's clock
		// passing the bound does not let a read go. The API's call and reconcile
		// both read the share, and either can take the schedule before
		// release drops it yet ask for its wait only after: a gate stays open
		// once released, where a clock advanced past such a wait would hold
		// it, and Stop with it, for good.
		held := gate(make(chan struct{}))
		sched, err := sim.NewSchedule(1, held, sim.Rule{Op: "*", Key: "*" + hex.EncodeToString(sh.ID[:4]) + "*", Action: sim.FaultAction{Delay: time.Hour}})
		if err != nil {
			t.Fatalf("fault schedule: %v", err)
		}
		release := sync.OnceFunc(func() {
			w.fault.SetFault(nil)
			close(held)
		})
		t.Cleanup(release)
		w.fault.SetFault(sched)
		// The bound is 8 s, under the API listener's 10 s write timeout, and
		// no other wait of the node's is that long.
		armed := w.h.Clock().Armed(8 * time.Second)
		got := make(chan authReply, 1)
		go func() {
			r, err := w.try(t.Context(), http.MethodGet, share, w.viewer.token, nil)
			if err != nil {
				r = authReply{body: []byte(err.Error())}
			}
			got <- r
		}()
		select {
		case <-armed:
		case <-time.After(10 * time.Second):
			t.Fatal("GET a share with its read held: the call armed no bound of 8 s on the node's clock")
		}
		w.h.Clock().Advance(8 * time.Second)
		var r authReply
		select {
		case r = <-got:
		// No clock reaches a call that never answers, so this bounded wait
		// is the assertion.
		case <-time.After(10 * time.Second):
			t.Fatal("GET a share with its read held: no answer once 8 s passed on the node's clock, want 503 unavailable")
		}
		wantStatus(t, "GET a share with its read held", r, http.StatusServiceUnavailable, apiv1.CodeUnavailable)
		if got := r.header.Get("Retry-After"); got != "1" {
			t.Errorf("GET a share with its read held: Retry-After %q, want 1", got)
		}

		release()
		wait(t, "the held call to give its slot back once the store let it go", func() bool {
			return series(t, w.h, "dittofs_api_calls_in_flight", "") == 0
		})
		if r := w.send(t, http.MethodGet, share, w.viewer.token, nil); r.status != http.StatusOK {
			t.Errorf("GET the share once the store answers: %d %s, want 200", r.status, r.body)
		}
		if n := series(t, w.h, "dittofs_api_unmapped_errors_total", ""); n != 0 {
			t.Errorf("dittofs_api_unmapped_errors_total after the held call: %v, want 0", n)
		}
	})
}

// §4.5 idempotency, its domain clauses, on the composed node over
// identitytest's directory and domain controller: a join of either mode
// carrying an Idempotency-Key is refused 400 naming the key and leaves no
// record; an online join without one joins; an offline join taking the
// installation over, retried while it runs, is refused 409
// operation_running and writes no new version of the machine password. No
// idempotency record is left once both joins have run, though a
// test-directory sent with a key leaves one. The offline join's password
// opens from the machine password's secret while the join runs, and
// neither it nor the online join's administrator password, nor either's
// UTF-16LE form or NT hash, is found in a row the store held at a runner
// turn or at the end, in a log line, or in a metric. Catches a credential
// kept in a replay record, or written by a retry.
func TestWiredDomainJoinsKeepNoCredential(t *testing.T) {
	var logged syncBuffer
	rows := &kvRows{seen: map[string]bool{}}
	// A row a later write replaces was stored all the same, so the store is
	// read at the end of every runner turn, not only at the end.
	var raw atomic.Pointer[kvtest.FaultKV]
	m := newMachineLogged(t, &logged, false, func(n *node.Node) {
		n.OnRunnerTurn(func(context.Context) {
			if kv := raw.Load(); kv != nil {
				rows.keep(rows.read(context.Background(), kv))
			}
		})
	})
	raw.Store(m.kv)
	addr, _ := m.h.Node().Addrs()
	adm := m.dc.Admin()
	admPW := bytes.Clone(adm.Password) // the search's own copy, whatever clears the controller's
	if len(admPW) == 0 {
		t.Fatal("the controller's administrator password: empty, want one to search for")
	}
	const handed = "Nas-Handed-Passw0rd"
	keyedOnline, err := json.Marshal(apiv1.JoinDomain{
		Spec:       apiv1.JoinDomainSpec{Mode: apiv1.JoinOnline, Account: "NAS", DNSHostName: "nas.corp.example"},
		Credential: apiv1.JoinCredential{User: adm.User, Password: admPW},
	})
	if err != nil {
		t.Fatal(err)
	}
	for mode, body := range map[string]string{"online": string(keyedOnline), "offline": offlineJoinBody(t, handed, true)} {
		r := answeredIn(t, "an "+mode+" join with a key", send(t.Context(), addr, http.MethodPost, "/api/v1/installation:join-domain", body, idemKey()...))
		var p apiv1.Problem
		if r.status != http.StatusBadRequest || json.Unmarshal(r.body, &p) != nil || p.Field != "Idempotency-Key" {
			t.Errorf("an %s join carrying an Idempotency-Key: answered %d %s, want 400 naming the key", mode, r.status, r.body)
		}
		if n := idempotencyRows(t, m.kv); n != 0 {
			t.Errorf("idempotency records after the keyed %s join: %d, want none", mode, n)
		}
	}
	online := m.join(t)

	// The administrator resets NAS$'s password, as before an offline join's
	// takeover, and no controller answers, so the join runs until they do.
	m.dc.SetComputerPassword(t, "NAS", []byte(handed))
	unreachable := errors.New("no controller answers")
	m.faults.set("lookup", unreachable)
	m.faults.set("dial", unreachable)
	offline := m.joinOffline(t, handed, true)
	before := m.password(t)
	if !bytes.Equal(before.Value, []byte(handed)) {
		t.Fatalf("the machine password's version %d while the offline join runs: does not open to the handed password", before.Number)
	}
	r := answeredIn(t, "the retried offline join", send(t.Context(), addr, http.MethodPost, "/api/v1/installation:join-domain", offlineJoinBody(t, handed, true)))
	var p apiv1.Problem
	if r.status != http.StatusConflict || json.Unmarshal(r.body, &p) != nil || p.Code != apiv1.CodeOperationRunning || !slices.Contains(p.Names, uuid.UUID(offline).String()) {
		t.Errorf("the offline join retried while it runs: answered %d %s, want 409 operation_running naming %v", r.status, r.body, uuid.UUID(offline))
	}
	if after := m.password(t); after.Number != before.Number {
		t.Errorf("the machine password after the retry: version %d, want %d, no new version", after.Number, before.Number)
	}
	m.faults.set("lookup", nil)
	m.faults.set("dial", nil)
	m.succeeded(t, "the offline join", offline)
	caughtUp(t, m.h)

	if n := idempotencyRows(t, m.kv); n != 0 {
		t.Errorf("idempotency records after both joins: %d, want none", n)
	}
	// Positive control: a call sent with a key leaves the record the scan
	// reads.
	m.succeeded(t, "a test-directory", m.post(t, "test-directory", ""))
	if n := idempotencyRows(t, m.kv); n != 1 {
		t.Errorf("idempotency records after a test-directory sent with a key: %d, want 1", n)
	}

	if err := rows.failed(); err != nil {
		t.Fatalf("scan the store at a runner turn: %v", err)
	}
	if err := rows.read(t.Context(), m.kv); err != nil {
		t.Fatalf("scan the store: %v", err)
	}
	stored := rows.all()
	for what, id := range map[string]entity.OperationID{"online join": online, "offline join": offline} {
		if !slices.ContainsFunc(stored, func(row []byte) bool { return bytes.HasPrefix(row, append([]byte{keys.KindOP}, id[:]...)) }) {
			t.Errorf("the %s's operation record %v: not among the %d rows read, want found", what, uuid.UUID(id), len(stored))
		}
	}
	if !slices.ContainsFunc(stored, func(row []byte) bool {
		return len(row) > 0 && row[0] == keys.KindAU && bytes.Contains(row, []byte("installation:join-domain"))
	}) {
		t.Errorf("audit records of a join among the %d rows read: none, want the joins'", len(stored))
	}
	fams, err := m.h.Metrics().Registry().Gather()
	if err != nil || !slices.ContainsFunc(fams, func(f *dto.MetricFamily) bool { return f.GetName() == "dittofs_api_requests_total" }) {
		t.Fatalf("gather the node's metrics: %d families, %v; want the API's requests among them", len(fams), err)
	}
	var series []string
	for _, f := range fams {
		series = append(series, f.String())
	}
	lines := strings.Split(logged.String(), "\n")
	if !slices.ContainsFunc(lines, func(l string) bool { return strings.Contains(l, "account=NAS$") }) {
		t.Errorf("log lines naming NAS$: none among %d, want the joins' lines in the log searched", len(lines))
	}

	for who, pw := range map[string][]byte{"the online join's administrator password": admPW, "the offline join's password": []byte(handed)} {
		for form, b := range passwordForms(pw) {
			for enc, v := range encodings(b) {
				name := who + ", " + form + ", " + enc
				for i, l := range lines {
					if strings.Contains(l, v) {
						t.Errorf("%s, in log line %d: %s", name, i, l)
					}
				}
				for _, row := range stored {
					if bytes.Contains(row, []byte(v)) {
						t.Errorf("%s, in a stored row: %q", name, row)
					}
				}
				for _, s := range series {
					if strings.Contains(s, v) {
						t.Errorf("%s, in a metric: %s", name, s)
					}
				}
			}
		}
	}
}

// §4.1, NTLM back on, its consumer: once the NT hashes' deletion has
// completed and identity.ntlm is on again, alice's NTLMv2 sign-in through
// the composed node's SignIn, with the password she had before the
// deletion, is refused ErrLogonFailure while bob, whose password was set
// once NTLM was on again, signs in, and alice's is accepted once an admin's
// :set-password sets hers again. Catches a rule that accepts NTLM on again
// while leaving a usable NT hash.
func TestWiredNTLMOnAgainNeedsThePasswordSet(t *testing.T) {
	s := newAuthNode(t)
	admin := s.tokens(t, "admin", adminPassword).Access
	alice, _ := s.createUser(t, admin, `{"spec":{"name":"alice","uid":5001}}`, "k-alice")
	bob, _ := s.createUser(t, admin, `{"spec":{"name":"bob","uid":5002}}`, "k-bob")
	const pw = "alice's password"
	if r := s.setPassword(t, admin, alice, pw); r.status != http.StatusOK {
		t.Fatalf("alice's :set-password: answered %d %s, want 200", r.status, r.body)
	}
	caughtUp(t, s.h)
	signedIn(t, s.h, "before identity.ntlm is turned off", "alice", pw, alice)

	const ntlm = "/api/v1/settings/identity.ntlm"
	off := s.send(t, http.MethodPut, ntlm, admin, json.RawMessage(`{"spec":{"value":false}}`), append([]string{"If-None-Match", "*"}, idemKey()...)...)
	loc := off.header.Get("Location")
	id, err := uuid.Parse(strings.TrimPrefix(loc, "/api/v1/operations/"))
	if off.status != http.StatusAccepted || err != nil {
		t.Fatalf("PUT identity.ntlm off: answered %d %s at %q, want 202 with the deletion's Location", off.status, off.body, loc)
	}
	if op := ended(t, s.h, entity.OperationID(id)); op.Kind != string(apiv1.OpNTHashDelete) || op.State != entity.OpSucceeded {
		t.Fatalf("the operation turning NTLM off started: %s ended %v with %s, want %s succeeded", op.Kind, op.State, op.Error, apiv1.OpNTHashDelete)
	}
	cur := s.send(t, http.MethodGet, ntlm, admin, nil)
	if cur.status != http.StatusOK || cur.header.Get("ETag") == "" {
		t.Fatalf("GET identity.ntlm once the deletion completed: answered %d %s, want 200 with an ETag", cur.status, cur.body)
	}
	on := s.send(t, http.MethodPut, ntlm, admin, json.RawMessage(`{"spec":{"value":true}}`), append([]string{"If-Match", cur.header.Get("ETag")}, idemKey()...)...)
	if on.status != http.StatusOK {
		t.Fatalf("PUT identity.ntlm on once the deletion completed: answered %d %s, want 200", on.status, on.body)
	}
	if r := s.setPassword(t, admin, bob, "bob's password"); r.status != http.StatusOK {
		t.Fatalf("bob's :set-password once NTLM is on again: answered %d %s, want 200", r.status, r.body)
	}
	caughtUp(t, s.h)
	// bob signing in shows NTLM is on, so alice's refusal is her NT hash's.
	signedIn(t, s.h, "with NTLM on again and the password set since", "bob", "bob's password", bob)
	refusedSignIn(t, s.h, "with NTLM on again and the password set before the deletion", "alice", pw)

	if r := s.setPassword(t, admin, alice, pw); r.status != http.StatusOK {
		t.Fatalf("alice's :set-password once NTLM is on again: answered %d %s, want 200", r.status, r.body)
	}
	caughtUp(t, s.h)
	signedIn(t, s.h, "once :set-password set the password again", "alice", pw, alice)
}

// A grant by directory name on the composed node over identitytest's
// directory: resolve-principal of CORP\alice ends succeeded, read through
// GET /api/v1/operations/{id}, answering the ID the filesystem finds
// CORP\alice under; a grant PUT under that ID reads back from the share;
// and a test-directory ends succeeded, the directory reached. Catches a
// resolve that answers another principal's ID, or one the grant's write
// refuses.
func TestWiredGrantByDirectoryName(t *testing.T) {
	m := newMachine(t, false)
	addr, _ := m.h.Node().Addrs()
	result := func(what string, id entity.OperationID, into any) {
		t.Helper()
		m.succeeded(t, what, id)
		r := answeredIn(t, "GET "+what, send(t.Context(), addr, http.MethodGet, "/api/v1/operations/"+uuid.UUID(id).String(), ""))
		var op apiv1.Operation
		if r.status != http.StatusOK || json.Unmarshal(r.body, &op) != nil {
			t.Fatalf("GET %s: answered %d %s, want 200 with the operation", what, r.status, r.body)
		}
		if op.State != apiv1.OpSucceeded || json.Unmarshal(op.Result, into) != nil {
			t.Fatalf("GET %s: state %s with result %s, want succeeded with a result that decodes", what, op.State, op.Result)
		}
	}

	var p apiv1.Principal
	result("resolve-principal of CORP\\alice", m.post(t, "resolve-principal", `{"name":"CORP\\alice"}`), &p)
	found, err := m.h.Node().Service().Find(t.Context(), vfs.Call{}, vfs.Spelling{Scheme: vfs.SchemeQualified, Text: "CORP\\alice"})
	if err != nil || p.Kind != "user" || p.ID != found.ID.String() {
		t.Fatalf("resolve-principal of CORP\\alice: answered %+v, want the user %v the filesystem finds (%v)", p, found.ID, err)
	}
	sh := addShare(t, m.h)
	grant := "/api/v1/shares/" + sh.ID.String() + "/grants/" + p.ID
	if r := answeredIn(t, "PUT the grant", send(t.Context(), addr, http.MethodPut, grant, `{"spec":{"access":"read"}}`, "If-None-Match", "*")); r.status != http.StatusOK {
		t.Fatalf("PUT a grant to the resolved ID: answered %d %s, want 200", r.status, r.body)
	}
	var g apiv1.Grant
	if r := answeredIn(t, "GET the grant", send(t.Context(), addr, http.MethodGet, grant, "")); r.status != http.StatusOK || json.Unmarshal(r.body, &g) != nil || g.Spec.Access != "read" {
		t.Errorf("GET the grant to the resolved ID: answered %d %s, want 200 read", r.status, r.body)
	}

	var td iidentity.TestDirectoryResult
	result("test-directory", m.post(t, "test-directory", ""), &td)
	if !td.Reached {
		t.Errorf("test-directory's result: not reached (%s), want the directory reached", td.Error)
	}
}
