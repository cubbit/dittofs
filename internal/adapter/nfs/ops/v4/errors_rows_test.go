package v4

import (
	"bytes"
	"os"
	"slices"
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

// Each error the file-handle, name, attribute, I/O, OPEN, CLOSE,
// OPEN_CONFIRM, OPEN_DOWNGRADE, lock and stateid operations, NFSv4.2's SEEK,
// DEALLOCATE, COPY, CLONE and READ_PLUS among them, and READDIR meet, the
// operations this server does not serve, and each open-state error, is
// answered, under each of NFSv4.0, NFSv4.1 and NFSv4.2 that defines the
// operation, by the status the golden table gives it, RFC 21 section 11.5's
// row: the members' table maps it so, and a service error injected on the
// call an operation is due, and READ_PLUS's on its Read as on its Seek, is
// answered so, with nothing past the status but SETATTR's empty attrsset and
// the LOCK4denied of a lock conflict, a mutating call made and refused, while
// TEST_STATEID answers a status RFC 8881 section 18.48.3 lists as its
// stateid's, the operation NFS4_OK; an error listed for every operation is
// mapped with none (RFC 21 section 11.6, RFC 20 section 4.5).
func TestEachErrorHasItsRow(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	saved := newFile(t, rn, "saved", vfs.CreateArgs{Kind: vfs.CreateRegular})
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
		"Delay(clone)":        {&vfs.Delay{Cause: vfs.DelayClone}, true},
		"Delay(recall)":       {&vfs.Delay{Cause: vfs.DelayRecall}, true},
		"ErrWrongSecurity":    {vfs.ErrWrongSecurity, true},
		"nothing-saved":       {errNoSavedFH, false},
		"empty-name":          {errEmptyName, false},
		"dot-name":            {errDotName, false},
		"expired":             {core.ErrExpired, false},
		"bad-style":           {errBadStyle, false},
		"ErrPerm":             {vfs.ErrPerm, true},
		"ErrUnknownPrincipal": {vfs.ErrUnknownPrincipal, true},
		"ErrIO":               {vfs.ErrIO, true},
		"ErrPastEnd":          {vfs.ErrPastEnd, true},
		"union-not-supp":      {errUnionNotSupp, false},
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
		"ErrExist":            {vfs.ErrExist, true},
		"ErrNotEmpty":         {vfs.ErrNotEmpty, true},
		"ReadOnly(marker)":    {&vfs.AccessError{Cause: vfs.AccessReadOnly}, true},
		"system-security":     {&vfs.AccessError{Cause: vfs.AccessSystemSecurity}, true},
		"Cross(share)":        {&vfs.CrossError{Kind: vfs.CrossShare}, true},
		"Cross(project)":      {&vfs.CrossError{Kind: vfs.CrossProject}, true},
		"Quota(share)":        {&vfs.QuotaError{Scope: vfs.QuotaShare}, true},
		"Quota(project)":      {&vfs.QuotaError{Scope: vfs.QuotaProject}, true},
		"Quota(user)":         {&vfs.QuotaError{Scope: vfs.QuotaUser}, true},
		"Quota(group)":        {&vfs.QuotaError{Scope: vfs.QuotaGroup}, true},
		"Cross(namespace)":    {&vfs.CrossError{Kind: vfs.CrossNamespace}, true},
		"not-supp":            {errNotSupp, false},
		"ErrDeletePending":    {vfs.ErrDeletePending, true},
		"Delay(capacity)":     {&vfs.Delay{Cause: vfs.DelayCapacity}, true},
		"bad-type":            {errBadType, false},
		"not-symlink":         {errNotSymlink, false},
		"StaleState":          {&vfs.StateError{Kind: vfs.StateStaleState}, true},
		"OldState":            {&vfs.StateError{Kind: vfs.StateOldState}, true},
		"BadState":            {&vfs.StateError{Kind: vfs.StateBadState}, true},
		"NotYours":            {&vfs.StateError{Kind: vfs.StateNotYours}, true},
		"NotYours(sessioned)": {&vfs.StateError{Kind: vfs.StateNotYours, Sessioned: true}, true},
		"StaleClient":         {&vfs.StateError{Kind: vfs.StateStaleClient}, true},
		"Revoked":             {&vfs.StateError{Kind: vfs.StateRevoked}, true},
		"Revoked(admin)":      {&vfs.StateError{Kind: vfs.StateRevoked, Admin: true}, true},
		"BadSeqID":            {&vfs.StateError{Kind: vfs.StateBadSeqID}, true},
		"LocksHeld":           {&vfs.StateError{Kind: vfs.StateLocksHeld}, true},
		"NoGrace":             {&vfs.StateError{Kind: vfs.StateNoGrace}, true},
		"NoReclaim":           {&vfs.StateError{Kind: vfs.StateNoReclaim}, true},
		"ReclaimConflict":     {&vfs.StateError{Kind: vfs.StateReclaimConflict}, true},
		"OpenMode":            {&vfs.StateError{Kind: vfs.StateOpenMode}, true},
		"NoRecall":            {&vfs.StateError{Kind: vfs.StateNoRecall}, true},
		"share-mode":          {errShareMode, false},
		"create-how":          {errCreateHow, false},
		"bad-cookie":          {errBadCookie, false},
		"cookie-not-same":     {errCookieVerf, false},
		"too-small":           {errListTooSmall, false},
		"unread":              {errUnread, false},
		"past-bound":          {errAttrsPastBound, false},
		"Invalid(too-big)":    {&vfs.InvalidError{Cause: vfs.TooBig}, true},
		"no-xattr":            {errNoXattr, false},
		"xattr2big":           {errXattr2Big, false},
		"bad-option":          {errBadOption, false},
		"too-small-list":      {errTooSmallList, false},
		"ErrRangeNotLocked":   {vfs.ErrRangeNotLocked, true},
		"lock-range":          {errLockRange, false},
	}
	cl := nfs40(t, rn, "c40") // OPEN's owner over NFSv4.0, a client it confirmed
	ops := map[string]struct {
		code uint32
		call vfs.Op
		args []byte
		in   vfs.Handle // the current filehandle; nil: none
		fail []byte     // what the result carries past a failure's status
		save vfs.Handle // the saved filehandle; nil: none
	}{
		"PUTROOTFH":       {codePutRootFH, vfs.OpRoot, nil, nil, nil, nil},
		"PUTPUBFH":        {codePutPubFH, vfs.OpRoot, nil, nil, nil, nil},
		"RESTOREFH":       {codeRestoreFH, 0, nil, nil, nil, nil},
		"LOOKUP":          {codeLookup, vfs.OpLookup, opaque([]byte("f")), rn.Mem.Store.Root, nil, nil},
		"LOOKUPP":         {codeLookupp, vfs.OpLookup, nil, rn.Mem.Store.Root, nil, nil},
		"SECINFO":         {codeSecInfo, vfs.OpSecInfo, opaque([]byte("f")), rn.Mem.Store.Root, nil, nil},
		"SECINFO_NO_NAME": {codeSecInfoNoName, vfs.OpSecInfo, words(0), rn.Mem.Store.Root, nil, nil},
		"SETATTR":         {codeSetAttr, vfs.OpSetAttr, append(anonymous, fattrVals(words(0o600), bitMode)...), rn.Mem.Store.Root, words(0), nil},
		"ACCESS":          {codeAccess, vfs.OpAccess, words(0x1f), rn.Mem.Store.Root, nil, nil},
		"GETATTR":         {codeGetAttr, vfs.OpGetAttr, bitmap(1), rn.Mem.Store.Root, nil, nil},
		"VERIFY":          {codeVerify, vfs.OpGetAttr, fattrVals(u64(0), bitSize), rn.Mem.Store.Root, nil, nil},
		"NVERIFY":         {codeNVerify, vfs.OpGetAttr, fattrVals(u64(0), bitSize), rn.Mem.Store.Root, nil, nil},
		"CREATE":          {codeCreate, vfs.OpCreate, createOf(typeDir, nil, "f", nil), rn.Mem.Store.Root, nil, nil},
		"LINK":            {codeLink, vfs.OpLink, opaque([]byte("l")), rn.Mem.Store.Root, nil, saved},
		"REMOVE":          {codeRemove, vfs.OpUnlink, opaque([]byte("f")), rn.Mem.Store.Root, nil, nil},
		"RENAME":          {codeRename, vfs.OpRename, append(opaque([]byte("f")), opaque([]byte("g"))...), rn.Mem.Store.Root, nil, rn.Mem.Store.Root},
		"READLINK":        {codeReadLink, vfs.OpGetAttr, nil, rn.Mem.Store.Root, nil, nil},
		"READ":            {codeRead, vfs.OpRead, readArgsOf(anonymous, 0, 4), rn.Mem.Store.Root, nil, nil},
		"WRITE":           {codeWrite, vfs.OpWrite, writeArgsOf(anonymous, 0, unstable, []byte("d")), rn.Mem.Store.Root, nil, nil},
		"COMMIT":          {codeCommit, vfs.OpCommit, append(u64(0), words(0)...), rn.Mem.Store.Root, nil, nil},
		"SEEK":            {codeSeek, vfs.OpSeek, seekArgsOf(anonymous, 0, seekForData), rn.Mem.Store.Root, nil, nil},
		"DEALLOCATE":      {codeDeallocate, vfs.OpDeallocate, deallocateArgsOf(anonymous, 0, 1), rn.Mem.Store.Root, nil, nil},
		"OPEN":            {codeOpen, vfs.OpOpen, openArgsOf(1, accessRead, denyNone, cl, "oo", byName("f")), rn.Mem.Store.Root, nil, nil},
		"CLOSE":           {codeClose, vfs.OpClose, closeArgsOf(1, anOpen), rn.Mem.Store.Root, nil, nil},
		"OPEN_CONFIRM":    {codeOpenConfirm, vfs.OpConfirmOpen, confirmArgsOf(anOpen, 1), rn.Mem.Store.Root, nil, nil},
		"OPEN_DOWNGRADE":  {codeOpenDowngrade, vfs.OpDowngrade, downgradeArgsOf(anOpen, 1, accessRead, denyNone), rn.Mem.Store.Root, nil, nil},
		"COPY":            {codeCopy, vfs.OpCopy, copyArgsOf(anonymous, anonymous, 0, 0, 1), rn.Mem.Store.Root, nil, rn.Mem.Store.Root},
		"CLONE":           {codeClone, vfs.OpClone, cloneArgsOf(anonymous, anonymous, 0, 0, 1), rn.Mem.Store.Root, nil, rn.Mem.Store.Root},
		"READ_PLUS":       {codeReadPlus, vfs.OpSeek, readPlusArgsOf(anonymous, 0, 4), rn.Mem.Store.Root, nil, nil},
		"GETXATTR":        {codeGetXattr, vfs.OpXattrs, opaque([]byte("a")), rn.Mem.Store.Root, nil, nil},
		"SETXATTR":        {codeSetXattr, vfs.OpSetXattr, setxattrOf(optionEither, "a", "1"), rn.Mem.Store.Root, nil, nil},
		"LISTXATTRS":      {codeListXattrs, vfs.OpXattrs, listxattrsOf(0, 1024), rn.Mem.Store.Root, nil, nil},
		"REMOVEXATTR":     {codeRemoveXattr, vfs.OpRemoveXattr, opaque([]byte("a")), rn.Mem.Store.Root, nil, nil},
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
		"READDIR":         {codeReadDir, vfs.OpReadDir, readdirCall(0, 0, 4096, 1), rn.Mem.Store.Root, nil, nil},
		"*":               {}, // every operation: mapped with none, and no member run

		// LOCK naming a new lock owner, so its StaleClient keeps the stale
		// client ID; LOCKT over NFSv4.0 reads the record of cl, which NFSv4.0
		// confirmed, before its call.
		"LOCK":              {codeLock, vfs.OpLock, newOwnerArgsOf(typeWrite, 0, 1, 1, anOpen, 0, cl, "lo"), rn.Mem.Store.Root, nil, nil},
		"LOCKT":             {codeLockT, vfs.OpTestLock, locktArgsOf(typeWrite, 0, 1, cl, "lo"), rn.Mem.Store.Root, nil, nil},
		"LOCKU":             {codeLockU, vfs.OpUnlock, lockuArgsOf(typeWrite, 1, aLock, 0, 1), rn.Mem.Store.Root, nil, nil},
		"RELEASE_LOCKOWNER": {codeReleaseLockOwner, vfs.OpReleaseLockOwner, releaseArgsOf(cl, "lo"), nil, nil, nil},
		"TEST_STATEID":      {codeTestStateid, vfs.OpTestState, testStateidArgsOf(aLock), nil, nil, nil},
		"FREE_STATEID":      {codeFreeStateid, vfs.OpFreeState, aLock, nil, nil, nil},
	}
	// READ_PLUS's errors are met on its Read as on its Seek: injected again
	// on the Read of a READ_PLUS from 0 of a file of data, which reaches it.
	data := newFile(t, rn, "data", vfs.CreateArgs{Kind: vfs.CreateRegular})
	put(t, rn, data, 0, []byte("data"))
	reads := map[string]vfs.Handle{"READ_PLUS": data}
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
				var row *core.Op
				if name != "*" {
					row = c.members.Ops[op.code]
				}
				if s, reply, _, _ := c.members.Errors.Map(e.err, row, minor); s != core.Status(want) || !reply {
					t.Errorf("minor %d: %s meeting %s maps to %d, reply %v; want %d", minor, name, l.err, s, reply, want)
				}
				if !e.service || row == nil {
					continue
				}
				c.state().Cur.FH, c.state().Saved.FH = op.in, op.save
				rn.Faults.Fail(op.call, e.err)
				wantResult := append(opHead(op.code, want), op.fail...)
				if want == statusDenied { // the LOCK4denied of the range and type LOCK and LOCKT ask, no holder named
					wantResult = deniedAs(op.code, 0, 1, typeWrite, 0, "")
				}
				if op.code == codeTestStateid && slices.Contains(stateidStatuses, want) { // the stateid's status, the operation NFS4_OK
					wantResult = statusesOf(want)
				}
				var due adaptertest.Expect
				if vfs.Mutates(op.call) { // the operation's one mutating call, made and refused
					due.Call = op.call
				}
				switch op.call {
				case vfs.OpClose, vfs.OpConfirmOpen, vfs.OpDowngrade, vfs.OpLock, vfs.OpUnlock: // a revoked open or lock state then freed over NFSv4.0
					due.FreesRevoked = minor == 0
				}
				if got := nfsharness.Member(t, rn, c.members, op.code, c.r, op.args, due); !bytes.Equal(got, wantResult) {
					t.Errorf("minor %d: %s meeting %s answered %x, want %x", minor, name, l.err, got, wantResult)
				}
				if h, ok := reads[name]; ok {
					c.state().Cur.FH = h
					rn.Faults.Fail(vfs.OpRead, e.err)
					if got := nfsharness.Member(t, rn, c.members, op.code, c.r, op.args, due); !bytes.Equal(got, wantResult) {
						t.Errorf("minor %d: %s meeting %s on its Read answered %x, want %x", minor, name, l.err, got, wantResult)
					}
				}
			}
		}
	}
}
