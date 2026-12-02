package nlm

import (
	"encoding/binary"
	"errors"
	"flag"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/pkg/vfs"
)

var update = flag.Bool("update", false, "rewrite testdata/errors.golden from the table")

const goldenPath = "testdata/errors.golden"

// procs are the procedures the table tells apart, LOCK standing for the rest.
var procs = []struct {
	code uint32
	name string
}{{procLock, "otherwise"}, {procShare, "SHARE"}}

// The statuses NLM's table may answer, written from RFC 1813 section 6.1.4
// and RFC 5531 section 9, not from the table.
var (
	sDenied   = core.Status(1) // NLM4_DENIED
	sNoLocks  = core.Status(2) // NLM4_DENIED_NOLOCKS
	sBlocked  = core.Status(3) // NLM4_BLOCKED
	sGrace    = core.Status(4) // NLM4_DENIED_GRACE_PERIOD
	sROFS     = core.Status(6) // NLM4_ROFS
	sStaleFH  = core.Status(7) // NLM4_STALE_FH
	sFBig     = core.Status(8) // NLM4_FBIG
	sFailed   = core.Status(9) // NLM4_FAILED
	sSystemEr = core.Status(wire.StatusAccept | 5)
)

var statusNames = map[core.Status]string{
	core.Status(nlm4Granted):           "NLM4_GRANTED",
	core.Status(nlm4Denied):            "NLM4_DENIED",
	core.Status(nlm4DeniedNoLocks):     "NLM4_DENIED_NOLOCKS",
	core.Status(nlm4Blocked):           "NLM4_BLOCKED",
	core.Status(nlm4DeniedGracePeriod): "NLM4_DENIED_GRACE_PERIOD",
	core.Status(nlm4Deadlck):           "NLM4_DEADLCK",
	core.Status(nlm4ROFS):              "NLM4_ROFS",
	core.Status(nlm4StaleFH):           "NLM4_STALE_FH",
	core.Status(nlm4FBig):              "NLM4_FBIG",
	core.Status(nlm4Failed):            "NLM4_FAILED",

	sSystemEr: "SYSTEM_ERR",
	core.Status(wire.StatusAccept | wire.AcceptProcUnavail): "PROC_UNAVAIL",
	core.Status(wire.StatusAccept | wire.AcceptGarbageArgs): "GARBAGE_ARGS",
	core.Status(wire.StatusAuth | wire.AuthTooWeak):         "AUTH_ERROR AUTH_TOOWEAK",
	core.Status(wire.StatusAuth | wire.AuthCtxProblem):      "AUTH_ERROR RPCSEC_GSS_CTXPROBLEM",
}

// answer names what the table answers err with on proc.
func answer(tab *core.ErrorTable, err error, proc uint32) string {
	s, reply, _, _ := tab.Map(err, &core.Op{Code: proc}, wire.VersNLM4)
	if !reply {
		return "no reply"
	}
	if n, ok := statusNames[s]; ok {
		return n
	}
	return fmt.Sprintf("%#x", uint32(s))
}

// refusals are the translations' named refusals, which the table maps beside
// the service's errors.
var refusals = []error{errFBig, errOwnerTooLong, errShareMode, errNoShareOwner, wire.ErrNLMNameTooLong}

