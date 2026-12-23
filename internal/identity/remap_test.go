package identity_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"

	"github.com/cubbit/dittofs/internal/identity"
	"github.com/cubbit/dittofs/internal/identity/directory"
	"github.com/cubbit/dittofs/internal/node/step"
	pid "github.com/cubbit/dittofs/pkg/identity"
	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/node/apiv1"
	"github.com/cubbit/dittofs/pkg/sim"
)

// remapMaxTurns bounds the turns a test drives one remap through, far past
// any walk these tests make.
const remapMaxTurns = 1000

// useSource writes src as the store's identity.id_source, which a remap
// reads at its start, and applies it with the default id_range, as the
// node's reconcile would.
func (e *sssdEnv) useSource(t *testing.T, src pid.IDSource) {
	t.Helper()
	b, err := json.Marshal(src)
	if err != nil {
		t.Fatal(err)
	}
	cp := e.st.ControlPlane()
	scope := entity.SettingScope{Kind: entity.ScopeInstallation}
	var gen uint64
	for s, err := range cp.Settings(context.Background(), scope) {
		if err != nil {
			t.Fatal(err)
		}
		if s.Key == pid.IDSourceSetting {
			gen = s.Generation
		}
	}
	if _, err := cp.PutSetting(context.Background(), entity.Setting{Scope: scope, Key: pid.IDSourceSetting, Value: b}, gen); err != nil {
		t.Fatalf("put %s: %v", pid.IDSourceSetting, err)
	}
	e.s.UseControlPlane(cp)
	e.storeDirectory(t, &e.rec)
	wasSSSD := src.Source == pid.SourceSSSD
	e.apply(t, src, entity.IDRange{})
	if wasSSSD {
		e.awaitRead(t)
	}
}

// storeDirectory writes rec, nil for none, as the installation's
// identity.directory rows, as a settings write would leave them, each field
// a row but a null one; the rows rec does not hold are deleted.
func (e *dirPrincipals) storeDirectory(t *testing.T, rec *directory.Record) {
	t.Helper()
	cp := e.st.ControlPlane()
	scope := entity.SettingScope{Kind: entity.ScopeInstallation}
	held := map[string]uint64{}
	for s, err := range cp.Settings(context.Background(), scope) {
		if err != nil {
			t.Fatal(err)
		}
		held[s.Key] = s.Generation
	}
	fields := map[string]json.RawMessage{}
	if rec != nil {
		b, err := json.Marshal(rec)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(b, &fields); err != nil {
			t.Fatal(err)
		}
	}
	for k, gen := range held {
		if f, ok := strings.CutPrefix(k, identity.DirectorySectionName+"."); ok && (fields[f] == nil || string(fields[f]) == "null") {
			if err := cp.DeleteSetting(context.Background(), scope, k, gen); err != nil {
				t.Fatalf("delete %s: %v", k, err)
			}
		}
	}
	for f, v := range fields {
		if string(v) == "null" {
			continue
		}
		k := identity.DirectorySectionName + "." + f
		if _, err := cp.PutSetting(context.Background(), entity.Setting{Scope: scope, Key: k, Value: v}, held[k]); err != nil {
			t.Fatalf("put %s: %v", k, err)
		}
	}
}

// remapOp is a new installation.remap-ids operation, a dry run with check,
// listing after the principal after names, none for "".
func remapOp(t *testing.T, check bool, after string) entity.Operation {
	t.Helper()
	b, err := json.Marshal(apiv1.RemapIDsParams{Check: check, After: after})
	if err != nil {
		t.Fatal(err)
	}
	return entity.Operation{ID: entity.OperationID(uuid.New()), Kind: string(apiv1.OpRemapIDs), Params: b}
}

// remap drives op through RemapIDsStep, each turn handed the last one's
// cursor as the runner hands it, to its end, and returns its report, or the
// error a turn answered with the report it answered beside it, if any.
func (e *dirPrincipals) remap(t *testing.T, op entity.Operation) (apiv1.RemapIDsReport, error) {
	t.Helper()
	for range remapMaxTurns {
		res, err := e.s.RemapIDsStep(context.Background(), op)
		var r apiv1.RemapIDsReport
		if len(res.Result) > 0 {
			if err := json.Unmarshal(res.Result, &r); err != nil {
				t.Fatalf("the remap's result %s: %v", res.Result, err)
			}
		}
		if err != nil || res.Done {
			return r, err
		}
		op.Step = res.Next
	}
	t.Fatalf("the remap did not end within %d turns", remapMaxTurns)
	return apiv1.RemapIDsReport{}, nil
}

// mustRemap is remap, failing the test on an error.
func (e *dirPrincipals) mustRemap(t *testing.T, op entity.Operation) apiv1.RemapIDsReport {
	t.Helper()
	r, err := e.remap(t, op)
	if err != nil {
		t.Fatalf("remap (check %s): %v", op.Params, err)
	}
	return r
}

// audited is every audit record whose outcome names op.
func (e *dirPrincipals) audited(t *testing.T, op entity.Operation) []entity.AuditRecord {
	t.Helper()
	var out []entity.AuditRecord
	for r, err := range e.st.ControlPlane().AuditRecords(context.Background(), entity.AuditFilter{}, nil) {
		if err != nil {
			t.Fatal(err)
		}
		if string(r.Outcome) == uuid.UUID(op.ID).String() {
			out = append(out, r)
		}
	}
	return out
}

