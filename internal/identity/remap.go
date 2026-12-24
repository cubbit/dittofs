package identity

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"maps"
	"net/http"
	"strconv"

	"github.com/google/uuid"

	"github.com/cubbit/dittofs/internal/identity/directory"
	"github.com/cubbit/dittofs/internal/identity/idmap"
	"github.com/cubbit/dittofs/internal/node/step"
	"github.com/cubbit/dittofs/pkg/identity"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/node/apiv1"
	"github.com/cubbit/dittofs/pkg/settings"
)

// remapBatch is how many principal records one turn of a remap walks.
//
// ponytail: a fixed 64, each principal its own transaction and, under
// attributes, its own directory query, so a turn stays within a few of the
// directory's 5-second query timeouts only while the directory answers
// quickly. Size the turn by time spent when a slow directory shows turns
// outliving the runner's claim.
const remapBatch = 64

// reportCap is the bytes a remap's report holds, the 64 KiB a change holds
// (RFC 23 §6); reportHead of them are kept for its counts, ETag and Last, so
// its lists are cut at reportCap - reportHead.
const (
	reportCap  = 64 << 10
	reportHead = 1 << 10
)

// remapCursor is a remap's durable cursor, recorded as the operation's Step
// after each turn: what its first turn read (the ID source, the id_range,
// the directory record as JSON, and the IDMap record's domain SID and past
// table, which a turn reads again once a mint has moved them), where the
// walk is (in the group records once Groups is set, past After), and the
// report so far with the bytes its lists hold and the last principal they
// name.
type remapCursor struct {
	Started   bool              `json:"started"`
	Source    identity.IDSource `json:"source"`
	Range     entity.IDRange    `json:"range"`
	Directory json.RawMessage   `json:"directory,omitempty"`
	Waits     int               `json:"waits,omitempty"` // the turns spent waiting for this node to apply Directory
	DomainSID string            `json:"domain_sid,omitempty"`
	Past      map[uint32]uint32 `json:"past,omitempty"`
	Groups    bool              `json:"groups"`
	After     entity.Principal  `json:"after,omitzero"` // zero, which does not marshal, before the walk's first record
	Walked    int64             `json:"walked"`
	Size      int               `json:"size"`
	Listed    string            `json:"listed,omitempty"`
	Report    apiv1.RemapIDsReport
}

func remapCursorOf(op entity.Operation) (remapCursor, error) {
	var c remapCursor
	if len(op.Step) == 0 {
		return c, nil
	}
	return c, json.Unmarshal(op.Step, &c)
}

// remapParams is op's parameters.
func remapParams(op entity.Operation) (apiv1.RemapIDsParams, error) {
	var p apiv1.RemapIDsParams
	if len(op.Params) == 0 {
		return p, nil
	}
	return p, json.Unmarshal(op.Params, &p)
}

func remapProblem(status int, detail string) *apiv1.Problem {
	return &apiv1.Problem{Status: status, Title: "the IDs were not remapped", Detail: detail}
}