// render renders every service error, core refusal and translation refusal
// through NLM's table: one line per error, or per procedure where the
// procedures differ, error -> status, then -> the error back where only that
// error reaches the status.
func render(tab *core.ErrorTable) []byte {
	type line struct{ err, proc, status string }
	var lines []line
	reaches := map[string][]string{}
	for _, err := range slices.Concat(vfs.Errors(), core.Errors(), refusals) {
		var per []line
		for _, p := range procs {
			l := line{err.Error(), p.name, answer(tab, err, p.code)}
			per = append(per, l)
			if !slices.Contains(reaches[l.status], l.err) {
				reaches[l.status] = append(reaches[l.status], l.err)
			}
		}
		if slices.ContainsFunc(per, func(l line) bool { return l.status != per[0].status }) {
			lines = append(lines, per...)
		} else {
			lines = append(lines, line{per[0].err, "", per[0].status})
		}
	}

	var b strings.Builder
	b.WriteString("# NLM's error table: each service error, core refusal and translation\n")
	b.WriteString("# refusal -> the status it is answered with, on a procedure where the\n")
	b.WriteString("# procedures differ, then -> the error back where that error alone reaches\n")
	b.WriteString("# the status (RFC 21 section 11.5). Rewrite with go test -update, and\n")
	b.WriteString("# review the diff against the RFC.\n\n")
	for _, l := range lines {
		b.WriteString(l.err)
		if l.proc != "" {
			b.WriteString(" (on " + l.proc + ")")
		}
		b.WriteString(" -> " + l.status)
		if r := reaches[l.status]; len(r) == 1 {
			b.WriteString(" -> " + r[0])
		}
		b.WriteString("\n")
	}
	return []byte(b.String())
}

