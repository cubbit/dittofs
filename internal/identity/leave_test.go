package identity_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cubbit/dittofs/internal/identity/directory"
	"github.com/cubbit/dittofs/internal/identity/netlogon"
	"github.com/cubbit/dittofs/internal/node/step"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/node/apiv1"
)

// leaveOp is a new leave of the installation with params, the
// administrator's credential held under its ID unless hold is false.
func (fx *rotFixture) leaveOp(t *testing.T, params apiv1.LeaveDomainParams, hold bool) *entity.Operation {
	t.Helper()
	b, err := json.Marshal(params)
	if err != nil {
		t.Fatal(err)
	}
	op := &entity.Operation{ID: entity.OperationID(uuid.New()), Kind: string(apiv1.OpLeaveDomain),
		Target: entity.ResourceRef{Kind: entity.ResourceInstallation, ID: fx.in.ID[:]}, State: entity.OpRunning, Params: b}
	if hold {
		fx.s.HoldJoinCredential(op.ID, fx.d.Admin())
	}
	return op
}

// online and offline are the leave's params.
var (
	online       = apiv1.LeaveDomainParams{Mode: apiv1.JoinOnline}
	onlineDelete = apiv1.LeaveDomainParams{Mode: apiv1.JoinOnline, Delete: true}
	offline      = apiv1.LeaveDomainParams{Mode: apiv1.JoinOffline}
)

// leaveResult is op's recorded result.
func leaveResult(t *testing.T, op *entity.Operation) apiv1.LeaveDomainResult {
	t.Helper()
	var r apiv1.LeaveDomainResult
	if err := json.Unmarshal(op.Result, &r); err != nil {
		t.Fatalf("the leave's result %s: %v", op.Result, err)
	}
	return r
}

