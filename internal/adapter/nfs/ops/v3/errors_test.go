package v3

import (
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

// procs are the procedures the table tells apart, GETATTR standing for the
// rest.
var procs = []struct {
	code uint32
	name string
}{{procGetattr, "otherwise"}, {procSetattr, "SETATTR"}, {procRead, "READ"}, {procWrite, "WRITE"}, {procCommit, "COMMIT"}}

// statusNames names every status NFSv3's table may answer, written from RFC
// 1813 section 2.6, RFC 5531 section 9 and RFC 2203 section 5.3.3.3, not from
// the table.
var statusNames = map[core.Status]string{
	core.Status(wire.NFS3ErrPerm):        "NFS3ERR_PERM",
	core.Status(wire.NFS3ErrNoEnt):       "NFS3ERR_NOENT",
	core.Status(wire.NFS3ErrIO):          "NFS3ERR_IO",
	core.Status(wire.NFS3ErrAcces):       "NFS3ERR_ACCES",
	core.Status(wire.NFS3ErrExist):       "NFS3ERR_EXIST",
	core.Status(wire.NFS3ErrXDev):        "NFS3ERR_XDEV",
	core.Status(wire.NFS3ErrNotDir):      "NFS3ERR_NOTDIR",
	core.Status(wire.NFS3ErrIsDir):       "NFS3ERR_ISDIR",
	core.Status(wire.NFS3ErrInval):       "NFS3ERR_INVAL",
	core.Status(wire.NFS3ErrFBig):        "NFS3ERR_FBIG",
	core.Status(wire.NFS3ErrNoSpc):       "NFS3ERR_NOSPC",
	core.Status(wire.NFS3ErrROFS):        "NFS3ERR_ROFS",
	core.Status(wire.NFS3ErrNameTooLong): "NFS3ERR_NAMETOOLONG",
	core.Status(wire.NFS3ErrNotEmpty):    "NFS3ERR_NOTEMPTY",
	core.Status(wire.NFS3ErrDQuot):       "NFS3ERR_DQUOT",
	core.Status(wire.NFS3ErrStale):       "NFS3ERR_STALE",
	core.Status(wire.NFS3ErrNotSync):     "NFS3ERR_NOT_SYNC",
	core.Status(wire.NFS3ErrServerFault): "NFS3ERR_SERVERFAULT",
	core.Status(wire.NFS3ErrBadType):     "NFS3ERR_BADTYPE",
	core.Status(wire.NFS3ErrJukebox):     "NFS3ERR_JUKEBOX",
	core.Status(wire.NFS3ErrBadCookie):   "NFS3ERR_BAD_COOKIE",
	core.Status(wire.NFS3ErrTooSmall):    "NFS3ERR_TOOSMALL",

	core.Status(wire.StatusAccept | wire.AcceptProcUnavail): "PROC_UNAVAIL",
	core.Status(wire.StatusAccept | wire.AcceptGarbageArgs): "GARBAGE_ARGS",
	core.Status(wire.StatusAuth | wire.AuthTooWeak):         "AUTH_ERROR AUTH_TOOWEAK",
	core.Status(wire.StatusAuth | wire.AuthCtxProblem):      "AUTH_ERROR RPCSEC_GSS_CTXPROBLEM",
}

// own are the errors NFSv3's table tells apart beside the service's and
// core's: the failed guard, which wraps ErrInvalid, the translation's
// refusal of a size past the largest file, MKNOD's of a type it does not
// make, and a listing's of another share's verifier and of a count too small.
var own = []error{vfs.ErrGuardFailed, errFBig, errBadType, errBadCookie, errTooSmall}

// answer names what the table answers err with on proc.
func answer(tab *core.ErrorTable, err error, proc uint32) string {
	s, reply, _, _ := tab.Map(err, &core.Op{Code: proc}, wire.VersNFS3)
	if !reply {
		return "no reply"
	}
	if n, ok := statusNames[s]; ok {
		return n
	}
	return fmt.Sprintf("%#x", uint32(s))
}

// golden renders every service and core error through the table core maps
// NFSv3 through: one line per error, or per procedure where the procedures
// differ, error -> status, then -> the error back where only that error
// reaches the status.
func golden(tab *core.ErrorTable) []byte {
	type line struct{ err, proc, status string }
	var lines []line
	reaches := map[string][]string{}
	for _, err := range slices.Concat(vfs.Errors(), core.Errors(), own) {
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
	b.WriteString("# NFSv3's error table: each service and core error -> the status it is\n")
	b.WriteString("# answered with, on a procedure where the procedures differ, then -> the\n")
	b.WriteString("# error back where that error alone reaches the status (RFC 21 section\n")
	b.WriteString("# 11.5). Rewrite with go test -update, and review the diff against the RFC.\n\n")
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

// Every row of NFSv3's error table is its golden line, NFS -> neutral -> NFS
// where the status names one error alone, so a status mapped differently, a
// quota scope swapped, a delay answered NOSPC, DelayCommit answered other than
// JUKEBOX, a never-met row answered other than the fault, or ErrDeletePending
// answered NOENT shows as a diff against the reviewed file.
func TestErrorsGolden(t *testing.T) {
	got := golden(Table(&Handlers{}).Errors)
	if *update {
		if err := os.MkdirAll("testdata", 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(goldenPath, got, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(goldenPath)
	if err != nil {
		t.Fatalf("read %s: %v", goldenPath, err)
	}
	if string(got) != string(want) {
		t.Errorf("NFSv3's error table differs from %s; review it against RFC 21 section 11.5, then rerun with -update.\ngot:\n%s", goldenPath, got)
	}
}

// atFault reports whether RFC 21 section 11.5 leaves err at NFSv3's fault on
// proc: no NFSv3 cell, a never-met row, or a status on other procedures only.
// Written from the RFC, not from the table.
func atFault(err error, proc uint32) bool {
	switch {
	case errors.Is(err, vfs.ErrState), errors.Is(err, vfs.ErrRangeNotLocked),
		errors.Is(err, vfs.ErrBlocked), errors.Is(err, vfs.ErrPastEnd),
		errors.Is(err, vfs.ErrLogonFailure):
		return true
	case errors.Is(err, vfs.ErrCross):
		return !errors.Is(err, &vfs.CrossError{Kind: vfs.CrossShare}) &&
			!errors.Is(err, &vfs.CrossError{Kind: vfs.CrossProject})
	case errors.Is(err, vfs.ErrIO):
		return proc != procRead && proc != procWrite && proc != procCommit
	case errors.Is(err, vfs.ErrUnavailable), errors.Is(err, vfs.ErrCorrupt), errors.Is(err, vfs.ErrLost):
		return proc != procRead
	}
	return false
}

// Every error of vfs.Errors() reaches a status of its own or, where RFC 21
// section 11.5 says so, the fault, on every procedure: a service error added
// with no NFSv3 row falls to the fault by default and fails here.
func TestEveryServiceErrorHasAStatus(t *testing.T) {
	tab := Table(&Handlers{}).Errors
	fault := core.Status(wire.NFS3ErrServerFault)
	for _, err := range vfs.Errors() {
		for _, p := range procs {
			s, reply, _, _ := tab.Map(err, &core.Op{Code: p.code}, wire.VersNFS3)
			if !reply {
				t.Errorf("%v on %s: no reply, want a status", err, p.name)
				continue
			}
			if want := atFault(err, p.code); (s == fault) != want {
				t.Errorf("%v on %s: answered %s, at the fault %v, want at the fault %v",
					err, p.name, answer(tab, err, p.code), s == fault, want)
			}
		}
	}
}
