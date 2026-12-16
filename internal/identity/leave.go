package identity

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/cubbit/dittofs/internal/identity/netlogon"
	"github.com/cubbit/dittofs/internal/node/step"
	"github.com/cubbit/dittofs/pkg/identity"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/node/apiv1"
)

// The leave's phases (RFC 18 §3.5). An online leave runs every one; an
// offline one ends at the unjoin.
const (
	leaveStart   = ""        // check the request, read the account into the cursor
	leaveUnjoin  = "unjoin"  // record the installation not joined
	leavePin     = "pin"     // wait for this node to apply it, pin a controller
	leaveAccount = "account" // disable or delete the account, read it back
)

var (
	leaveOnlinePhases  = []string{leaveStart, leaveUnjoin, leavePin, leaveAccount}
	leaveOfflinePhases = []string{leaveStart, leaveUnjoin}
)

// leavePhasesOf is the phases a leave of mode runs; nil for a mode not built.
func leavePhasesOf(mode apiv1.JoinMode) []string {
	switch mode {
	case apiv1.JoinOnline:
		return leaveOnlinePhases
	case apiv1.JoinOffline:
		return leaveOfflinePhases
	}
	return nil
}

// leaveCursor is the leave's durable cursor, recorded as the operation's
// Step after each turn. It holds the account's name and service names from
// the turn before the unjoin on, since Join no longer holds them after it.
type leaveCursor struct {
	Phase      string    `json:"phase"`
	Account    string    `json:"account,omitempty"` // with its $
	Names      []string  `json:"names,omitempty"`
	DC         string    `json:"dc,omitempty"` // the pinned controller
	Attempted  bool      `json:"attempted,omitempty"`
	Unanswered time.Time `json:"unanswered,omitzero"` // when the pinned controller first went unanswered
	Waiting    time.Time `json:"waiting,omitzero"`    // when the wait for this node's State started
}

// LeaveProgress is the leave's progress, read from its cursor.
func (s *Server) LeaveProgress(_ context.Context, op entity.Operation) apiv1.Progress {
	var c leaveCursor
	var p apiv1.LeaveDomainParams
	_ = json.Unmarshal(op.Step, &c) // no cursor yet reads as the first phase
	_ = json.Unmarshal(op.Params, &p)
	phases := leavePhasesOf(p.Mode)
	return apiv1.Progress{Phase: c.Phase, Done: int64(slices.Index(phases, c.Phase)), Total: int64(len(phases)), Unit: "steps"}
}

// LeaveStep runs one turn of a leave-domain operation on the installation op
// targets, from the cursor op.Step holds: it records the installation not
// joined, and then, online, disables the computer account at a pinned
// controller, or deletes it when op.Params asks to, as the administrator held
// under op.ID. A failure that ends the leave is a *apiv1.Problem; one after
// the unjoin names the account, what was not done to it, its service names
// and the shares whose min_proof is ticket. A role key this node does not hold
// ends it too (step.Failure). Every other error is retried with the same
// cursor. The credential held under op.ID is released when the leave
// ends.
func (s *Server) LeaveStep(ctx context.Context, op entity.Operation) (res step.StepResult, err error) {
	if op.Target.Kind != entity.ResourceInstallation {
		return step.StepResult{}, fmt.Errorf("%w: %s's target %s names no installation", step.ErrStepFailed, op.Kind, op.Target.Kind)
	}
	defer func() {
		if _, ended := step.Failure(err); ended || res.Done {
			s.releaseHold(op.ID)
		}
	}()
	var p apiv1.LeaveDomainParams
	if err := json.Unmarshal(op.Params, &p); err != nil {
		return step.StepResult{}, fmt.Errorf("%w: the leave's params: %w", step.ErrStepFailed, err)
	}
	phases := leavePhasesOf(p.Mode)
	if phases == nil {
		return step.StepResult{}, fmt.Errorf("%w: the %q leave is not built", step.ErrStepFailed, p.Mode)
	}
	var c leaveCursor
	if len(op.Step) > 0 {
		if err := json.Unmarshal(op.Step, &c); err != nil {
			return step.StepResult{}, fmt.Errorf("%w: the leave's cursor: %w", step.ErrStepFailed, err)
		}
	}
	if !slices.Contains(phases, c.Phase) {
		return step.StepResult{}, fmt.Errorf("%w: the %s leave's cursor names no phase %q", step.ErrStepFailed, p.Mode, c.Phase)
	}
	st := s.state.Load()
	if st == nil {
		return step.StepResult{}, errNotApplied
	}
	online := p.Mode == apiv1.JoinOnline
	if s.deps.ControlPlane == nil || online && (s.deps.DomainController == nil || s.deps.Secrets == nil) {
		return step.StepResult{}, fmt.Errorf("%w: no control plane, domain controller or secret provider", step.ErrStepFailed)
	}
	l := &leaving{s: s, st: st, c: c, op: op, p: p}
	switch c.Phase {
	case leaveStart:
		err = l.start(ctx)
	case leaveUnjoin:
		res, err = l.unjoin(ctx)
	case leavePin:
		err = l.pin(ctx)
	case leaveAccount:
		res, err = l.account(ctx)
	}
	if errors.Is(err, errUnanswered) {
		err = nil
	} else if l.c.Phase != c.Phase {
		l.c.Unanswered = time.Time{} // a phase moved on was answered
	}
	if err != nil {
		return res, err
	}
	res.Next, err = json.Marshal(l.c)
	return res, err
}