// ticketShare puts a share named name whose export policy's min_proof is
// ticket, and one named other at the default policy.
func (fx *rotFixture) ticketShare(t *testing.T, name, other string) {
	t.Helper()
	ctx := context.Background()
	ns := entity.Namespace{ID: entity.NewNamespaceID(), Store: [16]byte{15: 1}}
	if _, err := fx.cp.PutNamespace(ctx, ns, 0); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{name, other} {
		id := entity.NewShareID()
		sh := entity.Share{ID: id, Name: n, Path: "/" + n, Root: entity.NewFileID(), Namespaces: []entity.NamespaceGen{{Generation: 1, Namespace: ns.ID}}}
		if _, err := fx.cp.PutShare(ctx, sh, 0); err != nil {
			t.Fatal(err)
		}
		if n == name {
			if _, err := fx.cp.PutExportPolicy(ctx, entity.ExportPolicy{Share: id, MinProof: entity.ProofTicket}, 0); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// wantLeft wants the installation recorded not joined, every field of its
// join cleared, the machine password's versions still sealed, and no channel
// set up on this node.
func (fx *rotFixture) wantLeft(t *testing.T, versions int) {
	t.Helper()
	if j := fx.join(t); j.Joined || j.Account != "" || len(j.Names) != 0 || len(j.Owner) != 0 || !j.LastRotation.At.IsZero() {
		t.Errorf("join after the leave %+v, want not joined with every field cleared", j)
	}
	if got := len(fx.versions(t)); got != versions {
		t.Errorf("machine password versions after the leave = %d, want the %d sealed before, kept", got, versions)
	}
	if _, _, ok := fx.s.ChannelAt(); ok {
		t.Error("a secure channel is set up after the leave, want none")
	}
}

// RFC 18 §3.5: an online leave records the installation not joined in its own
// write before it asks a controller, closing the channel, then disables the
// account at the pinned controller, its result naming the account, the
// controller, the outcome, the service names and the ticket shares, and
// releases the credential.
func TestOnlineLeaveDisables(t *testing.T) {
	fx := newRotation(t)
	fx.ticketShare(t, "secure", "open")
	fx.signsIn(t, 1)
	names := fx.join(t).Names
	op := fx.leaveOp(t, online, true)

	fx.runs(t, op)
	if !fx.join(t).Joined {
		t.Fatal("the leave's first turn wrote Join, want it to read the account and write nothing")
	}
	if got := cursorField[string](t, op, "account"); got != "NAS$" {
		t.Errorf("cursor's account before the unjoin = %q, want NAS$", got)
	}
	fx.runs(t, op)
	fx.reconcile(t)
	fx.wantLeft(t, 1)
	if a, err := fx.computer(t, dc1, "NAS"); err != nil || a.Disabled {
		t.Fatalf("NAS$ at the unjoin: disabled %v, %v; want enabled, the controller not yet asked", a.Disabled, err)
	}

	fx.complete(t, op)
	a, err := fx.computer(t, dc1, "NAS")
	if err != nil || !a.Disabled {
		t.Errorf("NAS$ after the leave: disabled %v, %v; want disabled", a.Disabled, err)
	}
	r := leaveResult(t, op)
	if r.Account != "NAS$" || r.DC != dc1 || r.Outcome != apiv1.LeaveDisabled || !slices.Equal(r.Names, names) || !slices.Equal(r.Shares, []string{"secure"}) {
		t.Errorf("result %+v, want NAS$ disabled at %s naming %v and the share secure", r, dc1, names)
	}
	if _, held := fx.s.HeldCredential(op.ID); held {
		t.Error("the administrator credential is still held after the leave ended")
	}
}

// An online leave asked to delete deletes the account; one of an account
// already disabled leaves it as it is.
func TestOnlineLeaveDeletesOrLeavesDisabled(t *testing.T) {
	t.Run("delete", func(t *testing.T) {
		fx := newRotation(t)
		op := fx.leaveOp(t, onlineDelete, true)
		fx.complete(t, op)
		if _, err := fx.computer(t, dc1, "NAS"); !errors.Is(err, netlogon.ErrNoAccount) {
			t.Errorf("NAS$ after a deleting leave: %v, want ErrNoAccount", err)
		}
		if r := leaveResult(t, op); r.Outcome != apiv1.LeaveDeleted {
			t.Errorf("outcome %q, want %q", r.Outcome, apiv1.LeaveDeleted)
		}
	})
	t.Run("already disabled", func(t *testing.T) {
		fx := newRotation(t)
		dc, err := fx.d.Dial(context.Background(), fx.rec, dc1)
		if err != nil {
			t.Fatal(err)
		}
		if err := dc.Disable(context.Background(), fx.d.Admin(), "NAS"); err != nil {
			t.Fatal(err)
		}
		_ = dc.Close()
		fx.faults.set("disable", errDown) // a disable sent fails the turn it is sent in
		op := fx.leaveOp(t, online, true)
		fx.complete(t, op)
		if r := leaveResult(t, op); r.Outcome != apiv1.LeaveUnchanged {
			t.Errorf("outcome %q, want %q for an account already disabled", r.Outcome, apiv1.LeaveUnchanged)
		}
	})
}

// RFC 18 §3.5: an offline leave never asks a controller and reports the
// account left as it was; an offline leave asking to delete is refused
// before anything changes.
func TestOfflineLeave(t *testing.T) {
	fx := newRotation(t)
	fx.faults.set("dial", errDown)
	fx.faults.set("lookup", errDown)
	refused := fx.leaveOp(t, apiv1.LeaveDomainParams{Mode: apiv1.JoinOffline, Delete: true}, false)
	done, err := fx.turn(t, refused)
	if p, ok := errors.AsType[*apiv1.Problem](err); !done || !ok || p.Status != http.StatusBadRequest {
		t.Errorf("an offline leave asking to delete: done %v, err %v; want a 400 problem", done, err)
	}
	if !fx.join(t).Joined {
		t.Fatal("the refused offline leave changed Join, want it joined")
	}

	op := fx.leaveOp(t, offline, false)
	fx.complete(t, op)
	fx.wantLeft(t, 1)
	if a, err := fx.computer(t, dc1, "NAS"); err != nil || a.Disabled {
		t.Errorf("NAS$ after an offline leave: disabled %v, %v; want enabled, untouched", a.Disabled, err)
	}
	if r := leaveResult(t, op); r.Account != "NAS$" || r.DC != "" || r.Outcome != apiv1.LeaveUnchanged {
		t.Errorf("result %+v, want NAS$ left unchanged with no controller", r)
	}
}

// A leave is refused, changing nothing: not_joined on an installation not
// joined; online with no Active Directory record; online with no credential
// held; and operation_running while a join or a rotation runs, a pending
// scheduled one included.
func TestLeaveRefused(t *testing.T) {
	for _, c := range []struct {
		name   string
		setup  func(t *testing.T, fx *rotFixture)
		params apiv1.LeaveDomainParams
		hold   bool
		want   apiv1.Code
		detail string
	}{
		{"not joined", func(t *testing.T, fx *rotFixture) {
			if err := fx.cp.Write(context.Background(), entity.WriteMeta{}, func(tx entity.ControlPlaneTx) error {
				return tx.SetMachineJoin(entity.MachineJoin{})
			}); err != nil {
				t.Fatal(err)
			}
		}, offline, false, apiv1.CodeNotJoined, "not joined"},
		{"no Active Directory record", func(t *testing.T, fx *rotFixture) {
			fx.rec.Schema = directory.SchemaRFC2307
		}, online, true, "", "leave offline"},
		{"no credential held", nil, online, false, "", "no administrator credential"},
		{"a join running", func(t *testing.T, fx *rotFixture) {
			fx.putOp(t, apiv1.OpJoinDomain, entity.OpRunning)
		}, online, true, apiv1.CodeOperationRunning, string(apiv1.OpJoinDomain)},
		{"a scheduled rotation pending", func(t *testing.T, fx *rotFixture) {
			fx.startSchedule(t)
			fx.tickTo(t, fx.join(t).LastRotation.Confirmed.Add(week))
			if op := fx.wantRotations(t, 1, "a week after the confirm")[0]; op.State != entity.OpPending {
				t.Fatalf("the scheduled rotation is %v, want pending", op.State)
			}
		}, offline, false, apiv1.CodeOperationRunning, string(apiv1.OpRotateMachinePassword)},
	} {
		t.Run(c.name, func(t *testing.T) {
			fx := newRotation(t)
			if c.setup != nil {
				c.setup(t, fx)
			}
			before := fx.join(t)
			op := fx.leaveOp(t, c.params, c.hold)
			var done bool
			var err error
			for range 2 {
				if done, err = fx.turn(t, op); done {
					break
				}
			}
			p, ok := errors.AsType[*apiv1.Problem](err)
			if !done || !ok || p.Code != c.want || !strings.Contains(p.Detail, c.detail) {
				t.Fatalf("leave: done %v, err %v; want a problem coded %q naming %q", done, err, c.want, c.detail)
			}
			if j := fx.join(t); j.Joined != before.Joined || j.Account != before.Account {
				t.Errorf("join after the refused leave %+v, want %+v unchanged", j, before)
			}
		})
	}
}

// putOp stores an operation of kind on the installation in state.
func (fx *rotFixture) putOp(t *testing.T, kind apiv1.OpKind, state entity.OpState) {
	t.Helper()
	op := entity.Operation{ID: entity.OperationID(uuid.New()), Kind: string(kind),
		Target: entity.ResourceRef{Kind: entity.ResourceInstallation, ID: fx.in.ID[:]}, State: state}
	if _, err := fx.cp.PutOperation(context.Background(), op, 0); err != nil {
		t.Fatal(err)
	}
}

// A join's and a rotation's first turns each refuse a leave pending on the
// installation, naming it.
func TestLeaveRunningRefusesJoinAndRotation(t *testing.T) {
	fx := newRotation(t)
	fx.putOp(t, apiv1.OpLeaveDomain, entity.OpPending)
	fx.wantFailed(t, fx.op(), string(apiv1.OpLeaveDomain))
	fx.wantFailed(t, fx.joinOp(t, apiv1.JoinDomainSpec{Takeover: true}, true), string(apiv1.OpLeaveDomain))
}

// RFC 18 §3.5: a controller unanswered for an hour fails the leave, naming it
// and the account, and the installation stays left.
func TestOnlineLeaveUnanswered(t *testing.T) {
	fx := newRotation(t)
	op := fx.leaveOp(t, online, true)
	fx.until(t, op, "account")
	fx.faults.set("dial", errDown)
	fx.runs(t, op)
	fx.clock.Advance(59 * time.Minute)
	fx.runs(t, op)
	fx.clock.Advance(time.Minute)
	done, err := fx.turn(t, op)
	p, ok := errors.AsType[*apiv1.Problem](err)
	if !done || !ok || !strings.Contains(p.Detail, "domain controller "+dc1) || !strings.Contains(p.Detail, "NAS$ was not disabled") || !slices.Contains(p.Names, "NAS$") {
		t.Fatalf("turn an hour unanswered: done %v, err %v; want a problem naming %s, NAS$ and that it was not disabled", done, err, dc1)
	}
	fx.wantLeft(t, 1)
	if _, held := fx.s.HeldCredential(op.ID); held {
		t.Error("the administrator credential is still held after the leave failed")
	}
}

// RFC 18 §3.5: a leave resumed without the credential, after a restart, fails
// naming the credential and the account, and the installation stays left.
func TestOnlineLeaveResumedWithoutCredential(t *testing.T) {
	fx := newRotation(t)
	op := fx.leaveOp(t, online, true)
	fx.until(t, op, "account")
	fx.restart(t, fx.p)
	fx.wantFailed(t, op, "no administrator credential")
	if a, err := fx.computer(t, dc1, "NAS"); err != nil || a.Disabled {
		t.Errorf("NAS$ after the failed leave: disabled %v, %v; want enabled, left for an administrator", a.Disabled, err)
	}
	fx.wantLeft(t, 1)
}

// The leave asks no controller until this node's State reads the
// installation not joined, so its channel is closed first.
func TestOnlineLeaveWaitsForThisNode(t *testing.T) {
	fx := newRotation(t)
	op := fx.leaveOp(t, online, true)
	fx.runs(t, op)
	fx.hold = true
	fx.runs(t, op) // the unjoin, its State not delivered
	fx.runs(t, op)
	fx.runs(t, op)
	if got := fx.phase(op); got != "pin" {
		t.Fatalf("phase with this node still joined = %q, want pin", got)
	}
	fx.hold = false
	fx.runs(t, op)
	if got := fx.phase(op); got != "account" {
		t.Errorf("phase once this node applied the leave = %q, want account", got)
	}
}

// RFC 18 §3.5: a join after an online leave finds the disabled account, and
// its takeover enables it again and signs in.
func TestJoinTakeoverAfterLeave(t *testing.T) {
	fx := newRotation(t)
	fx.complete(t, fx.leaveOp(t, online, true))
	join := fx.joinOp(t, apiv1.JoinDomainSpec{Account: "NAS", Takeover: true}, true)
	fx.complete(t, join)
	a, err := fx.computer(t, dc1, "NAS")
	if err != nil || a.Disabled {
		t.Fatalf("NAS$ after the takeover: disabled %v, %v; want enabled", a.Disabled, err)
	}
	fx.wantJoined(t, join, "NAS", cursorVersion(t, join))
	fx.signsIn(t, cursorVersion(t, join))
}

// RFC 18 §3.5 holds when each turn's answer is lost once and the turn runs
// again from the cursor before it, as the runner does when it cannot commit
// an answer: the leave still completes and reports what it did, rather than
// failing for the credential its lost ending released.
func TestOnlineLeaveReplaysLostAnswers(t *testing.T) {
	for _, c := range []struct {
		params apiv1.LeaveDomainParams
		want   apiv1.LeaveOutcome
	}{{online, apiv1.LeaveDisabled}, {onlineDelete, apiv1.LeaveDeleted}} {
		t.Run(string(c.want), func(t *testing.T) {
			fx := newRotation(t)
			op := fx.leaveOp(t, c.params, true)
			for range 20 {
				fx.reconcile(t)
				_, _ = step.Run(context.Background(), fx.s.LeaveStep, *op) // the answer the runner could not commit
				done, err := fx.turn(t, op)
				if err != nil {
					t.Fatalf("the turn run again at phase %q failed: %v", fx.phase(op), err)
				}
				if done {
					if r := leaveResult(t, op); r.Outcome != c.want {
						t.Errorf("outcome %q, want %q", r.Outcome, c.want)
					}
					return
				}
			}
			t.Fatalf("the leave never ended; at phase %q", fx.phase(op))
		})
	}
}

// A join that ends as another account between the leave's read of the
// account and its unjoin fails the leave, naming both, and leaves that join
// and the account the leave read as they were.
func TestLeaveRefusesAnotherAccountJoined(t *testing.T) {
	fx := newRotation(t)
	op := fx.leaveOp(t, online, true)
	fx.runs(t, op)
	if err := fx.cp.Write(context.Background(), entity.WriteMeta{}, func(tx entity.ControlPlaneTx) error {
		in, err := tx.Installation()
		if err != nil {
			return err
		}
		j := in.Join
		j.Account = "OTHER$"
		return tx.SetMachineJoin(j)
	}); err != nil {
		t.Fatal(err)
	}
	done, err := fx.turn(t, op)
	p, ok := errors.AsType[*apiv1.Problem](err)
	if !done || !ok || !strings.Contains(p.Detail, "OTHER$") || !strings.Contains(p.Detail, "NAS$") {
		t.Fatalf("unjoin after OTHER$ joined: done %v, err %v; want a problem naming OTHER$ and NAS$", done, err)
	}
	if j := fx.join(t); !j.Joined || j.Account != "OTHER$" {
		t.Errorf("join after the refused leave %+v, want joined as OTHER$", j)
	}
	if a, err := fx.computer(t, dc1, "NAS"); err != nil || a.Disabled {
		t.Errorf("NAS$ after the refused leave: disabled %v, %v; want enabled", a.Disabled, err)
	}
}

// A disabling leave whose account another administrator deleted after the
// leave recorded its attempt reports the account unchanged, not disabled.
func TestOnlineLeaveAccountGoneReportsUnchanged(t *testing.T) {
	fx := newRotation(t)
	op := fx.leaveOp(t, online, true)
	fx.until(t, op, "account")
	fx.runs(t, op) // records the attempt
	dc, err := fx.d.Dial(context.Background(), fx.rec, dc1)
	if err != nil {
		t.Fatal(err)
	}
	if err := dc.Delete(context.Background(), fx.d.Admin(), "NAS"); err != nil {
		t.Fatal(err)
	}
	_ = dc.Close()
	fx.complete(t, op)
	if r := leaveResult(t, op); r.Outcome != apiv1.LeaveUnchanged {
		t.Errorf("outcome %q for an account deleted by someone else, want %q", r.Outcome, apiv1.LeaveUnchanged)
	}
}
