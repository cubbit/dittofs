package v4

import (
	"bytes"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// errorLine is one line of testdata/errors.golden: an error, the operations
// it is met on, and the status answered under NFSv4.0, NFSv4.1 and NFSv4.2,
// -1 where the minor version does not define them.
type errorLine struct {
	err    string
	ops    []string
	status [3]int64
}

// errorLines reads testdata/errors.golden.
func errorLines(t *testing.T) []errorLine {
	t.Helper()
	data, err := os.ReadFile("testdata/errors.golden")
	if err != nil {
		t.Fatal(err)
	}
	var lines []errorLine
	for line := range strings.SplitSeq(string(data), "\n") {
		if line, _, _ = strings.Cut(line, "#"); strings.TrimSpace(line) == "" {
			continue
		}
		f := strings.Fields(line)
		if len(f) != 5 {
			t.Fatalf("errors.golden: %q holds %d fields, want 5", line, len(f))
		}
		l := errorLine{err: f[0], ops: strings.Split(f[1], ",")}
		for i, s := range f[2:] {
			if s == "-" {
				l.status[i] = -1
				continue
			}
			n, err := strconv.ParseUint(s, 10, 32)
			if err != nil {
				t.Fatalf("errors.golden: %q: %v", line, err)
			}
			l.status[i] = int64(n)
		}
		lines = append(lines, l)
	}
	return lines
}

// Each error the file-handle and name operations, GETATTR and READDIR meet is
// answered, under each of NFSv4.0, NFSv4.1 and NFSv4.2 that defines the
// operation, by the status the golden table gives it, RFC 21 section 11.5's
// row: the members' table maps it so, and a service error
// injected on the one call an operation makes is answered so, with nothing
// past the status (RFC 21 section 11.6, RFC 20 section 4.5).
func TestEachErrorHasItsRow(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	errs := map[string]struct {
		err     error
		service bool // injected on the call; else the adapter's own refusal
	}{
		"ErrNotFound":      {vfs.ErrNotFound, true},
		"ErrNotDir":        {vfs.ErrNotDir, true},
		"NotDir(symlink)":  {&vfs.TypeError{Err: vfs.ErrNotDir, Symlink: true}, true},
		"NotDir(other)":    {&vfs.TypeError{Err: vfs.ErrNotDir}, true},
		"ErrAccess":        {vfs.ErrAccess, true},
		"ErrStale":         {vfs.ErrStale, true},
		"ErrInvalid":       {vfs.ErrInvalid, true},
		"ErrNameTooLong":   {vfs.ErrNameTooLong, true},
		"ErrDelay":         {vfs.ErrDelay, true},
		"Delay(conflict)":  {&vfs.Delay{Cause: vfs.DelayConflict}, true},
		"Delay(resources)": {&vfs.Delay{Cause: vfs.DelayResources}, true},
		"Delay(commit)":    {&vfs.Delay{Cause: vfs.DelayCommit}, true},
		"ErrWrongSecurity": {vfs.ErrWrongSecurity, true},
		"ErrIO":            {vfs.ErrIO, true},
		"nothing-saved":    {errNoSavedFH, false},
		"empty-name":       {errEmptyName, false},
		"dot-name":         {errDotName, false},
		"expired":          {core.ErrExpired, false},
		"bad-style":        {errBadStyle, false},
		"set-only":         {errSetOnlyAttr, false},
		"bad-cookie":       {errBadCookie, false},
		"not-same":         {errCookieVerf, false},
		"too-small":        {errListTooSmall, false},
		"unread":           {errUnread, false},
		"past-bound":       {errAttrsPastBound, false},
	}
	ops := map[string]struct {
		code uint32
		call vfs.Op
		args []byte
		in   vfs.Handle // the current filehandle; nil: none
	}{
		"PUTROOTFH":       {codePutRootFH, vfs.OpRoot, nil, nil},
		"PUTPUBFH":        {codePutPubFH, vfs.OpRoot, nil, nil},
		"RESTOREFH":       {codeRestoreFH, 0, nil, nil},
		"LOOKUP":          {codeLookup, vfs.OpLookup, opaque([]byte("f")), rn.Mem.Store.Root},
		"LOOKUPP":         {codeLookupp, vfs.OpLookup, nil, rn.Mem.Store.Root},
		"SECINFO":         {codeSecInfo, vfs.OpSecInfo, opaque([]byte("f")), rn.Mem.Store.Root},
		"SECINFO_NO_NAME": {codeSecInfoNoName, vfs.OpSecInfo, words(0), rn.Mem.Store.Root},
		"GETATTR":         {codeGetAttr, vfs.OpGetAttr, bitmap(1), rn.Mem.Store.Root},
		"READDIR":         {codeReadDir, vfs.OpReadDir, readdirCall(0, 0, 4096, 1), rn.Mem.Store.Root},
	}
	lines := errorLines(t)
	if len(lines) == 0 {
		t.Fatal("errors.golden holds no line")
	}
	for _, l := range lines {
		e, ok := errs[l.err]
		if !ok {
			t.Fatalf("errors.golden names %q, which the test does not know", l.err)
		}
		for _, name := range l.ops {
			op, ok := ops[name]
			if !ok {
				t.Fatalf("errors.golden names the operation %q, which the test does not know", name)
			}
			for minor := range core.Version(3) {
				if l.status[minor] < 0 {
					continue
				}
				want := uint32(l.status[minor])
				c := newCompound(t, rn, rn.Mem.Admin(), minor)
				if s, reply, _ := c.members.Errors.Map(e.err, c.members.Ops[op.code], minor); s != core.Status(want) || !reply {
					t.Errorf("minor %d: %s meeting %s maps to %d, reply %v; want %d", minor, name, l.err, s, reply, want)
				}
				if !e.service {
					continue
				}
				c.state().Cur.FH = op.in
				rn.Faults.Fail(op.call, e.err)
				if got := c.do(op.code, op.args); !bytes.Equal(got, opHead(op.code, want)) {
					t.Errorf("minor %d: %s meeting %s answered %x, want %x", minor, name, l.err, got, opHead(op.code, want))
				}
			}
		}
	}
}