// leaving is one turn of a leave: the State it reads and the cursor it moves.
type leaving struct {
	s  *Server
	st *State
	c  leaveCursor
	op entity.Operation
	p  apiv1.LeaveDomainParams
}

func leaveProblem(status int, code apiv1.Code, detail string, names ...string) *apiv1.Problem {
	return &apiv1.Problem{Status: status, Code: code, Title: "the domain leave failed", Detail: detail, Names: names}
}

// start refuses a request it cannot carry out, changing nothing, and reads
// the account's name and service names into the cursor, so the unjoin, which
// clears them from Join, never runs before they are durable.
//
// decision: an offline leave asking to delete the account is refused 400,
// since an offline leave asks no controller and so can delete nothing; taking
// it as a disable, or as an offline leave that reports the account, would run
// a request other than the one sent. Overturned if the API is meant to take
// the flag as ignored offline.
//
// decision: an online leave of an installation with no directory record, one
// that is not Active Directory, or one that names no bind credential, is
// refused 409 before anything changes, rather than falling back to an offline
// leave, since no controller can be found, or the account read at it, to
// disable the account and the caller asked for one. The caller runs
// it offline. Overturned if an online leave is meant to degrade to offline.
//
// decision: an online leave whose administrator credential is not held on
// this node is refused before the unjoin, changing nothing, rather than
// unjoining and failing at the controller: the credential is checked here
// and again at the disable, so a leave run where its hold is gone leaves the
// installation as it was. Overturned if a node that did not take the
// credential is meant to run the first step regardless.
func (l *leaving) start(ctx context.Context) error {
	rec := l.st.Directory
	switch {
	case l.p.Mode == apiv1.JoinOffline && l.p.Delete:
		return leaveProblem(http.StatusBadRequest, "", "an offline leave asks no domain controller, so it cannot delete the account")
	case l.p.Mode == apiv1.JoinOnline && rec == nil:
		return leaveProblem(http.StatusConflict, "", "the installation has no directory record to find a domain controller with; leave offline")
	case l.p.Mode == apiv1.JoinOnline && !rec.IsAD():
		return leaveProblem(http.StatusConflict, "", fmt.Sprintf("the directory record's schema %q has no domain controller; leave offline", rec.Schema))
	}
	if l.p.Mode == apiv1.JoinOnline {
		err := l.s.needBindCredential(ctx, rec, func(detail string) error {
			return leaveProblem(http.StatusConflict, "", detail+"; set it, or leave offline")
		})
		if err != nil {
			return err
		}
		if _, held := l.s.heldCredential(l.op.ID); !held {
			return leaveProblem(http.StatusConflict, "", "no administrator credential is held for the online leave; run it again")
		}
	}
	in, err := l.s.deps.Store.Installation(ctx)
	if err != nil {
		return err
	}
	if !in.Join.Joined {
		return leaveProblem(http.StatusConflict, apiv1.CodeNotJoined, "the installation is not joined to a domain")
	}
	l.c.Account, l.c.Names, l.c.Phase = in.Join.Account, slices.Clone(in.Join.Names), leaveUnjoin
	return nil
}

