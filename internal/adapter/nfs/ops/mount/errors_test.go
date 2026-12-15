package mount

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

// statusNames names every status MOUNT's table may answer, written from RFC
// 1813 Appendix I, RFC 5531 section 9 and RFC 2203 section 5.3.3.3, not from
// the table.
var statusNames = map[core.Status]string{
	core.Status(wire.MNT3ErrNoEnt):       "MNT3ERR_NOENT",
	core.Status(wire.MNT3ErrIO):          "MNT3ERR_IO",
	core.Status(wire.MNT3ErrAcces):       "MNT3ERR_ACCES",
	core.Status(wire.MNT3ErrNotDir):      "MNT3ERR_NOTDIR",
	core.Status(wire.MNT3ErrInval):       "MNT3ERR_INVAL",
	core.Status(wire.MNT3ErrNameTooLong): "MNT3ERR_NAMETOOLONG",

	core.Status(wire.StatusAccept | wire.AcceptProcUnavail): "PROC_UNAVAIL",
	core.Status(wire.StatusAccept | wire.AcceptGarbageArgs): "GARBAGE_ARGS",
	core.Status(wire.StatusAccept | wire.AcceptSystemErr):   "SYSTEM_ERR",
	core.Status(wire.StatusAuth | wire.AuthTooWeak):         "AUTH_ERROR AUTH_TOOWEAK",
	core.Status(wire.StatusAuth | wire.AuthCtxProblem):      "AUTH_ERROR RPCSEC_GSS_CTXPROBLEM",
}

// answer names what the table answers err with on MNT, the one procedure
// whose result carries a mountstat3.
func answer(tab *core.ErrorTable, err error) string {
	s, reply, _, _ := tab.Map(err, &core.Op{Code: procMnt}, wire.VersMount3)
	if !reply {
		return "no reply"
	}
	if n, ok := statusNames[s]; ok {
		return n
	}
	return fmt.Sprintf("%#x", uint32(s))
}

// errorsGolden renders every service and core error through MOUNT's table: one
// line per error, error -> status, then -> the error back where only that
// error reaches the status.
func errorsGolden(tab *core.ErrorTable) []byte {
	type line struct{ err, status string }
	var lines []line
	reaches := map[string][]string{}
	for _, err := range slices.Concat(vfs.Errors(), core.Errors()) {
		l := line{err.Error(), answer(tab, err)}
		lines = append(lines, l)
		if !slices.Contains(reaches[l.status], l.err) {
			reaches[l.status] = append(reaches[l.status], l.err)
		}
	}

	var b strings.Builder
	b.WriteString("# MOUNT's error table: each service and core error -> the status it is\n")
	b.WriteString("# answered with, then -> the error back where that error alone reaches\n")
	b.WriteString("# the status (RFC 21 section 11.5). Rewrite with go test -update, and\n")
	b.WriteString("# review the diff against the RFC.\n\n")
	for _, l := range lines {
		b.WriteString(l.err + " -> " + l.status)
		if r := reaches[l.status]; len(r) == 1 {
			b.WriteString(" -> " + r[0])
		}
		b.WriteString("\n")
	}
	return []byte(b.String())
}

// Every row of MOUNT's error table is its golden line, MOUNT -> neutral ->
// MOUNT where the status names one error alone, so a status mapped
// differently, a removed share or a delay answered other than MNT3ERR_ACCES,
// a delay left unanswered, or a fault other than SYSTEM_ERR shows as a diff
// against the reviewed file.
func TestErrorsGolden(t *testing.T) {
	got := errorsGolden(Table(&Handlers{}).Errors)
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
		t.Errorf("MOUNT's error table differs from %s; review it against RFC 21 section 11.5, then rerun with -update.\ngot:\n%s", goldenPath, got)
	}
}

// mountAnswer is what RFC 21 section 11.5 and MOUNT's column answer err
// with, written from them, not from the table; "" for the fault.
func mountAnswer(err error) string {
	for _, c := range []struct {
		err  error
		want string
	}{
		{vfs.ErrNotFound, "MNT3ERR_NOENT"},
		{vfs.ErrStale, "MNT3ERR_ACCES"},
		{vfs.ErrAccess, "MNT3ERR_ACCES"},
		{vfs.ErrNotDir, "MNT3ERR_NOTDIR"},
		{vfs.ErrInvalid, "MNT3ERR_INVAL"},
		{vfs.ErrNameTooLong, "MNT3ERR_NAMETOOLONG"},
		{vfs.ErrIO, "MNT3ERR_IO"},
		{vfs.ErrInconsistent, "MNT3ERR_IO"},
		{vfs.ErrDelay, "MNT3ERR_ACCES"},
		{vfs.ErrWrongSecurity, "AUTH_ERROR AUTH_TOOWEAK"},
	} {
		if errors.Is(err, c.err) {
			return c.want
		}
	}
	return ""
}

// Every error of vfs.Errors() reaches the status MOUNT's column gives it or,
// with none, the fault SYSTEM_ERR, never a status by default: a service error
// added with a row it should not have, or a row lost, fails here.
func TestEveryServiceErrorHasAStatus(t *testing.T) {
	tab := Table(&Handlers{}).Errors
	for _, err := range vfs.Errors() {
		want := mountAnswer(err)
		if want == "" {
			want = "SYSTEM_ERR"
		}
		if got := answer(tab, err); got != want {
			t.Errorf("%v: answered %s, want %s", err, got, want)
		}
	}
}
