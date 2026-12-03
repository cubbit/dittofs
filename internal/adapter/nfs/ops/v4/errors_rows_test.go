package v4

import (
	"bytes"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfsharness"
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

// Each error the file-handle, name, attribute and I/O operations meet, and
// the operations this server does not serve, is answered, under each of
// NFSv4.0, NFSv4.1 and NFSv4.2 that defines the operation, by the status the
// golden table gives it, RFC 21 section 11.5's row: the members' table maps
// it so, and a service error injected on the call an operation is due is
// answered so, with nothing past the status but SETATTR's empty attrsset
// (RFC 21 section 11.6, RFC 20 section 4.5).
func TestEachErrorHasItsRow(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	errs := map[string]struct {
		err     error
		service bool // injected on the call; else the adapter's own refusal
	}{
		"ErrNotFound":         {vfs.ErrNotFound, true},
		"ErrNotDir":           {vfs.ErrNotDir, true},
		"NotDir(symlink)":     {&vfs.TypeError{Err: vfs.ErrNotDir, Symlink: true}, true},
		"NotDir(other)":       {&vfs.TypeError{Err: vfs.ErrNotDir}, true},
		"Invalid(symlink)":    {&vfs.TypeError{Err: vfs.ErrInvalid, Symlink: true}, true},
		"Invalid(other)":      {&vfs.TypeError{Err: vfs.ErrInvalid}, true},
		"IsDir(other)":        {&vfs.TypeError{Err: vfs.ErrIsDir}, true},
		"ErrAccess":           {vfs.ErrAccess, true},
		"ErrStale":            {vfs.ErrStale, true},
		"ErrInvalid":          {vfs.ErrInvalid, true},
		"ErrNameTooLong":      {vfs.ErrNameTooLong, true},
		"ErrDelay":            {vfs.ErrDelay, true},
		"Delay(conflict)":     {&vfs.Delay{Cause: vfs.DelayConflict}, true},
		"Delay(resources)":    {&vfs.Delay{Cause: vfs.DelayResources}, true},
		"Delay(commit)":       {&vfs.Delay{Cause: vfs.DelayCommit}, true},
		"ErrWrongSecurity":    {vfs.ErrWrongSecurity, true},
		"nothing-saved":       {errNoSavedFH, false},
		"empty-name":          {errEmptyName, false},
		"dot-name":            {errDotName, false},
		"expired":             {core.ErrExpired, false},
		"bad-style":           {errBadStyle, false},
		"ErrPerm":             {vfs.ErrPerm, true},
		"ErrUnknownPrincipal": {vfs.ErrUnknownPrincipal, true},
		"ErrIO":               {vfs.ErrIO, true},
		"attr-not-supp":       {errAttrNotSupp, false},
		"not-settable":        {errNotSettable, false},
		"fbig":                {errFBig, false},
		"bad-stateid":         {errBadStateid, false},
		"set-only":            {errSetOnlyAttr, false},
		"not-comparable":      {errNotComparable, false},
		"not-same":            {errAttrsNotSame, false},
		"same":                {errAttrsSame, false},
		"ErrUnavailable":      {vfs.ErrUnavailable, true},
		"ErrCorrupt":          {vfs.ErrCorrupt, true},
		"ErrLost":             {vfs.ErrLost, true},
		"ErrIncomplete":       {vfs.ErrIncomplete, true},
		"ErrInconsistent":     {vfs.ErrInconsistent, true},
		"ErrLocked":           {vfs.ErrLocked, true},
		"ErrShareViolation":   {vfs.ErrShareViolation, true},
		"ErrGrace":            {vfs.ErrGrace, true},
		"ErrReadOnly":         {vfs.ErrReadOnly, true},
		"ErrNoSpace":          {vfs.ErrNoSpace, true},
		"ErrQuota":            {vfs.ErrQuota, true},
		"Quota(share)":        {&vfs.QuotaError{Scope: vfs.QuotaShare}, true},
		"Quota(project)":      {&vfs.QuotaError{Scope: vfs.QuotaProject}, true},
		"Quota(user)":         {&vfs.QuotaError{Scope: vfs.QuotaUser}, true},
		"Quota(group)":        {&vfs.QuotaError{Scope: vfs.QuotaGroup}, true},
		"not-supp":            {errNotSupp, false},
	}
	ops := map[string]struct {
		code uint32
		call vfs.Op
		args []byte
		in   vfs.Handle // the current filehandle; nil: none
		fail []byte     // what the result carries past a failure's status
	}{
		"PUTROOTFH":       {codePutRootFH, vfs.OpRoot, nil, nil, nil},
		"PUTPUBFH":        {codePutPubFH, vfs.OpRoot, nil, nil, nil},
		"RESTOREFH":       {codeRestoreFH, 0, nil, nil, nil},
		"LOOKUP":          {codeLookup, vfs.OpLookup, opaque([]byte("f")), rn.Mem.Store.Root, nil},
		"LOOKUPP":         {codeLookupp, vfs.OpLookup, nil, rn.Mem.Store.Root, nil},
		"SECINFO":         {codeSecInfo, vfs.OpSecInfo, opaque([]byte("f")), rn.Mem.Store.Root, nil},
		"SECINFO_NO_NAME": {codeSecInfoNoName, vfs.OpSecInfo, words(0), rn.Mem.Store.Root, nil},
		"SETATTR":         {codeSetAttr, vfs.OpSetAttr, append(anonymous, fattrVals(words(0o600), bitMode)...), rn.Mem.Store.Root, words(0)},
		"ACCESS":          {codeAccess, vfs.OpAccess, words(0x1f), rn.Mem.Store.Root, nil},
		"GETATTR":         {codeGetAttr, vfs.OpGetAttr, bitmap(1), rn.Mem.Store.Root, nil},
		"VERIFY":          {codeVerify, vfs.OpGetAttr, fattrVals(u64(0), bitSize), rn.Mem.Store.Root, nil},
		"NVERIFY":         {codeNVerify, vfs.OpGetAttr, fattrVals(u64(0), bitSize), rn.Mem.Store.Root, nil},
		"READ":            {codeRead, vfs.OpRead, readArgsOf(anonymous, 0, 4), rn.Mem.Store.Root, nil},
		"WRITE":           {codeWrite, vfs.OpWrite, writeArgsOf(anonymous, 0, unstable, []byte("d")), rn.Mem.Store.Root, nil},
		"COMMIT":          {codeCommit, vfs.OpCommit, append(u64(0), words(0)...), rn.Mem.Store.Root, nil},
		"OPENATTR":        {code: codeOpenAttr},
		"DELEGPURGE":      {code: codeDelegPurge},
		"SET_SSV":         {code: codeSetSSV},
		"LAYOUTGET":       {code: codeLayoutGet},
		"LAYOUTCOMMIT":    {code: codeLayoutCommit},
		"LAYOUTRETURN":    {code: codeLayoutReturn},
		"GETDEVICEINFO":   {code: codeGetDeviceInfo},
		"GETDEVICELIST":   {code: codeGetDeviceList},
		"ALLOCATE":        {code: codeAllocate},
		"COPY_NOTIFY":     {code: codeCopyNotify},
		"IO_ADVISE":       {code: codeIOAdvise},
		"WRITE_SAME":      {code: codeWriteSame},
		"LAYOUTERROR":     {code: codeLayoutError},
		"LAYOUTSTATS":     {code: codeLayoutStats},
		"OFFLOAD_STATUS":  {code: codeOffloadStatus},
		"OFFLOAD_CANCEL":  {code: codeOffloadCancel},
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
				if s, reply, _, _ := c.members.Errors.Map(e.err, c.members.Ops[op.code], minor); s != core.Status(want) || !reply {
					t.Errorf("minor %d: %s meeting %s maps to %d, reply %v; want %d", minor, name, l.err, s, reply, want)
				}
				if !e.service {
					continue
				}
				c.state().Cur.FH = op.in
				rn.Faults.Fail(op.call, e.err)
				wantResult := append(opHead(op.code, want), op.fail...)
				var due adaptertest.Expect
				switch op.call {
				case vfs.OpSetAttr, vfs.OpWrite, vfs.OpCommit: // the mutating calls here, made and refused
					due.Call = op.call
				}
				if got := nfsharness.Member(t, rn, c.members, op.code, c.r, op.args, due); !bytes.Equal(got, wantResult) {
					t.Errorf("minor %d: %s meeting %s answered %x, want %x", minor, name, l.err, got, wantResult)
				}
			}
		}
	}
}