// unjoin writes the installation's Join not joined, its account, owner,
// delegation, names and last rotation cleared, in one transaction that asks
// no controller, refusing a join or a rotation running on the installation,
// and an installation joined as another account than the one the first turn
// read, which a join ending between the two turns leaves: clearing that join
// and then disabling the account read would leave the new one in force.
// The machine password's versions stay sealed under
// Installation.MachinePassword. An installation the write finds not joined is
// one an earlier turn's unjoin committed, and is not refused. An offline
// leave ends here, reporting the account left as it was.
//
// decision: the leave's first step, RFC 18 §3.5's one transaction, is two
// turns here: the first reads the account into the cursor and writes
// nothing, the second writes Join. The runner commits a turn's cursor in a
// transaction of its own, so a single turn that wrote Join and then lost its
// cursor to a crash would leave nothing naming the account. The write itself
// is still one transaction. Overturned if a step can write its records and
// its cursor in one transaction.
//
// decision: the running read counts a pending operation, since the store's
// running index holds every operation not ended, so a scheduled rotation not
// yet started refuses the leave, as it refuses a join. Overturned if a
// pending rotation is to be cancelled by a leave instead.
func (l *leaving) unjoin(ctx context.Context) (step.StepResult, error) {
	err := l.s.deps.ControlPlane.Write(ctx, entity.WriteMeta{}, func(tx entity.ControlPlaneTx) error {
		in, err := tx.Installation()
		if err != nil || !in.Join.Joined {
			return err
		}
		if in.Join.Account != l.c.Account {
			return leaveProblem(http.StatusConflict, "", fmt.Sprintf("the installation is joined as %s, not %s, the account the leave read; run the leave again", in.Join.Account, l.c.Account),
				in.Join.Account, l.c.Account)
		}
		for _, k := range []apiv1.OpKind{apiv1.OpJoinDomain, apiv1.OpRotateMachinePassword} {
			op, ok, err := tx.RunningOperation(string(k), l.op.Target)
			if err != nil {
				return err
			}
			if ok {
				return leaveProblem(http.StatusConflict, apiv1.CodeOperationRunning, fmt.Sprintf("the %s %x is running on the installation", k, op.ID))
			}
		}
		return tx.SetMachineJoin(entity.MachineJoin{})
	})
	if err != nil {
		return step.StepResult{}, err
	}
	if l.p.Mode == apiv1.JoinOffline {
		return l.done(ctx, apiv1.LeaveUnchanged)
	}
	l.c.Phase = leavePin
	return step.StepResult{More: true}, nil
}

// pin waits until this node's State reads the installation not joined, so
// its channel is closed before the controller disables the account, then
// picks the controller the disable or delete runs at: the record's address,
// or the first of the domain's that answers a dial.
//
// ponytail: the wait is for this node's State alone, as a rotation's is; a
// node lagging behind it may still sign in over its channel, for the second
// its Apply takes, against an account the controller has disabled, and fails
// that call. Wait on every registered node's status with the cluster.
func (l *leaving) pin(ctx context.Context) error {
	if l.st.Join.Joined {
		now := l.s.deps.Clock.Now()
		switch {
		case l.c.Waiting.IsZero():
			l.c.Waiting = now
		case now.Sub(l.c.Waiting) >= unanswered:
			return l.fail(ctx, http.StatusServiceUnavailable, fmt.Sprintf("this node has not applied the installation's leave after %v", unanswered))
		}
		return nil
	}
	l.c.Waiting = time.Time{}
	rec := l.st.Directory
	if rec == nil {
		return l.fail(ctx, http.StatusConflict, "the installation has no directory record to find a domain controller with")
	}
	ctx, done := l.s.bounded(ctx)
	defer done()
	addrs, err := l.s.controllers(ctx, rec)
	if err != nil {
		return l.noAnswer(ctx, err)
	}
	var errs []error
	for _, a := range addrs {
		dc, err := l.s.deps.DomainController.Dial(ctx, *rec, a)
		if err == nil {
			_ = dc.Close()
			l.c.DC, l.c.Phase = a, leaveAccount
			return nil
		}
		errs = append(errs, fmt.Errorf("%s: %w", a, err))
	}
	return l.noAnswer(ctx, fmt.Errorf("no domain controller of %s answers: %w", rec.Realm, errors.Join(errs...)))
}