// Every row of NLM's error table is its golden line, NLM -> neutral -> NLM
// where the status names one error alone, so a status mapped differently
// shows as a diff against the reviewed file.
func TestErrorsGolden(t *testing.T) {
	got := render(Table(&Handlers{}).Errors)
	if *update {
		if err := os.WriteFile(goldenPath, got, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(goldenPath)
	if err != nil {
		t.Fatalf("read %s: %v", goldenPath, err)
	}
	if string(got) != string(want) {
		t.Errorf("NLM's error table differs from %s; review it against RFC 21 section 11.5, then rerun with -update.\ngot:\n%s", goldenPath, got)
	}
}

// RFC 21 section 11.5's NLM cells, and the cells NLM's table adds where the
// RFC names only NFSv3's status, each asserted by status: a delay of any
// cause, a recall's among them, is never NLM4_DENIED, a SHARE's for
// resources NLM4_DENIED_NOLOCKS, which a host takes as a
// conflict; a reclaim with nothing left to reclaim is NLM4_DENIED exactly; a
// refused permission is NLM4_FAILED, never a conflict to wait out.
func TestNLMCells(t *testing.T) {
	tab := Table(&Handlers{}).Errors
	for _, tc := range []struct {
		name string
		err  error
		proc uint32
		want core.Status
	}{
		{"ErrDelay", vfs.ErrDelay, procLock, sGrace},
		{"ErrDelay, a recall, on TEST", &vfs.Delay{Cause: vfs.DelayRecall}, procTest, sGrace},
		{"ErrDelay, DelayResources", &vfs.Delay{Cause: vfs.DelayResources}, procLock, sGrace},
		{"ErrDelay, DelayResources, on SHARE", &vfs.Delay{Cause: vfs.DelayResources}, procShare, sNoLocks},
		{"ErrGrace", vfs.ErrGrace, procLock, sGrace},
		{"NoReclaim", &vfs.StateError{Kind: vfs.StateNoReclaim}, procLock, sGrace},
		{"StaleClient met again on the retry", &vfs.StateError{Kind: vfs.StateStaleClient}, procLock, sGrace},
		{"ErrBlocked", vfs.ErrBlocked, procLock, sBlocked},
		{"ErrStale, a share being removed", vfs.ErrStale, procUnlock, sStaleFH},
		{"NoGrace", &vfs.StateError{Kind: vfs.StateNoGrace}, procLock, sDenied},
		{"ReclaimConflict", &vfs.StateError{Kind: vfs.StateReclaimConflict}, procLock, sDenied},
		{"ErrLocked", vfs.ErrLocked, procLock, sDenied},
		{"ErrShareViolation on SHARE", vfs.ErrShareViolation, procShare, sDenied},
		{"ErrLogonFailure", vfs.ErrLogonFailure, procLock, sSystemEr},
		{"ErrReadOnly", vfs.ErrReadOnly, procLock, sROFS},
		{"a range past 2^64-1", errFBig, procLock, sFBig},
		{"ErrAccess", vfs.ErrAccess, procLock, sFailed},
		{"ErrPerm", vfs.ErrPerm, procLock, sFailed},
		{"ErrShareViolation on LOCK", vfs.ErrShareViolation, procLock, sFailed},
		{"an oh past 1,020 bytes", errOwnerTooLong, procLock, sFailed},
		{"a share reservation with an empty oh", errNoShareOwner, procShare, sFailed},
		{"a caller_name past 1,008 bytes", wire.ErrNLMNameTooLong, procLock, sFailed},
	} {
		if got, _, _, _ := tab.Map(tc.err, &core.Op{Code: tc.proc}, wire.VersNLM4); got != tc.want {
			t.Errorf("%s: answered %s, want %s", tc.name, answer(tab, tc.err, tc.proc), statusNames[tc.want])
		}
	}
	for _, err := range vfs.Errors() {
		if !errors.Is(err, vfs.ErrDelay) {
			continue
		}
		for _, p := range procs {
			if p.code == procShare && errors.Is(err, &vfs.Delay{Cause: vfs.DelayResources}) {
				continue // a SHARE past its host's bound, NLM4_DENIED_NOLOCKS above
			}
			if got, _, _, _ := tab.Map(err, &core.Op{Code: p.code}, wire.VersNLM4); got != sGrace {
				t.Errorf("%#v on %s: answered %s, want NLM4_DENIED_GRACE_PERIOD", err, p.name, answer(tab, err, p.code))
			}
		}
	}
}

// Every error of vfs.Errors() reaches a status of NLM's own on every
// procedure, but a failed logon, which RFC 21 section 11.5 answers SYSTEM_ERR,
// the fault, and a flavour the share refuses, AUTH_TOOWEAK: a service error
// added with no NLM row falls to the fault and fails here.
func TestEveryServiceErrorHasAStatus(t *testing.T) {
	tab := Table(&Handlers{}).Errors
	for _, err := range vfs.Errors() {
		for _, p := range procs {
			s, reply, _, _ := tab.Map(err, &core.Op{Code: p.code}, wire.VersNLM4)
			if !reply {
				t.Errorf("%v on %s: no reply, want a status", err, p.name)
				continue
			}
			if want := errors.Is(err, vfs.ErrLogonFailure); (s == sSystemEr) != want {
				t.Errorf("%v on %s: answered %s, at the fault %v, want at the fault %v", err, p.name, answer(tab, err, p.code), s == sSystemEr, want)
			}
		}
	}
}

// A reply to each procedure whose result is nlm4_res, nlm4_testres or
// nlm4_shareres carries the call's cookie and a status ahead of its body;
// one to a procedure whose result is void carries neither (RFC 1813 section
// 6.2): the procedure numbers here agree with the header codec's.
func TestEachProcedureHeadsItsReply(t *testing.T) {
	cookie := []byte("abcd")
	for _, tc := range []struct {
		proc   uint32
		status bool
	}{
		{procNull, false}, {procTest, true}, {procLock, true}, {procCancel, true}, {procUnlock, true},
		{procGranted, true}, {procTestMsg, false}, {procLockMsg, false}, {procCancelMsg, false},
		{procUnlockMsg, false}, {procGrantedMsg, false}, {procTestRes, false}, {procLockRes, false},
		{procCancelRes, false}, {procUnlockRes, false}, {procGrantedRes, false}, {procShare, true},
		{procUnshare, true}, {procNMLock, true}, {procFreeAll, false},
	} {
		var rec []byte
		for _, w := range []uint32{1, 0, 2, wire.ProgNLM, wire.VersNLM4, tc.proc, 0, 0, 0, 0, uint32(len(cookie))} {
			rec = binary.BigEndian.AppendUint32(rec, w)
		}
		c, err := wire.ParseCall(append(rec, cookie...))
		if err != nil {
			t.Fatal(err)
		}
		want := 0
		if tc.status {
			want = 4 + len(cookie) + 4
		}
		if got := wire.StatusLen(c); got != want {
			t.Errorf("procedure %d: the reply's head is %d bytes, want %d", tc.proc, got, want)
		}
	}
}