// highWater is the store's uid and gid counters.
func (e *dirPrincipals) highWater(t *testing.T) (uid, gid uint32) {
	t.Helper()
	if err := e.st.ControlPlane().Write(context.Background(), entity.WriteMeta{}, func(tx entity.ControlPlaneTx) (err error) {
		uid, gid, err = tx.IDHighWater()
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return uid, gid
}

func idOf(p entity.Principal) string { return p.ID.String() }

// faultyControlPlane is the store's control plane, each write's
// transaction failing its next user or group read once failRead is armed.
type faultyControlPlane struct {
	metadata.ControlPlane
	failRead *atomic.Bool
}

var errInjectedRead = errors.New("injected record read fault")

func (c faultyControlPlane) Write(ctx context.Context, meta entity.WriteMeta, fn func(entity.ControlPlaneTx) error) error {
	return c.ControlPlane.Write(ctx, meta, func(tx entity.ControlPlaneTx) error { return fn(faultyTx{tx, c.failRead}) })
}

type faultyTx struct {
	entity.ControlPlaneTx
	failRead *atomic.Bool
}

func (tx faultyTx) User(p entity.Principal) (entity.User, bool, error) {
	if tx.failRead.CompareAndSwap(true, false) {
		return entity.User{}, false, errInjectedRead
	}
	return tx.ControlPlaneTx.User(p)
}

// listed reports whether r names p in any of its lists.
func listed(r apiv1.RemapIDsReport, p entity.Principal) bool {
	id := idOf(p)
	return slices.ContainsFunc(r.Rewrites, func(w apiv1.RemapRewrite) bool { return w.Principal == id }) ||
		slices.ContainsFunc(r.Held, func(h apiv1.RemapHeld) bool { return h.Principal == id || h.Holder == id }) ||
		slices.ContainsFunc(r.Swaps, func(w apiv1.RemapSwap) bool { return w.A == id || w.B == id }) ||
		slices.ContainsFunc(r.Skipped, func(k apiv1.RemapSkipped) bool { return k.Principal == id }) ||
		slices.ContainsFunc(r.NamesNoOne, func(n apiv1.RemapNoOne) bool { return n.Principal == id })
}

// skippedFor is r's skip of p and whether it lists one.
func skippedFor(r apiv1.RemapIDsReport, p entity.Principal) (apiv1.RemapSkipped, bool) {
	i := slices.IndexFunc(r.Skipped, func(k apiv1.RemapSkipped) bool { return k.Principal == idOf(p) })
	if i < 0 {
		return apiv1.RemapSkipped{}, false
	}
	return r.Skipped[i], true
}

// RFC 18 §10's "remap-ids", its identity half: under attributes RIDs 1107
// and 1108 hold allocated uids, 1112 holds 10012, 1113 and 1114 each other's
// formula ID, and a local user L1 holds 1108's; a directory group with no
// name holds a gid outside the span. Switched to sssd, nothing moves; the dry
// run writes nothing and reports 1107 and 1112 rewritten, 1108 held by L1,
// 1113 and 1114 a swap, and L1 naming no one. The run rewrites each, keeps
// every PrincipalID, leaves the swap and the held one, and writes one audit
// record per rewrite naming both numbers. Back under attributes, a local user
// taking 10012 between the read and the write of RID 1112 leaves it held, and
// 1107 and 1108, whose entries hold no uidNumber, keep their numbers and are
// reported skipped, nothing allocated. A machine and a local group, holding
// numbers outside the span, are neither rewritten nor listed under either
// source. Catches a rewrite giving a held uid twice, a swap half made, a dry
// run that writes, a rewrite that allocates, a rewrite left out of the audit,
// an unnamed group left stale, an unnumbered entry dropped silently, and a
// principal no directory holds judged as one.
func TestRemapIDs(t *testing.T) {
	st, inst := dirStore(t)
	e := newSSSDOver(t, st, inst, dom789)
	e.s.UseControlPlane(st.ControlPlane())
	e.entry(t, "u1107", 1107, false, nil)
	e.entry(t, "u1108", 1108, false, nil)
	e.entry(t, "u1112", 1112, false, map[string][][]byte{"uidNumber": attr("10012")})
	e.entry(t, "u1113", 1113, false, map[string][][]byte{"uidNumber": attr("1842601114")})
	e.entry(t, "u1114", 1114, false, map[string][][]byte{"uidNumber": attr("1842601113")})
	p := map[uint32]entity.Principal{}
	for _, rid := range []uint32{1107, 1108, 1112, 1113, 1114} {
		p[rid] = e.mintRID(t, rid)
	}
	was := map[uint32]uint32{}
	for rid, q := range p {
		was[rid] = e.stored(t, q, entity.SchemeUID)
	}
	l1 := e.localUser(t, "l1", 1842601108)
	machine := entity.User{Principal: entity.Principal{Kind: entity.PrincipalMachine, ID: entity.NewPrincipalID()},
		IDs: entity.ProtocolIDs{{Scheme: entity.SchemeKerberos, Value: "host/build01@CORP.EXAMPLE"}}}
	localGroup := entity.Group{Principal: entity.NewGroup(), Name: "lg", IDs: entity.ProtocolIDs{{Scheme: entity.SchemeGID, Value: "2000300778"}, sidID("S-1-5-21-9-9-9-2000300778")}}
	if _, err := st.ControlPlane().PutUser(context.Background(), machine, 0, entity.Alloc{}); err != nil {
		t.Fatalf("store the machine: %v", err)
	}
	if _, err := st.ControlPlane().PutGroup(context.Background(), localGroup, 0, entity.Alloc{}); err != nil {
		t.Fatalf("store the local group: %v", err)
	}
	notDirectory := func(what string, r apiv1.RemapIDsReport) {
		t.Helper()
		for _, q := range []entity.Principal{machine.Principal, localGroup.Principal} {
			if listed(r, q) {
				t.Errorf("%s lists %v, a principal no directory holds, outside the span: %+v", what, q, r)
			}
		}
	}
	unnamed := entity.Group{Principal: entity.NewGroup(), IDs: entity.ProtocolIDs{
		{Scheme: entity.SchemeDir, Value: "entry-g1140"}, sidID(dom789 + "-1140"), {Scheme: entity.SchemeGID, Value: "2000300040"}}}
	if _, err := st.ControlPlane().PutGroup(context.Background(), unnamed, 0, entity.Alloc{}); err != nil {
		t.Fatalf("store the unnamed directory group: %v", err)
	}

	e.useSource(t, sssdSource(nil))
	for rid, q := range p {
		if got := e.stored(t, q, entity.SchemeUID); got != was[rid] {
			t.Errorf("RID %d after the switch to sssd holds uid %d, want %d unchanged", rid, got, was[rid])
		}
	}

	pgen := e.pgen(t)
	check := remapOp(t, true, "")
	r := e.mustRemap(t, check)
	if got := e.pgen(t); got != pgen {
		t.Errorf("principals generation after the dry run = %d, want %d unchanged", got, pgen)
	}
	if got := e.audited(t, check); len(got) != 0 {
		t.Errorf("the dry run wrote %d audit records, want none", len(got))
	}
	if r.ETag == "" {
		t.Error("the dry run's report names no ETag, want the identity.id_source it read")
	}
	rewrote := map[string]apiv1.RemapRewrite{}
	for _, w := range r.Rewrites {
		rewrote[w.Principal] = w
	}
	for _, c := range []struct {
		rid      uint32
		old, new uint32
	}{{1107, was[1107], 1842601107}, {1112, 10012, 1842601112}} {
		w, ok := rewrote[idOf(p[c.rid])]
		if !ok || w.Old != c.old || w.New != c.new || w.Scheme != "uid" {
			t.Errorf("the dry run's rewrite of RID %d = %+v (listed %v), want uid %d to %d", c.rid, w, ok, c.old, c.new)
		}
	}
	if w, ok := rewrote[idOf(unnamed.Principal)]; !ok || w.Old != 2000300040 || w.New != 1842601140 || w.Scheme != "gid" {
		t.Errorf("the dry run's rewrite of the unnamed group = %+v (listed %v), want gid 2000300040 to 1842601140", w, ok)
	}
	if !slices.ContainsFunc(r.Held, func(h apiv1.RemapHeld) bool {
		return h.Principal == idOf(p[1108]) && h.Want == 1842601108 && h.Holder == idOf(l1.Principal)
	}) {
		t.Errorf("the dry run's held = %+v, want RID 1108 wanting 1842601108 held by L1 %s", r.Held, idOf(l1.Principal))
	}
	pair := []string{idOf(p[1113]), idOf(p[1114])}
	if len(r.Swaps) != 1 || !slices.Contains(pair, r.Swaps[0].A) || !slices.Contains(pair, r.Swaps[0].B) || r.Swaps[0].A == r.Swaps[0].B {
		t.Errorf("the dry run's swaps = %+v, want one of RIDs 1113 and 1114", r.Swaps)
	}
	if r.Counts.Swaps != 1 {
		t.Errorf("the dry run counts %d swaps, want 1", r.Counts.Swaps)
	}
	if !slices.ContainsFunc(r.NamesNoOne, func(n apiv1.RemapNoOne) bool {
		return n.Principal == idOf(l1.Principal) && n.Scheme == "uid" && n.Number == 1842601108
	}) {
		t.Errorf("the dry run's names-no-one = %+v, want L1 holding uid 1842601108", r.NamesNoOne)
	}
	for rid, q := range p {
		if got := e.stored(t, q, entity.SchemeUID); got != was[rid] {
			t.Errorf("RID %d after the dry run holds uid %d, want %d unchanged", rid, got, was[rid])
		}
	}
	notDirectory("the dry run under sssd", r)

	run := remapOp(t, false, "")
	r = e.mustRemap(t, run)
	if r.ETag != "" || len(r.NamesNoOne) != 0 {
		t.Errorf("the run's report names ETag %q and %d names-no-one, want neither: a dry run's", r.ETag, len(r.NamesNoOne))
	}
	notDirectory("the run under sssd", r)
	if len(r.Skipped) != 0 {
		t.Errorf("the run under sssd skipped %+v, want none: every SID gives a formula ID", r.Skipped)
	}
	recs := e.audited(t, run)
	if len(recs) != len(r.Rewrites) || len(r.Rewrites) != r.Counts.Rewritten {
		t.Errorf("the run listed %d rewrites, counted %d, audited %d; want one audit record per rewrite", len(r.Rewrites), r.Counts.Rewritten, len(recs))
	}
	for _, w := range r.Rewrites {
		want, _ := json.Marshal(map[string][2]uint32{"spec." + w.Scheme: {w.Old, w.New}})
		if !slices.ContainsFunc(recs, func(a entity.AuditRecord) bool {
			return uuid.UUID(a.Target.ID).String() == w.Principal && string(a.Change) == string(want)
		}) {
			t.Errorf("no audit record of the rewrite %+v naming its principal and %s", w, want)
		}
	}
	for _, c := range []struct {
		rid  uint32
		want uint32
	}{{1107, 1842601107}, {1112, 1842601112}, {1108, was[1108]}, {1113, 1842601114}, {1114, 1842601113}} {
		if got := e.stored(t, p[c.rid], entity.SchemeUID); got != c.want {
			t.Errorf("RID %d after the run holds uid %d, want %d", c.rid, got, c.want)
		}
	}
	if got, err := e.find(t, e.sidOfRID(t, 1107), false); err != nil || got != p[1107] {
		t.Errorf("RID 1107's SID after the run names %v, %v; want the same principal %v", got, err, p[1107])
	}
	if got := e.stored(t, unnamed.Principal, entity.SchemeGID); got != 1842601140 {
		t.Errorf("the unnamed group after the run holds gid %d, want 1842601140", got)
	}
	if got := e.stored(t, l1.Principal, entity.SchemeUID); got != 1842601108 {
		t.Errorf("L1 after the run holds uid %d, want 1842601108", got)
	}

	e.useSource(t, pid.DefaultIDSource())
	uid0, gid0 := e.highWater(t)
	var once sync.Once
	var taken entity.User
	e.s.BeforeRemapWrite(func(q entity.Principal) {
		if q == p[1112] {
			once.Do(func() { taken = e.localUser(t, "late", 10012) })
		}
	})
	r = e.mustRemap(t, remapOp(t, false, ""))
	if !slices.ContainsFunc(r.Held, func(h apiv1.RemapHeld) bool {
		return h.Principal == idOf(p[1112]) && h.Want == 10012 && h.Holder == idOf(taken.Principal)
	}) {
		t.Errorf("held after a local user took 10012 mid-write = %+v, want RID 1112 held by %s", r.Held, idOf(taken.Principal))
	}
	if got := e.stored(t, p[1112], entity.SchemeUID); got != 1842601112 {
		t.Errorf("RID 1112 after 10012 was taken mid-write holds uid %d, want 1842601112 unchanged", got)
	}
	if got := e.stored(t, p[1107], entity.SchemeUID); got != 1842601107 {
		t.Errorf("RID 1107, its entry holding no uidNumber, after the run under attributes holds uid %d, want 1842601107 kept", got)
	}
	notDirectory("the run under attributes", r)
	for _, rid := range []uint32{1107, 1108} {
		if k, ok := skippedFor(r, p[rid]); !ok || k.Reason != "the entry holds no number" || k.Number != e.stored(t, p[rid], entity.SchemeUID) {
			t.Errorf("the run under attributes skips RID %d as %+v (listed %v), want it skipped, its entry holding no number, keeping its uid", rid, k, ok)
		}
	}
	if uid, gid := e.highWater(t); uid != uid0 || gid != gid0 {
		t.Errorf("uid and gid counters after the run under attributes = %d, %d; want %d, %d: nothing allocated", uid, gid, uid0, gid0)
	}
}

// RFC 23 §3.5's attributes walk: a directory that stops answering partway
// fails the operation, its result listing the rewrites made before, and a
// run once it answers again skips the principals already at their number;
// an entry gone from the directory is reported skipped and keeps its number;
// and no entry the walk read lands in the shared directory cache. Catches a
// walk that serves cached numbers, evicts sign-ins' entries, reads an
// unreachable directory as "no number", or loses the rewrites a failed run
// made from its result.
func TestRemapIDsAttributesDirectory(t *testing.T) {
	st, inst := dirStore(t)
	e := newSSSDOver(t, st, inst, dom789)
	e.s.UseControlPlane(st.ControlPlane())
	a := e.entry(t, "u1107", 1107, false, map[string][][]byte{"uidNumber": attr("10001")})
	b := e.entry(t, "u1108", 1108, false, map[string][][]byte{"uidNumber": attr("10002")})
	gone := e.entry(t, "u1109", 1109, false, map[string][][]byte{"uidNumber": attr("10003")})
	pa, pb, pg := e.mintRID(t, 1107), e.mintRID(t, 1108), e.mintRID(t, 1109)
	e.useSource(t, pid.DefaultIDSource())

	e.d.Modify(a, map[string][][]byte{"uidNumber": attr("10101")})
	e.d.Delete(gone)
	if r := e.mustRemap(t, remapOp(t, true, "")); r.Counts.NamesNoOne != 0 || len(r.NamesNoOne) != 0 {
		t.Errorf("a dry run under attributes lists %+v naming no one, want none: that list is the sssd source's alone", r.NamesNoOne)
	}
	r := e.mustRemap(t, remapOp(t, false, ""))
	if len(r.Rewrites) != 1 || r.Rewrites[0].Principal != idOf(pa) || r.Rewrites[0].New != 10101 {
		t.Errorf("rewrites = %+v, want RID 1107 alone to 10101", r.Rewrites)
	}
	if k, ok := skippedFor(r, pg); !ok || k.Number != 10003 || k.Reason != "the entry is gone from the directory" {
		t.Errorf("skipped = %+v, want RID 1109 among them, its entry gone, keeping 10003", r.Skipped)
	}
	if got := e.stored(t, pg, entity.SchemeUID); got != 10003 {
		t.Errorf("RID 1109, its entry gone, holds uid %d, want 10003 kept", got)
	}
	if e.s.DirectoryCached(directory.ByEntryID, []byte(e.entryID(t, pa))) {
		t.Error("the shared directory cache holds RID 1107's entry by its entry ID after the walk read it")
	}

	// The walk goes in ID order: the first of 1107 and 1108 is rewritten,
	// and the directory fails on the second's entry.
	first, second, firstDN, secondDN := pa, pb, a, b
	if bytes.Compare(pb.ID[:], pa.ID[:]) < 0 {
		first, second, firstDN, secondDN = pb, pa, b, a
	}
	e.d.Modify(firstDN, map[string][][]byte{"uidNumber": attr("10201")})
	e.d.Modify(secondDN, map[string][][]byte{"uidNumber": attr("10202")})
	secondWas := e.stored(t, second, entity.SchemeUID)
	e.fail(t, sim.Rule{Op: "search", Key: "(objectGUID=" + escaped(e.entryID(t, second)) + ")", Action: sim.FaultAction{Err: errors.New("injected directory fault")}})
	r, err := e.remap(t, remapOp(t, false, ""))
	if _, failed := step.Failure(err); !failed {
		t.Errorf("a remap under attributes with the directory down at %v's entry: %v, want the operation failed", second, err)
	}
	if len(r.Rewrites) != 1 || r.Rewrites[0].Principal != idOf(first) || r.Rewrites[0].New != 10201 || r.Counts.Rewritten != 1 {
		t.Errorf("the failed remap's result lists %+v (counted %d), want the rewrite of %v to 10201 it made before the failure", r.Rewrites, r.Counts.Rewritten, first)
	}
	if got := e.stored(t, first, entity.SchemeUID); got != 10201 {
		t.Errorf("%v after the failed remap holds uid %d, want 10201", first, got)
	}
	if got := e.stored(t, second, entity.SchemeUID); got != secondWas {
		t.Errorf("%v after the failed remap holds uid %d, want %d", second, got, secondWas)
	}
	e.fail(t)
	r = e.mustRemap(t, remapOp(t, false, ""))
	if len(r.Rewrites) != 1 || r.Rewrites[0].Principal != idOf(second) || r.Rewrites[0].New != 10202 {
		t.Errorf("rewrites of the rerun = %+v, want %v alone to 10202, %v skipped at its number", r.Rewrites, second, first)
	}
}

// entryID is p's directory entry ID as its record holds it.
func (e *dirPrincipals) entryID(t *testing.T, p entity.Principal) string {
	t.Helper()
	u, err := e.st.Principals().User(context.Background(), p)
	if err != nil {
		t.Fatal(err)
	}
	id, ok := spelling(u.IDs, entity.SchemeDir)
	if !ok {
		t.Fatalf("%v holds no entry ID", p)
	}
	return id
}

// escaped is v with every byte an RFC 4515 \xx escape, as a search by an
// AD entry ID spells its objectGUID.
func escaped(v string) string {
	var b strings.Builder
	for _, c := range []byte(v) {
		fmt.Fprintf(&b, `\%02x`, c)
	}
	return b.String()
}

// spelling is ids' value in scheme.
func spelling(ids entity.ProtocolIDs, scheme entity.ProtocolScheme) (string, bool) {
	for _, id := range ids {
		if id.Scheme == scheme {
			return id.Value, true
		}
	}
	return "", false
}

// remapCutUsers is how many principals' rewrites pass the 64 KiB a report
// holds: one more than the cap holds of the smallest entry such a principal
// lists.
var remapCutUsers = func() int {
	b, _ := json.Marshal(apiv1.RemapRewrite{Principal: uuid.Nil.String(), Kind: "user", Scheme: "uid", Old: 2000300000, New: 1842603000})
	return 64<<10/(len(b)+1) + 1
}()

// RFC 23 §3.5's cut report: a dry run over more principals than 64 KiB lists
// counts them all, lists them in order up to the cut and names the last; a
// dry run after it lists on, and the two lists join to the whole set; a run
// over them all counts every rewrite and names the last it lists. Under
// sssd it lists a principal holding its formula ID under a key now in
// collision. Catches a report past a change's 64 KiB, counts cut with the
// list, and a cut no dry run can read on from.
func TestRemapIDsCheckCut(t *testing.T) {
	st, inst := dirStore(t)
	e := newSSSDOver(t, st, inst, dom789)
	e.s.UseControlPlane(st.ControlPlane())
	want := map[string]bool{}
	for i := range uint32(remapCutUsers) {
		u := e.dirUser(t, "cut"+strconv.FormatUint(uint64(i), 10), 3000+i, 2000300000+i)
		want[idOf(u.Principal)] = true
	}
	e.useSource(t, sssdSource(nil))
	first := e.mustRemap(t, remapOp(t, true, ""))
	if first.Counts.Rewritten != remapCutUsers {
		t.Errorf("the cut dry run counts %d rewrites, want %d", first.Counts.Rewritten, remapCutUsers)
	}
	if first.Last == "" || len(first.Rewrites) >= remapCutUsers {
		t.Fatalf("the dry run over %d rewrites listed %d and names last %q, want it cut", remapCutUsers, len(first.Rewrites), first.Last)
	}
	if b, _ := json.Marshal(first); len(b) > 64<<10 {
		t.Errorf("the cut report is %d bytes, want at most 64 KiB", len(b))
	}
	last := entity.Principal{Kind: entity.PrincipalUser, ID: mustPrincipalID(t, first.Rewrites[len(first.Rewrites)-1].Principal)}
	if last.String() != first.Last {
		t.Errorf("the cut report names last %q, want its last listed %s", first.Last, last)
	}
	rest := e.mustRemap(t, remapOp(t, true, first.Last))
	got := map[string]bool{}
	for _, w := range slices.Concat(first.Rewrites, rest.Rewrites) {
		if got[w.Principal] {
			t.Errorf("principal %s listed by both dry runs", w.Principal)
		}
		got[w.Principal] = true
	}
	if len(got) != len(want) || rest.Last != "" {
		t.Errorf("the two dry runs list %d principals (the second names last %q), want all %d and no cut", len(got), rest.Last, len(want))
	}
	for id := range want {
		if !got[id] {
			t.Errorf("principal %s listed by neither dry run", id)
		}
	}
	run := e.mustRemap(t, remapOp(t, false, ""))
	if run.Counts.Rewritten != remapCutUsers || run.Last == "" || len(run.Rewrites) >= remapCutUsers {
		t.Errorf("the run over %d rewrites counts %d, lists %d and names last %q; want all counted, the list cut and its last named", remapCutUsers, run.Counts.Rewritten, len(run.Rewrites), run.Last)
	}

	st, inst = dirStore(t)
	e = newSSSDOver(t, st, inst, dom81)
	e.s.UseControlPlane(st.ControlPlane())
	held := e.dirUser(t, "u1107", 1107, 449201107) // its formula ID while 81 is mapped alone
	e.useSource(t, sssdSource(domainsOf(dom74, dom81)))
	r := e.mustRemap(t, remapOp(t, true, ""))
	if !slices.ContainsFunc(r.NamesNoOne, func(n apiv1.RemapNoOne) bool {
		return n.Principal == idOf(held.Principal) && n.Number == 449201107
	}) {
		t.Errorf("names-no-one with 74 beside 81 = %+v, want RID 1107 holding 449201107 under its key in collision", r.NamesNoOne)
	}
}

func mustPrincipalID(t *testing.T, s string) entity.PrincipalID {
	t.Helper()
	id, err := entity.ParsePrincipalID(s)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// RFC 18 §10's "claimed number round trip", its remap halves: a principal
// holding 2000200005 whose SID maps to 1842601120 is reached by a claim of
// 1842601120 only once remap-ids has rewritten it, and a chown to
// 1842601120 then names it; RID 1130, minted under attributes holding 10030,
// is reached at 1842601130 after the remap, and is shown so. Catches a
// rewritten number that still names no one, and a remap that moves the
// record without the index.
func TestClaimedRoundTripAfterRemap(t *testing.T) {
	st, inst := dirStore(t)
	e := newSSSDOver(t, st, inst, dom789)
	e.s.UseControlPlane(st.ControlPlane())
	e.entry(t, "u1130", 1130, false, map[string][][]byte{"uidNumber": attr("10030")})
	e.entry(t, "u1120", 1120, false, map[string][][]byte{"uidNumber": attr("2000200005")})
	kept, moved := e.mintRID(t, 1130), e.mintRID(t, 1120)
	e.useSource(t, sssdSource(nil))
	if got := e.claimUID(t, 1842601120); got != entity.AnonymousPrincipal {
		t.Errorf("a claim of 1842601120 before the remap = %v, want anonymous", got)
	}
	if got := e.num(t, kept, pid.SchemeUID); got != 65534 {
		t.Errorf("RID 1130's principal before the remap shown as uid %d, want 65534", got)
	}
	e.mustRemap(t, remapOp(t, false, ""))
	if got := e.claimUID(t, 1842601120); got != moved {
		t.Errorf("a claim of 1842601120 after the remap = %v, want %v", got, moved)
	}
	if got := e.claimUID(t, 1842601130); got != kept {
		t.Errorf("a claim of 1842601130 after the remap = %v, want RID 1130's %v", got, kept)
	}
	if got, err := e.find(t, pid.Spelling{Scheme: pid.SchemeUID, Num: 1842601120}, false); err != nil || got != moved {
		t.Errorf("a chown to 1842601120 after the remap = %v, %v; want %v", got, err, moved)
	}
	if got := e.num(t, kept, pid.SchemeUID); got != 1842601130 {
		t.Errorf("RID 1130's principal after the remap shown as uid %d, want 1842601130", got)
	}
}

// renumber stores p's user record holding uid n in place of its own.
func (e *dirPrincipals) renumber(t *testing.T, p entity.Principal, n uint32) {
	t.Helper()
	u, _, err := e.st.ControlPlane().User(context.Background(), p)
	if err != nil {
		t.Fatal(err)
	}
	for i := range u.IDs {
		if u.IDs[i].Scheme == entity.SchemeUID {
			u.IDs[i].Value = strconv.FormatUint(uint64(n), 10)
		}
	}
	if _, err := e.st.ControlPlane().PutUser(context.Background(), u, u.Generation, entity.Alloc{}); err != nil {
		t.Fatalf("renumber %v to %d: %v", p, n, err)
	}
}

// A store fault on the record's read in a rewrite's transaction ends the
// turn with it, nothing rewritten, and a run after it rewrites the
// principal. Catches a fault swallowed as "nothing to rewrite", which would
// leave the principal unjudged and unreported.
func TestRemapIDsStoreFault(t *testing.T) {
	st, inst := dirStore(t)
	e := newSSSDOver(t, st, inst, dom789)
	u := e.dirUser(t, "u1107", 1107, 2000300107)
	e.useSource(t, sssdSource(nil))
	var armed atomic.Bool
	e.s.UseControlPlane(faultyControlPlane{st.ControlPlane(), &armed})
	armed.Store(true)
	if _, err := e.remap(t, remapOp(t, false, "")); !errors.Is(err, errInjectedRead) {
		t.Errorf("a remap whose record read fails: %v, want the injected fault", err)
	}
	if got := e.stored(t, u.Principal, entity.SchemeUID); got != 2000300107 {
		t.Errorf("RID 1107 after the failed read holds uid %d, want 2000300107", got)
	}
	r := e.mustRemap(t, remapOp(t, false, ""))
	if len(r.Rewrites) != 1 || r.Rewrites[0].Principal != idOf(u.Principal) || r.Rewrites[0].New != 1842601107 {
		t.Errorf("the run after the fault rewrote %+v, want RID 1107 to 1842601107", r.Rewrites)
	}
}

// RFC 18 §4.7's collisions under a running remap: a mint that records the
// past-table key k 11 (RID 2200042 of S-1-5-21-1000-2000-515), on the slice
// RID 1000042's key falls in, between the remap's read of the IDMap record
// and its rewrite of RID 1000042, leaves 1000042 unrewritten and
// unreported as a rewrite, since the stored record now puts its formula ID
// in collision. Catches a run judging by the IDMap record it froze at its
// start.
func TestRemapIDsIDMapMoved(t *testing.T) {
	st, inst := dirStore(t)
	e := newSSSDOver(t, st, inst, dom515)
	near := e.dirUser(t, "near", 1000042, 2000300042)
	e.useSource(t, sssdSource(nil))
	var once sync.Once
	e.s.BeforeRemapWrite(func(q entity.Principal) {
		if q == near.Principal {
			once.Do(func() {
				if err := st.Minter().Create(context.Background(), entity.MintBatch{PastTable: map[uint32]uint32{11: 2200042}}); err != nil {
					t.Errorf("record the past-table key: %v", err)
				}
			})
		}
	})
	r := e.mustRemap(t, remapOp(t, false, ""))
	if listedAs := slices.ContainsFunc(r.Rewrites, func(w apiv1.RemapRewrite) bool { return w.Principal == idOf(near.Principal) }); listedAs {
		t.Errorf("the run rewrote RID 1000042 after its key's slice came into collision: %+v", r.Rewrites)
	}
	if got := e.stored(t, near.Principal, entity.SchemeUID); got != 2000300042 {
		t.Errorf("RID 1000042 after the mid-run past-table key holds uid %d, want 2000300042 kept", got)
	}
}

// RFC 23 §3.5's run under attributes reads entries from the directory the
// settings name: a run started after the directory record changed, before
// this node applies the change, waits, rewriting nothing and asking no turn
// at once; once the node applies it, the run goes on. A check waiting so
// while the operator stores another record, which a check does not refuse,
// fails 409, since the record it waits for will never be applied; and a run
// whose record this node never applies fails 503, retryable, after the
// bounded wait. Each failure keeps nothing rewritten. Catches a run reading
// numbers from the directory the node applied before, and a wait that,
// since neither can be cancelled and each holds the installation, would
// refuse every later remap for ever.
func TestRemapIDsWaitsForTheDirectory(t *testing.T) {
	st, inst := dirStore(t)
	e := newSSSDOver(t, st, inst, dom789)
	a := e.entry(t, "u1107", 1107, false, map[string][][]byte{"uidNumber": attr("10001")})
	pa := e.mintRID(t, 1107)
	e.useSource(t, pid.DefaultIDSource())
	e.d.Modify(a, map[string][][]byte{"uidNumber": attr("10101")})
	next := e.rec
	next.Realm = "OTHER.EXAMPLE"
	e.storeDirectory(t, &next)
	waiting := func(what string, op entity.Operation, turns int) entity.Operation {
		t.Helper()
		for range turns {
			res, err := e.s.RemapIDsStep(context.Background(), op)
			if err != nil || res.Done || res.More {
				t.Fatalf("%s, a turn before the node applies the stored directory record: done %v, more %v, error %v; want it waiting", what, res.Done, res.More, err)
			}
			op.Step = res.Next
		}
		if got := e.stored(t, pa, entity.SchemeUID); got != 10001 {
			t.Errorf("%s: RID 1107 before the node applies the directory record holds uid %d, want 10001", what, got)
		}
		return op
	}
	failsWith := func(what string, op entity.Operation, status int, retryable bool) {
		t.Helper()
		_, err := e.s.RemapIDsStep(context.Background(), op)
		body, failed := step.Failure(err)
		var p apiv1.Problem
		if failed {
			_ = json.Unmarshal(body, &p)
		}
		if !failed || p.Status != status || p.Retryable != retryable {
			t.Errorf("%s: %v (problem %+v), want the operation failed %d, retryable %v", what, err, p, status, retryable)
		}
		if got := e.stored(t, pa, entity.SchemeUID); got != 10001 {
			t.Errorf("%s: RID 1107 holds uid %d, want 10001", what, got)
		}
	}

	// A run whose stored record this node never applies.
	op := waiting("a run", remapOp(t, false, ""), identity.RemapDirectoryWaits)
	failsWith("a run past the bounded wait", op, http.StatusServiceUnavailable, true)

	// A check that waits while the operator stores yet another record, which
	// the node applies.
	op = waiting("a check", remapOp(t, true, ""), 1)
	other := next
	other.Realm = "THIRD.EXAMPLE"
	e.storeDirectory(t, &other)
	e.rec = other
	e.apply(t, pid.DefaultIDSource(), entity.IDRange{})
	failsWith("a check whose directory record changed under it", op, http.StatusConflict, false)

	// A run that waits until the node applies its record.
	e.storeDirectory(t, &next)
	op = waiting("a run before the apply", remapOp(t, false, ""), 1)
	e.rec = next
	e.apply(t, pid.DefaultIDSource(), entity.IDRange{})
	r := e.mustRemap(t, op)
	if len(r.Rewrites) != 1 || r.Rewrites[0].Principal != idOf(pa) || r.Rewrites[0].New != 10101 {
		t.Errorf("the run once the directory record is applied rewrote %+v, want RID 1107 to 10101", r.Rewrites)
	}
}

// A rewrite's transaction judges the record and the number's holder as it
// reads them, not as the walk did: a principal renumbered between the two
// is left, with no audit record; a swap whose holder moved away and whose
// number another took between the two is reported held by the new holder,
// never a swap. Catches a rewrite over a concurrent change, and a swap
// judged on a holder read before the transaction.
func TestRemapIDsJudgedInItsTransaction(t *testing.T) {
	st, inst := dirStore(t)
	e := newSSSDOver(t, st, inst, dom789)
	moved := e.dirUser(t, "u1107", 1107, 2000300107)
	x, y := e.dirUser(t, "u1113", 1113, 1842601114), e.dirUser(t, "u1114", 1114, 1842601113)
	e.useSource(t, sssdSource(nil))
	var renumbered, swapped sync.Once
	var taker entity.User
	var hooked entity.Principal
	e.s.BeforeRemapWrite(func(q entity.Principal) {
		switch q {
		case moved.Principal:
			renumbered.Do(func() { e.renumber(t, moved.Principal, 2000300555) })
		case x.Principal, y.Principal:
			swapped.Do(func() {
				other := y.Principal
				if q == y.Principal {
					other = x.Principal
				}
				n := e.stored(t, q, entity.SchemeUID)
				want := map[uint32]uint32{1842601114: 1842601113, 1842601113: 1842601114}[n]
				e.renumber(t, other, 2000300999)
				taker, hooked = e.localUser(t, "taker", want), q
			})
		}
	})
	run := remapOp(t, false, "")
	r := e.mustRemap(t, run)
	if got := e.stored(t, moved.Principal, entity.SchemeUID); got != 2000300555 {
		t.Errorf("RID 1107, renumbered mid-write, holds uid %d, want 2000300555 kept", got)
	}
	if slices.ContainsFunc(r.Rewrites, func(w apiv1.RemapRewrite) bool { return w.Principal == idOf(moved.Principal) }) ||
		slices.ContainsFunc(e.audited(t, run), func(a entity.AuditRecord) bool { return uuid.UUID(a.Target.ID).String() == idOf(moved.Principal) }) {
		t.Errorf("RID 1107, renumbered mid-write, is listed rewritten or audited: %+v", r.Rewrites)
	}
	if len(r.Swaps) != 0 {
		t.Errorf("swaps after the holder moved mid-write = %+v, want none", r.Swaps)
	}
	if !slices.ContainsFunc(r.Held, func(h apiv1.RemapHeld) bool { return h.Principal == idOf(hooked) && h.Holder == idOf(taker.Principal) }) {
		t.Errorf("held = %+v, want %v held by the local user %v that took its number mid-write", r.Held, hooked, taker.Principal)
	}
}

// A number the directory gives that no principal may hold, 0 or 65534, is
// reported held by no one, and the principal keeps its own; a directory
// principal under attributes with no directory configured fails the
// operation 409. Catches a rewrite to root's or anonymous's number, and a
// missing directory read as "no number".
func TestRemapIDsReservedAndNoDirectory(t *testing.T) {
	st, inst := dirStore(t)
	e := newSSSDOver(t, st, inst, dom789)
	root := e.entry(t, "u1107", 1107, false, map[string][][]byte{"uidNumber": attr("10001")})
	anon := e.entry(t, "u1108", 1108, false, map[string][][]byte{"uidNumber": attr("10002")})
	pr, pa := e.mintRID(t, 1107), e.mintRID(t, 1108)
	e.useSource(t, pid.DefaultIDSource())
	e.d.Modify(root, map[string][][]byte{"uidNumber": attr("0")})
	e.d.Modify(anon, map[string][][]byte{"uidNumber": attr("65534")})
	for _, check := range []bool{true, false} {
		r := e.mustRemap(t, remapOp(t, check, ""))
		for _, c := range []struct {
			p          entity.Principal
			want, kept uint32
		}{{pr, 0, 10001}, {pa, 65534, 10002}} {
			if !slices.ContainsFunc(r.Held, func(h apiv1.RemapHeld) bool { return h.Principal == idOf(c.p) && h.Want == c.want && h.Holder == "" }) {
				t.Errorf("held (check %v) = %+v, want %v wanting %d held by no one", check, r.Held, c.p, c.want)
			}
			if got := e.stored(t, c.p, entity.SchemeUID); got != c.kept {
				t.Errorf("%v, its entry giving %d, holds uid %d after a remap (check %v), want %d kept", c.p, c.want, got, check, c.kept)
			}
		}
	}

	e.storeDirectory(t, nil)
	if err := e.s.Apply(identity.State{Settings: identity.DefaultSettings()}); err != nil {
		t.Fatal(err)
	}
	_, err := e.remap(t, remapOp(t, false, ""))
	body, failed := step.Failure(err)
	var p apiv1.Problem
	if failed {
		_ = json.Unmarshal(body, &p)
	}
	if !failed || p.Status != http.StatusConflict {
		t.Errorf("a remap under attributes with no directory: %v (problem %+v), want the operation failed 409", err, p)
	}
}

// A dry run resumed after a group, as a report cut in the group walk names
// its last, lists the groups after it and no user. Catches a resumed check
// that walks the users again from a group's ID.
func TestRemapIDsCheckAfterGroup(t *testing.T) {
	st, inst := dirStore(t)
	e := newSSSDOver(t, st, inst, dom789)
	var groups []entity.Group
	for i := range uint32(4) {
		e.dirUser(t, "u"+strconv.FormatUint(uint64(i), 10), 3000+i, 2000300000+i)
		groups = append(groups, e.dirGroup(t, "g"+strconv.FormatUint(uint64(i), 10), 4000+i, 2000400000+i))
	}
	slices.SortFunc(groups, func(a, b entity.Group) int { return bytes.Compare(a.Principal.ID[:], b.Principal.ID[:]) })
	e.useSource(t, sssdSource(nil))
	r := e.mustRemap(t, remapOp(t, true, groups[0].Principal.String()))
	var got []string
	for _, w := range r.Rewrites {
		got = append(got, w.Principal)
	}
	var want []string
	for _, g := range groups[1:] {
		want = append(want, idOf(g.Principal))
	}
	if !slices.Equal(got, want) {
		t.Errorf("a check after %v lists %v, want the groups after it, %v, and no user", groups[0].Principal, got, want)
	}
}