// account reads the account at the pinned controller, bound with the
// directory record's bind credential, and ends the leave once it reads
// disabled, or absent, or absent after a delete. Otherwise the first turn
// records the attempt, so it is durable before the controller is asked, and a
// later one disables or deletes the account as the held administrator and
// reads it back. A leave that must still change the account and holds no
// credential fails, naming it.
//
// The read needs no administrator, so a turn run again after its answer was
// lost, the credential released by the ending it answered, ends the leave as
// that turn did instead of failing it for the missing credential.
func (l *leaving) account(ctx context.Context) (step.StepResult, error) {
	rec := l.st.Directory
	if rec == nil {
		return step.StepResult{}, l.fail(ctx, http.StatusConflict, "the installation has no directory record to reach the domain controller with")
	}
	ctx, done := l.s.bounded(ctx)
	defer done()
	dc, err := l.s.deps.DomainController.Dial(ctx, *rec, l.c.DC)
	if err != nil {
		return step.StepResult{}, l.noAnswer(ctx, err)
	}
	defer func() { _ = dc.Close() }()
	name := strings.TrimSuffix(l.c.Account, "$")
	settled, absent, err := l.settled(ctx, dc, name)
	switch {
	case err != nil:
		return step.StepResult{}, err
	case settled:
		return l.done(ctx, l.settledOutcome(absent))
	}
	admin, ok := l.s.heldCredential(l.op.ID)
	switch {
	case !ok:
		return step.StepResult{}, l.fail(ctx, http.StatusConflict, "no administrator credential is held for the leave, which was resumed after a restart or on another node")
	case !l.c.Attempted:
		l.c.Attempted = true
		return step.StepResult{More: true}, nil
	}
	if l.p.Delete {
		err = dc.Delete(ctx, admin, name)
	} else {
		err = dc.Disable(ctx, admin, name)
	}
	switch {
	case errors.Is(err, netlogon.ErrNoAccount):
		// Someone else removed the account since the read: the leave did
		// nothing to it.
		return l.done(ctx, apiv1.LeaveUnchanged)
	case err == nil:
	case errors.Is(err, netlogon.ErrRejected):
		return step.StepResult{}, l.fail(ctx, http.StatusServiceUnavailable, fmt.Sprintf("domain controller %s refused to %s %s: %v", l.c.DC, l.verb(), l.c.Account, err))
	default:
		// The write may have reached the controller; the next turn's read
		// settles it.
		return step.StepResult{}, l.noAnswer(ctx, err)
	}
	if settled, absent, err = l.settled(ctx, dc, name); err != nil {
		return step.StepResult{}, err
	}
	if !settled {
		return step.StepResult{}, l.noAnswer(ctx, fmt.Errorf("domain controller %s does not yet read %s %s", l.c.DC, l.c.Account, l.outcome()))
	}
	return l.done(ctx, l.settledOutcome(absent))
}

// settled reads the account at dc, bound with the directory record's bind
// credential, and reports whether the leave has nothing left to do to it, and
// whether that is because it is absent: absent, or disabled when the leave
// disables. A record whose bind credential was unset since the first turn
// fails the leave.
func (l *leaving) settled(ctx context.Context, dc netlogon.DC, name string) (settled, absent bool, err error) {
	rec := l.st.Directory
	err = l.s.needBindCredential(ctx, rec, func(detail string) error { return l.fail(ctx, http.StatusConflict, detail) })
	if err != nil {
		return false, false, err
	}
	pw, err := l.s.bindPassword(ctx, rec.BindCredential)
	if err != nil {
		return false, false, err
	}
	defer clear(pw)
	a, err := dc.Account(ctx, identity.JoinCredential{User: rec.BindName, Password: pw}, name)
	switch {
	case errors.Is(err, netlogon.ErrNoAccount):
		return true, true, nil
	case errors.Is(err, netlogon.ErrRejected):
		return false, false, l.fail(ctx, http.StatusServiceUnavailable, fmt.Sprintf("domain controller %s refused the directory's bind to read %s: %v", l.c.DC, l.c.Account, err))
	case err != nil:
		return false, false, l.noAnswer(ctx, err)
	}
	return a.Disabled && !l.p.Delete, false, nil
}

