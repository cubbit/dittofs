package identity_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/cubbit/dittofs/internal/identity/directory"
	"github.com/cubbit/dittofs/internal/node/step"
	pid "github.com/cubbit/dittofs/pkg/identity"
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
	wasSSSD := src.Source == pid.SourceSSSD
	e.apply(t, src, entity.IDRange{})
	if wasSSSD {
		e.awaitRead(t)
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
// error a turn failed the operation with.
func (e *dirPrincipals) remap(t *testing.T, op entity.Operation) (apiv1.RemapIDsReport, error) {
	t.Helper()
	for range remapMaxTurns {
		res, err := e.s.RemapIDsStep(context.Background(), op)
		if err != nil {
			return apiv1.RemapIDsReport{}, err
		}
		if res.Done {
			var r apiv1.RemapIDsReport
			if err := json.Unmarshal(res.Result, &r); err != nil {
				t.Fatalf("the remap's result %s: %v", res.Result, err)
			}
			return r, nil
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

// RFC 18 §10's "remap-ids", its identity half: under attributes RIDs 1107
// and 1108 hold allocated uids, 1112 holds 10012, 1113 and 1114 each other's
// formula ID, and a local user L1 holds 1108's; a directory group with no
// name holds a gid outside the span. Switched to sssd, nothing moves; the dry
// run writes nothing and reports 1107 and 1112 rewritten, 1108 held by L1,
// 1113 and 1114 a swap, and L1 naming no one. The run rewrites each, keeps
// every PrincipalID, leaves the swap and the held one, and writes one audit
// record per rewrite naming both numbers. Back under attributes, a local user
// taking 10012 between the read and the write of RID 1112 leaves it held, and
// 1107, whose entry holds no uidNumber, keeps its number, nothing allocated.
// Catches a rewrite giving a held uid twice, a swap half made, a dry run that
// writes, a rewrite that allocates, a rewrite left out of the audit, and an
// unnamed group left stale.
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

	run := remapOp(t, false, "")
	r = e.mustRemap(t, run)
	if r.ETag != "" || len(r.NamesNoOne) != 0 {
		t.Errorf("the run's report names ETag %q and %d names-no-one, want neither: a dry run's", r.ETag, len(r.NamesNoOne))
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
	if uid, gid := e.highWater(t); uid != uid0 || gid != gid0 {
		t.Errorf("uid and gid counters after the run under attributes = %d, %d; want %d, %d: nothing allocated", uid, gid, uid0, gid0)
	}
}

// RFC 23 §3.5's attributes walk: a directory that does not answer fails the
// operation, and a run once it answers again skips the principals already at
// their number; an entry gone from the directory is reported skipped and
// keeps its number; and no entry the walk read lands in the shared directory
// cache. Catches a walk that serves cached numbers, evicts sign-ins' entries,
// or reads an unreachable directory as "no number".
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
	r := e.mustRemap(t, remapOp(t, false, ""))
	if len(r.Rewrites) != 1 || r.Rewrites[0].Principal != idOf(pa) || r.Rewrites[0].New != 10101 {
		t.Errorf("rewrites = %+v, want RID 1107 alone to 10101", r.Rewrites)
	}
	if len(r.Skipped) != 1 || r.Skipped[0].Principal != idOf(pg) || r.Skipped[0].Number != 10003 {
		t.Errorf("skipped = %+v, want RID 1109, its entry gone, keeping 10003", r.Skipped)
	}
	if got := e.stored(t, pg, entity.SchemeUID); got != 10003 {
		t.Errorf("RID 1109, its entry gone, holds uid %d, want 10003 kept", got)
	}
	ua, _ := e.st.Principals().User(context.Background(), pa)
	entryID, _ := spelling(ua.IDs, entity.SchemeDir)
	if e.s.DirectoryCached(directory.ByEntryID, []byte(entryID)) {
		t.Error("the shared directory cache holds RID 1107's entry by its entry ID after the walk read it")
	}

	e.d.Modify(b, map[string][][]byte{"uidNumber": attr("10102")})
	e.fail(t, sim.Rule{Op: "search", Key: "*", Action: sim.FaultAction{Err: errors.New("injected directory fault")}})
	_, err := e.remap(t, remapOp(t, false, ""))
	if _, failed := step.Failure(err); !failed {
		t.Errorf("a remap under attributes with the directory down: %v, want the operation failed", err)
	}
	if got := e.stored(t, pb, entity.SchemeUID); got != 10002 {
		t.Errorf("RID 1108 after the failed remap holds uid %d, want 10002", got)
	}
	e.fail(t)
	r = e.mustRemap(t, remapOp(t, false, ""))
	if len(r.Rewrites) != 1 || r.Rewrites[0].Principal != idOf(pb) || r.Rewrites[0].New != 10102 {
		t.Errorf("rewrites of the rerun = %+v, want RID 1108 alone to 10102, RID 1107 skipped at its number", r.Rewrites)
	}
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

// remapCutUsers is how many principals pass the 64 KiB a report holds, at a
// rewrite entry of about 150 bytes.
const remapCutUsers = 600

// RFC 23 §3.5's cut report: a dry run over more principals than 64 KiB lists
// counts them all, lists them in order up to the cut and names the last; a
// dry run after it lists on, and the two lists join to the whole set. Under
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