// RemapIDsStep runs one turn of an installation.remap-ids operation. Its
// first turn reads identity.id_source, its ETag, identity.id_range and the
// IDMap record once, and every later turn judges by what it read. Each turn
// walks the next remapBatch user records, then group records, after the
// cursor, and for each directory principal, named or not, computes the
// number its source gives it: under attributes its entry's uidNumber or
// gidNumber, read fresh from the directory and never stored in the shared
// directory cache, an entry gone being skipped and keeping its number;
// under sssd its SID's formula ID, where the formula gives one. A number
// that differs from the stored one is rewritten in a transaction of its
// own, which re-reads the record and the number's holder, tracked, and
// writes one audit record naming the principal and both numbers; a held
// number is left and reported, and two principals each needing the other's
// number are reported as a swap and left. Nothing is allocated. A dry run,
// op.Params' Check, writes nothing, and under sssd also lists each
// principal whose stored number names no one. The report, cut at reportCap,
// is the operation's result.
//
// An unreachable directory, or none, fails the operation under attributes,
// its result the report of the principals judged before; a rerun skips the
// principals already at their number, since no cursor is kept across runs.
// Under attributes each turn waits until this node has applied the
// directory record the run read at its start: the operation fails 409 if
// the stored record has changed since, and 503, retryable, after
// remapDirectoryWaits turns waiting. A turn whose transaction finds
// the IDMap record moved since the cursor read it, a mint having raised the
// past table or replaced the domain SID, ends there, and the next turn
// judges by the record as it now stands.
//
// decision: a run that stops between a rewrite's commit and its turn's
// cursor, a crash or a lost claim, loses that rewrite from the report: the
// rerun finds the principal at its number already. The audit records, one
// per rewrite and each naming the operation, are the complete list.
// Overturned if the report must stand alone, which would commit the cursor
// with each rewrite.
//
// ponytail: each rewrite raises the principals generation on its own, so
// every node's caller cache empties once per rewrite while the remap runs.
// Raise the generation once per batch of rewrites when a remap of 10^5
// principals shows that miss rate in admission's cost.
func (s *Server) RemapIDsStep(ctx context.Context, op entity.Operation) (step.StepResult, error) {
	params, err := remapParams(op)
	if err != nil {
		return step.StepResult{}, remapProblem(http.StatusBadRequest, fmt.Sprintf("the parameters do not decode: %v", err))
	}
	c, err := remapCursorOf(op)
	if err != nil {
		return step.StepResult{}, fmt.Errorf("%w: the remap's cursor: %w", step.ErrStepFailed, err)
	}
	if s.deps.ControlPlane == nil {
		return step.StepResult{}, fmt.Errorf("%w: no control plane", step.ErrStepFailed)
	}
	st := s.state.Load()
	if st == nil {
		return step.StepResult{}, errNotApplied
	}
	if !c.Started {
		after, err := entity.ParsePrincipal(params.After)
		if params.After != "" && err != nil {
			return step.StepResult{}, remapProblem(http.StatusBadRequest, fmt.Sprintf("after: %v", err))
		}
		etag, err := s.remapStart(ctx, &c)
		if err != nil {
			return step.StepResult{}, err
		}
		c.After, c.Groups = after, after.Kind == entity.PrincipalGroup
		if params.Check {
			c.Report.ETag = etag
		}
	}
	if c.Source.Source != identity.SourceSSSD {
		if applied, _ := json.Marshal(st.Directory); !bytes.Equal(applied, c.Directory) {
			return s.remapAwaitDirectory(ctx, c)
		}
		c.Waits = 0
	}
	w := remapWalk{s: s, op: op, check: params.Check, c: &c, st: c.judging(st)}
	done, err := w.turn(ctx)
	var moved *idMapMoved
	switch {
	case errors.As(err, &moved):
		c.DomainSID, c.Past = moved.m.DomainSID, moved.m.PastTable
	case err != nil:
		if _, fails := step.Failure(err); fails {
			res, _ := json.Marshal(c.Report) // the report holds strings and numbers, which always marshal
			return step.StepResult{Result: res}, err
		}
		return step.StepResult{}, err
	case done:
		res, err := json.Marshal(c.Report)
		return step.StepResult{Done: true, Result: res}, err
	}
	b, err := json.Marshal(c)
	return step.StepResult{Next: b, More: true}, err
}

// remapDirectoryWaits is how many turns a remap waits for this node to apply
// the directory record it started under, one each reconcile pass of about a
// second: far past an apply's own delay, short of an operator's patience.
const remapDirectoryWaits = 60