// settledOutcome is what the leave did to an account it reads settled,
// absent or not: unchanged unless the leave sent its change, and unchanged
// for an absent account a disabling leave never deletes.
//
// decision: a deleting leave that sent its delete and reads the account
// absent reports it deleted, though another administrator may have deleted it
// first, since the controller's answer does not say who did. Overturned if the
// result must tell the two apart; the delete's own answer then has to be
// recorded before the read.
func (l *leaving) settledOutcome(absent bool) apiv1.LeaveOutcome {
	if !l.c.Attempted || absent && !l.p.Delete {
		return apiv1.LeaveUnchanged
	}
	return l.outcome()
}

// outcome is what the leave does to the account.
func (l *leaving) outcome() apiv1.LeaveOutcome {
	if l.p.Delete {
		return apiv1.LeaveDeleted
	}
	return apiv1.LeaveDisabled
}

// verb is what the leave does to the account, as a verb.
func (l *leaving) verb() string {
	if l.p.Delete {
		return "delete"
	}
	return "disable"
}

// done ends the leave with its result: the account, the controller, the
// outcome, the service names and the shares whose min_proof is ticket.
func (l *leaving) done(ctx context.Context, outcome apiv1.LeaveOutcome) (step.StepResult, error) {
	shares, err := l.s.ticketShares(ctx)
	if err != nil {
		return step.StepResult{}, err
	}
	result, err := json.Marshal(apiv1.LeaveDomainResult{Account: l.c.Account, DC: l.c.DC, Outcome: outcome, Names: l.c.Names, Shares: shares})
	if err != nil {
		return step.StepResult{}, err
	}
	next, err := json.Marshal(l.c)
	if err != nil {
		return step.StepResult{}, err
	}
	return step.StepResult{Next: next, Done: true, Result: result}, nil
}

// noAnswer records when the pinned controller first went unanswered and
// fails the leave, naming it, once it has gone unanswered for an hour; below
// the hour it answers errUnanswered, and the next turn asks again.
func (l *leaving) noAnswer(ctx context.Context, err error) error {
	now := l.s.deps.Clock.Now()
	if l.c.Unanswered.IsZero() {
		l.c.Unanswered = now
		l.s.logger.Warn("identity: the leave's domain controller did not answer", "dc", l.c.DC, "err", err)
	}
	if now.Sub(l.c.Unanswered) < unanswered {
		return errUnanswered
	}
	name := l.c.DC
	if name == "" && l.st.Directory != nil {
		name = l.st.Directory.Realm
	}
	return l.fail(ctx, http.StatusServiceUnavailable, fmt.Sprintf("domain controller %s unanswered for %v: %v", name, unanswered, err))
}

// fail answers the problem that fails a leave whose unjoin committed: the
// installation has left the domain, and the problem names the account, what
// was not done to it, its service names and the shares whose min_proof is
// ticket, for an administrator to finish by hand. It writes nothing.
func (l *leaving) fail(ctx context.Context, status int, detail string) error {
	shares, err := l.s.ticketShares(ctx)
	if err != nil {
		return err
	}
	names := append(append([]string{l.c.Account}, l.c.Names...), shares...)
	return leaveProblem(status, "",
		fmt.Sprintf("the installation has left the domain, but %s was not %sd: %s; %s it by hand", l.c.Account, l.verb(), detail, l.verb()),
		names...)
}

// ticketShares is the names of the shares whose export policy's min_proof is
// ticket, which admit after a leave only callers whose ticket an imported key
// covers.
func (s *Server) ticketShares(ctx context.Context) ([]string, error) {
	var out []string
	for sh, err := range s.deps.ControlPlane.Shares(ctx) {
		if err != nil {
			return nil, err
		}
		p, err := s.deps.ControlPlane.ExportPolicy(ctx, sh.ID)
		if err != nil {
			return nil, err
		}
		if p.MinProof == entity.ProofTicket {
			out = append(out, sh.Name)
		}
	}
	return out, nil
}