// remapAwaitDirectory is a turn under attributes while this node has not
// applied c's directory record, so no number is read from a directory the
// remap was not started under. Neither a remap nor its check can be
// cancelled, and each holds its target, so the wait is bounded: a stored
// record changed since the start, which a check does not refuse, is never
// the one the remap waits for and fails it 409; a record this node does not
// apply, which a run's own guard keeps from being changed, fails it 503,
// retryable, after remapDirectoryWaits turns. Each failure carries the
// report so far.
func (s *Server) remapAwaitDirectory(ctx context.Context, c remapCursor) (step.StepResult, error) {
	stored, err := s.storedDirectory(ctx)
	if err != nil {
		return step.StepResult{}, err
	}
	res, _ := json.Marshal(c.Report) // the report holds strings and numbers, which always marshal
	switch c.Waits++; {
	case !bytes.Equal(stored, c.Directory):
		return step.StepResult{Result: res}, remapProblem(http.StatusConflict, "the directory record changed since the remap started; start it again")
	case c.Waits > remapDirectoryWaits:
		p := remapProblem(http.StatusServiceUnavailable, fmt.Sprintf("this node has not applied the directory record the remap started under after %d turns; check the node's directory health and start it again", remapDirectoryWaits))
		p.Retryable = true
		return step.StepResult{Result: res}, p
	}
	b, err := json.Marshal(c)
	return step.StepResult{Next: b}, err // More unset: the next turn waits for the next reconcile pass
}

// idMapMoved ends a remap's turn whose transaction found the IDMap record,
// m, moved from the one the cursor judges by.
type idMapMoved struct{ m entity.IDMap }

func (e *idMapMoved) Error() string { return "identity: the IDMap record moved under the remap" }

// RemapIDsProgress is a remap's progress, read from its cursor: the
// principal records it has walked, out of a total no record keeps.
func (s *Server) RemapIDsProgress(_ context.Context, op entity.Operation) apiv1.Progress {
	c, _ := remapCursorOf(op) // a cursor that does not decode reads as none walked
	phase := "users"
	if c.Groups {
		phase = "groups"
	}
	return apiv1.Progress{Phase: phase, Done: c.Walked, Total: -1, Unit: "principals"}
}

// remapStart reads, once, what the remap judges by: identity.id_source, the
// default where no row sets it, with its ETag, "0" for no row; the
// id_range; the directory record; and the IDMap record's domain SID and past
// table. The operation's running row, written before this first turn, keeps
// the source and the directory record as read for the whole run
// (remapRunning).
//
// decision: with no identity.id_source row the ETag is "0", which a run's
// If-Match then matches, though no record holds that tag: a setting's
// generation never repeats and is never 0, so "0" can name only the absent
// row, and a row put since refuses the run 412. Overturned if a generation
// can ever be 0.
func (s *Server) remapStart(ctx context.Context, c *remapCursor) (etag string, err error) {
	if c.Directory, err = s.storedDirectory(ctx); err != nil {
		return "", err
	}
	return etag, s.deps.ControlPlane.Write(ctx, entity.WriteMeta{}, func(tx entity.ControlPlaneTx) error {
		c.Source, etag = identity.DefaultIDSource(), `"0"`
		row, found, err := tx.Setting(entity.SettingScope{Kind: entity.ScopeInstallation}, identity.IDSourceSetting)
		if err != nil {
			return err
		}
		if found {
			if err := json.Unmarshal(row.Value, &c.Source); err != nil {
				return fmt.Errorf("%w: read %s: %w", step.ErrStepFailed, identity.IDSourceSetting, err)
			}
			etag = `"` + strconv.FormatUint(row.Generation, 10) + `"`
		}
		if c.Range, err = storedIDRange(tx); err != nil {
			return err
		}
		in, err := tx.Installation()
		if err != nil {
			return err
		}
		c.DomainSID, c.Past, c.Started = in.IDMap.DomainSID, in.IDMap.PastTable, true
		return nil
	})
}

// storedDirectory is the directory record the installation's settings hold,
// as JSON, "null" for none, decoded as the node's settings read decodes it.
func (s *Server) storedDirectory(ctx context.Context) (json.RawMessage, error) {
	rows := s.deps.ControlPlane.Settings(ctx, entity.SettingScope{Kind: entity.ScopeInstallation})
	snap, _, err := settings.Read(ctx, settingRows(rows), settings.Table{DirectorySection()}, entity.NodeID{})
	if err != nil {
		return nil, err
	}
	rec, err := DirectoryOf(snap, entity.NodeID{}) // nil when no row is stored
	if err != nil {
		return nil, fmt.Errorf("%w: the directory record does not read: %w", step.ErrStepFailed, err)
	}
	return json.Marshal(rec)
}

// settingRows is the installation's settings as the one full listing
// settings.Read makes, which always starts from the first.
type settingRows iter.Seq2[entity.Setting, error]

func (r settingRows) AllSettings(context.Context, entity.SettingKey) iter.Seq2[entity.Setting, error] {
	return iter.Seq2[entity.Setting, error](r)
}

// judging is st as the remap judges by: the ID source and id_range c read,
// and the plan its domain SID and past table give.
func (c *remapCursor) judging(st *State) *State {
	j := *st
	j.Settings.IDSource, j.Settings.IDRange = c.Source, c.Range
	j.idMap = entity.IDMap{DomainSID: c.DomainSID, PastTable: c.Past}
	j.plan = idmap.SourcePlan(c.Source, c.DomainSID, c.Past)
	return &j
}

// remapWalk is one turn of a remap: its operation, whether it is a dry run,
// its cursor, and the State it judges by.
type remapWalk struct {
	s     *Server
	op    entity.Operation
	check bool
	c     *remapCursor
	st    *State
}

// record is one principal record the walk reads.
type record struct {
	p   entity.Principal
	ids entity.ProtocolIDs
}

// turn walks up to remapBatch records after the cursor, users then groups,
// and reports whether the walk has ended.
func (w *remapWalk) turn(ctx context.Context) (bool, error) {
	cp := w.s.deps.ControlPlane
	n := 0
	walk := func(seq iter.Seq2[record, error]) (bool, error) {
		for r, err := range seq {
			if err != nil {
				return false, err
			}
			if n == remapBatch {
				return false, nil
			}
			if err := w.judge(ctx, r); err != nil {
				return false, err
			}
			w.c.After, w.c.Walked, n = r.p, w.c.Walked+1, n+1
		}
		return true, nil
	}
	if !w.c.Groups {
		ended, err := walk(recordsOf(cp.UserRecords(ctx, w.c.After.ID), func(u entity.User) record { return record{u.Principal, u.IDs} }))
		if err != nil || !ended {
			return false, err
		}
		w.c.Groups, w.c.After = true, entity.Principal{}
	}
	return walk(recordsOf(cp.GroupRecords(ctx, w.c.After.ID), func(g entity.Group) record { return record{g.Principal, g.IDs} }))
}

// recordsOf is seq's records as the walk reads them.
func recordsOf[T any](seq iter.Seq2[T, error], of func(T) record) iter.Seq2[record, error] {
	return func(yield func(record, error) bool) {
		for v, err := range seq {
			if !yield(of(v), err) {
				return
			}
		}
	}
}

// schemeOf is the scheme p's own number is in: a gid for a group, a uid for
// a user.
func schemeOf(p entity.Principal) entity.ProtocolScheme {
	if p.Kind == entity.PrincipalGroup {
		return entity.SchemeGID
	}
	return entity.SchemeUID
}

// numberOf is the number ids hold in scheme; false for none.
func numberOf(ids entity.ProtocolIDs, scheme entity.ProtocolScheme) (uint32, bool) {
	v, ok := spellingOf(ids, scheme)
	if !ok {
		return 0, false
	}
	n, err := strconv.ParseUint(v, 10, 32)
	return uint32(n), err == nil
}

// remapEntries is what the walk reports of one principal, listed whole or
// not at all.
type remapEntries struct {
	rewrite *apiv1.RemapRewrite
	held    *apiv1.RemapHeld
	swap    *apiv1.RemapSwap
	skipped *apiv1.RemapSkipped
	noOne   []apiv1.RemapNoOne
}

// judge judges r and adds what it finds to the report: under a dry run of
// sssd each number it holds that names no one, and, for a directory
// principal, a rewrite, made unless a dry run, a held number, a swap or a
// skipped entry.
func (w *remapWalk) judge(ctx context.Context, r record) error {
	var e remapEntries
	kind := r.p.Kind.String()
	if w.check && w.st.sssd() {
		for _, scheme := range []entity.ProtocolScheme{entity.SchemeUID, entity.SchemeGID} {
			if n, ok := numberOf(r.ids, scheme); ok && !w.st.namedBy(r.ids, n) {
				e.noOne = append(e.noOne, apiv1.RemapNoOne{Principal: r.p.ID.String(), Kind: kind, Scheme: scheme.String(), Number: n})
			}
		}
	}
	scheme := schemeOf(r.p)
	cur, numbered := numberOf(r.ids, scheme)
	if has(r.ids, entity.SchemeDir) && numbered {
		want, gives, skip, err := w.target(ctx, r)
		switch {
		case err != nil:
			return err
		case skip != "":
			e.skipped = &apiv1.RemapSkipped{Principal: r.p.ID.String(), Kind: kind, Number: cur, Reason: skip}
		case gives && want != cur:
			if err := w.move(ctx, r, scheme, cur, want, &e); err != nil {
				return err
			}
		}
	}
	w.add(r.p, e)
	return nil
}

// The reasons a remap under attributes skips a directory principal, which
// keeps its number.
const (
	skipGone     = "the entry is gone from the directory"
	skipNoNumber = "the entry holds no number"
)

// target is the number r's source gives it, and whether it gives one: under
// sssd the formula ID of its SID, under attributes its entry's uidNumber or
// gidNumber, read fresh, skip naming why it gives none: an entry no longer
// there, or one holding no number. A directory that does not answer, or
// none, fails the operation.
func (w *remapWalk) target(ctx context.Context, r record) (want uint32, gives bool, skip string, err error) {
	if w.st.sssd() {
		b, ok := spellingOf(r.ids, entity.SchemeSID)
		if !ok {
			return 0, false, "", nil
		}
		n, _, miss := w.st.plan.IDOfSID([]byte(b))
		return n, miss == idmap.MissNone, "", nil
	}
	if w.st.dir == nil {
		return 0, false, "", remapProblem(http.StatusConflict, "the source is attributes, and no directory is configured on this node to read the entries' numbers from")
	}
	entryID, _ := spellingOf(r.ids, entity.SchemeDir)
	// decision: the entry is read from the directory client itself, never
	// through the shared directory cache, so the walk neither serves a
	// cached number nor evicts the entries sign-ins use.
	a, found, err := w.st.dir.client.Lookup(ctx, directory.ByEntryID, []byte(entryID))
	switch {
	case err != nil && ctx.Err() != nil:
		return 0, false, "", ctx.Err() // the turn was stopped, not answered: run it again
	case err != nil:
		return 0, false, "", remapProblem(http.StatusServiceUnavailable, fmt.Sprintf("the directory did not answer for %s: %v", r.p, err))
	case !found:
		return 0, false, skipGone, nil
	}
	num := a.UID
	if r.p.Kind == entity.PrincipalGroup {
		num = a.GID
	}
	if num == nil {
		return 0, false, skipNoNumber, nil
	}
	return *num, true, "", nil
}

// errNoRewrite ends a remap's transaction that writes nothing, so it
// commits nothing and records no audit.
var errNoRewrite = errors.New("identity: nothing to rewrite")

// move judges moving r's number in scheme from cur to want and, unless a dry
// run, makes the move: a reserved want is reported held by no one; a want
// another principal holds is reported held, or a swap when that holder is a
// directory principal whose source gives it cur. The holder is found before
// the transaction, with its own target, and the transaction re-reads r's
// record and want's holder, tracked; a holder other than the one found is
// reported held, never judged a swap.
func (w *remapWalk) move(ctx context.Context, r record, scheme entity.ProtocolScheme, cur, want uint32, e *remapEntries) error {
	id, kind := r.p.ID.String(), r.p.Kind.String()
	if _, reserved := reservedIDs[want]; reserved || want == entity.NoID {
		e.held = &apiv1.RemapHeld{Principal: id, Kind: kind, Scheme: scheme.String(), Want: want}
		return nil
	}
	spelled := entity.ProtocolID{Scheme: scheme, Value: strconv.FormatUint(uint64(want), 10)}
	holder, swap, err := w.swapWith(ctx, spelled, r.p, scheme, cur)
	if err != nil {
		return err
	}
	if w.s.beforeRemapWrite != nil {
		w.s.beforeRemapWrite(r.p)
	}
	var rec entity.AuditRecord
	err = w.s.deps.ControlPlane.Write(ctx, entity.WriteMeta{Audit: &rec}, func(tx entity.ControlPlaneTx) error {
		*e = remapEntries{noOne: e.noOne}
		if w.st.sssd() {
			in, err := tx.Installation()
			if err != nil {
				return err
			}
			if in.IDMap.DomainSID != w.c.DomainSID || !maps.Equal(in.IDMap.PastTable, w.c.Past) {
				return &idMapMoved{in.IDMap}
			}
		}
		ids, gen, live, err := recordIn(tx, r.p)
		if err != nil {
			return err
		}
		if !live {
			return errNoRewrite
		}
		if n, ok := numberOf(ids, scheme); !ok || n != cur {
			return errNoRewrite // changed since the walk read it: the next run judges it
		}
		h, held, err := tx.Holding(spelled)
		if err != nil {
			return err
		}
		switch {
		case held && h == holder && swap:
			// Each swap is found from both of its principals; the first
			// in ID order reports it.
			if string(r.p.ID[:]) < string(h.ID[:]) {
				e.swap = &apiv1.RemapSwap{A: id, B: h.ID.String(), Scheme: scheme.String(), ANumber: cur, BNumber: want}
			}
			return errNoRewrite
		case held && h != r.p:
			e.held = &apiv1.RemapHeld{Principal: id, Kind: kind, Scheme: scheme.String(), Want: want, Holder: h.ID.String()}
			return errNoRewrite
		}
		e.rewrite = &apiv1.RemapRewrite{Principal: id, Kind: kind, Scheme: scheme.String(), Old: cur, New: want}
		if w.check {
			return errNoRewrite
		}
		after, err := rewrite(tx, r.p, ids, gen, spelled)
		if err != nil {
			return err
		}
		change, err := json.Marshal(map[string][2]uint32{"spec." + scheme.String(): {cur, want}})
		if err != nil {
			return err
		}
		ref := entity.ResourceUser
		if r.p.Kind == entity.PrincipalGroup {
			ref = entity.ResourceGroup
		}
		rec = entity.AuditRecord{Actor: w.op.Account, Target: entity.ResourceRef{Kind: ref, ID: r.p.ID[:]},
			Before: gen, After: after, Change: change, Outcome: []byte(uuid.UUID(w.op.ID).String())}
		return nil
	})
	if errors.Is(err, errNoRewrite) {
		return nil
	}
	return err
}

// swapWith is the principal holding spelled, outside any transaction, and
// whether it and p form a swap: it is a directory principal other than p
// whose source gives it cur, p's own number in scheme. No holder, or a
// holder whose record is gone, is no swap. Only a user holds a uid and only
// a group a gid (the store refuses either on any other kind), so a holder is
// of p's kind.
func (w *remapWalk) swapWith(ctx context.Context, spelled entity.ProtocolID, p entity.Principal, scheme entity.ProtocolScheme, cur uint32) (entity.Principal, bool, error) {
	var h entity.Principal
	var ids entity.ProtocolIDs
	err := w.s.deps.ControlPlane.Write(ctx, entity.WriteMeta{}, func(tx entity.ControlPlaneTx) error {
		var held bool
		var err error
		if h, held, err = tx.Holding(spelled); err != nil || !held {
			return err
		}
		ids, _, _, err = recordIn(tx, h)
		return err
	})
	if err != nil || h == p || !has(ids, entity.SchemeDir) {
		return h, false, err
	}
	want, gives, _, err := w.target(ctx, record{h, ids})
	return h, gives && want == cur, err
}

// recordIn is p's spellings and generation as tx reads its record, tracked;
// live false for none, or one marked deleted.
func recordIn(tx entity.ControlPlaneTx, p entity.Principal) (entity.ProtocolIDs, uint64, bool, error) {
	if p.Kind == entity.PrincipalGroup {
		g, ok, err := tx.Group(p)
		return g.IDs, g.Generation, ok, err
	}
	u, ok, err := tx.User(p)
	return u.IDs, u.Generation, ok, err
}

// rewrite writes p's record, read at gen with ids, holding spelled in place
// of its number in spelled's scheme, and returns the record's new
// generation. The write keeps p's ID and raises the principals generation.
func rewrite(tx entity.ControlPlaneTx, p entity.Principal, ids entity.ProtocolIDs, gen uint64, spelled entity.ProtocolID) (uint64, error) {
	next := make(entity.ProtocolIDs, 0, len(ids))
	for _, id := range ids {
		if id.Scheme == spelled.Scheme {
			id = spelled
		}
		next = append(next, id)
	}
	if p.Kind == entity.PrincipalGroup {
		g, _, err := tx.Group(p)
		if err != nil {
			return 0, err
		}
		g.IDs = next
		return tx.PutGroup(g, gen, entity.Alloc{})
	}
	u, _, err := tx.User(p)
	if err != nil {
		return 0, err
	}
	u.IDs = next
	return tx.PutUser(u, gen, entity.Alloc{})
}

// add counts e and lists it in the report, whole, unless the lists would
// pass reportCap - reportHead; the first principal that would cuts the
// report, which names the last principal listed before it.
func (w *remapWalk) add(p entity.Principal, e remapEntries) {
	rp, c := &w.c.Report, &w.c.Report.Counts
	var size int
	measure := func(v any) {
		b, _ := json.Marshal(v) // the report's entries hold strings and numbers, which always marshal
		size += len(b) + 1      // and its comma
	}
	count := func(n *int, v any) {
		*n++
		measure(v)
	}
	if e.rewrite != nil {
		count(&c.Rewritten, e.rewrite)
	}
	if e.held != nil {
		count(&c.Held, e.held)
	}
	if e.swap != nil {
		count(&c.Swaps, e.swap)
	}
	if e.skipped != nil {
		count(&c.Skipped, e.skipped)
	}
	for _, n := range e.noOne {
		count(&c.NamesNoOne, n)
	}
	if size == 0 || rp.Last != "" {
		return
	}
	if w.c.Size+size > reportCap-reportHead {
		rp.Last = w.c.Listed
		return
	}
	w.c.Size += size
	w.c.Listed = p.String()
	if e.rewrite != nil {
		rp.Rewrites = append(rp.Rewrites, *e.rewrite)
	}
	if e.held != nil {
		rp.Held = append(rp.Held, *e.held)
	}
	if e.swap != nil {
		rp.Swaps = append(rp.Swaps, *e.swap)
	}
	if e.skipped != nil {
		rp.Skipped = append(rp.Skipped, *e.skipped)
	}
	rp.NamesNoOne = append(rp.NamesNoOne, e.noOne...)
}

// remapRunning refuses, 409 operation_running naming it, while an
// installation.remap-ids that is not a dry run runs on the installation,
// read tracked in tx, so neither the source a run applies nor the domain
// whose SIDs it maps changes under it. A running dry run refuses nothing.
// An operation whose parameters do not decode is taken for a run.
//
// decision: the guard covers identity.id_source and the directory record,
// the two rows the RFCs name. A domain join or leave, another kind, runs
// beside a remap, and the run keeps judging by the domain SID it read; a
// mint that replaces the domain SID or raises the past table is caught at
// each rewrite (idMapMoved). Overturned if a join or leave during a run is
// seen to leave principals at numbers of the old domain, which would refuse
// them here too.
func remapRunning(tx entity.ControlPlaneTx) error {
	in, err := tx.Installation()
	if err != nil {
		return err
	}
	op, ok, err := tx.RunningOperation(string(apiv1.OpRemapIDs), entity.ResourceRef{Kind: entity.ResourceInstallation, ID: in.ID[:]})
	if err != nil || !ok {
		return err
	}
	if p, err := remapParams(op); err == nil && p.Check {
		return nil
	}
	return &entity.OperationRunningError{ID: op.ID}
}
