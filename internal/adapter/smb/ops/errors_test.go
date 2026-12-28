package ops

import (
	"cmp"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/ops/ioctl"
	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// commands is every command of MS-SMB2 2.2.1.2, by its code.
var commands = []string{
	"NEGOTIATE", "SESSION_SETUP", "LOGOFF", "TREE_CONNECT", "TREE_DISCONNECT", "CREATE", "CLOSE", "FLUSH", "READ",
	"WRITE", "LOCK", "IOCTL", "CANCEL", "ECHO", "QUERY_DIRECTORY", "CHANGE_NOTIFY", "QUERY_INFO", "SET_INFO", "OPLOCK_BREAK",
}

// statuses is the value of every status testdata/errors.golden names, written
// from MS-ERREF 2.3.1, not from wire.
var statuses = map[string]core.Status{
	"STATUS_NOTIFY_ENUM_DIR":          0x0000010C,
	"STATUS_BUFFER_OVERFLOW":          0x80000005,
	"STATUS_INVALID_HANDLE":           0xC0000008,
	"STATUS_INVALID_PARAMETER":        0xC000000D,
	"STATUS_MORE_PROCESSING_REQUIRED": 0xC0000016,
	"STATUS_ACCESS_DENIED":            0xC0000022,
	"STATUS_OBJECT_NAME_INVALID":      0xC0000033,
	"STATUS_OBJECT_NAME_NOT_FOUND":    0xC0000034,
	"STATUS_OBJECT_NAME_COLLISION":    0xC0000035,
	"STATUS_SHARING_VIOLATION":        0xC0000043,
	"STATUS_EA_TOO_LARGE":             0xC0000050,
	"STATUS_FILE_LOCK_CONFLICT":       0xC0000054,
	"STATUS_LOCK_NOT_GRANTED":         0xC0000055,
	"STATUS_DELETE_PENDING":           0xC0000056,
	"STATUS_PRIVILEGE_NOT_HELD":       0xC0000061,
	"STATUS_LOGON_FAILURE":            0xC000006D,
	"STATUS_RANGE_NOT_LOCKED":         0xC000007E,
	"STATUS_DISK_FULL":                0xC000007F,
	"STATUS_INSUFFICIENT_RESOURCES":   0xC000009A,
	"STATUS_MEDIA_WRITE_PROTECTED":    0xC00000A2,
	"STATUS_FILE_IS_A_DIRECTORY":      0xC00000BA,
	"STATUS_NOT_SUPPORTED":            0xC00000BB,
	"STATUS_NETWORK_NAME_DELETED":     0xC00000C9,
	"STATUS_BAD_NETWORK_NAME":         0xC00000CC,
	"STATUS_NOT_SAME_DEVICE":          0xC00000D4,
	"STATUS_INTERNAL_ERROR":           0xC00000E5,
	"STATUS_DIRECTORY_NOT_EMPTY":      0xC0000101,
	"STATUS_FILE_CORRUPT_ERROR":       0xC0000102,
	"STATUS_NOT_A_DIRECTORY":          0xC0000103,
	"STATUS_CANCELLED":                0xC0000120,
	"STATUS_CANNOT_DELETE":            0xC0000121,
	"STATUS_FILE_CLOSED":              0xC0000128,
	"STATUS_IO_DEVICE_ERROR":          0xC0000185,
	"STATUS_USER_SESSION_DELETED":     0xC0000203,
	"STATUS_DUPLICATE_OBJECTID":       0xC000022A,
	"STATUS_NETWORK_SESSION_EXPIRED":  0xC000035C,
	"STATUS_FILE_NOT_AVAILABLE":       0xC0000467,
}

// statedStatuses reads testdata/errors.golden: for each error's text, the status of
// each command its lines name, and of every other under "*".
func statedStatuses(t *testing.T) map[string]map[string]string {
	t.Helper()
	data, err := os.ReadFile("testdata/errors.golden")
	if err != nil {
		t.Fatal(err)
	}
	lines := map[string]map[string]string{}
	for line := range strings.Lines(string(data)) {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		f := strings.SplitN(line, " ", 3)
		if len(f) != 3 {
			t.Fatalf("errors.golden: %q is no status, commands and error", line)
		}
		status, names, text := f[0], f[1], f[2]
		if _, ok := statuses[status]; !ok && status != "NO_REPLY" {
			t.Fatalf("errors.golden: %q names no status of the test's", line)
		}
		for name := range strings.SplitSeq(names, ",") {
			if name != "*" && !slices.Contains(commands, name) {
				t.Fatalf("errors.golden: %q names no command %s", line, name)
			}
			if lines[text] == nil {
				lines[text] = map[string]string{}
			}
			if lines[text][name] != "" {
				t.Fatalf("errors.golden: %q answers %s twice", line, name)
			}
			lines[text][name] = status
		}
	}
	return lines
}

// Every service error, one value of each kind, a delay with no cause, and
// every refusal of core's is answered on every command by the status RFC 22
// §16.5 gives it, which testdata/errors.golden states by hand. An error added
// with no line fails here, and so does a line whose error is gone.
func TestEachErrorIsAnsweredItsStatus(t *testing.T) {
	want := statedStatuses(t)
	errs := Table(&Handlers{}).Errors
	for _, err := range slices.Concat(vfs.Errors(), core.Errors(), []error{&vfs.Delay{}}) {
		lines := want[err.Error()]
		delete(want, err.Error())
		if lines["*"] == "" {
			t.Errorf("%v has no line in errors.golden for every command", err)
			continue
		}
		for code, name := range commands {
			w := cmp.Or(lines[name], lines["*"])
			s, reply, _, notFailure := errs.Map(err, &core.Op{Code: uint32(code)}, wire.Dialect311)
			if reply != (w != "NO_REPLY") || (reply && s != statuses[w]) || notFailure {
				t.Errorf("%v on %s is answered %#x, reply %t, no failure %t; want %s", err, name, uint32(s), reply, notFailure, w)
			}
		}
	}
	for text := range want {
		t.Errorf("errors.golden has a line for %q, which is no error of the service's or of core's", text)
	}
}

// Every error the table is handed has a row, with no command and on each
// command served, at every dialect and before there is one: an error that
// reached the fault by no row would hide that nobody chose it.
func TestTheErrorTableIsTotal(t *testing.T) {
	tb := Table(&Handlers{})
	for _, g := range tb.Errors.Gaps(receives(), tb.Ops, core.Range{First: 0, Last: wire.Dialect311}) {
		name := "no command"
		if g.Op != nil {
			name = g.Op.Name
		}
		t.Errorf("%v on %s at version %#x has no row", g.Err, name, g.Version)
	}
}

// The answers that are no failures, after which a chain's related members run,
// are the pairs RFC 22 §16.5 lists that arise, each on its command alone.
func TestTheAnswersThatAreNoFailures(t *testing.T) {
	want := map[error]string{
		errMoreProcessing:         "SESSION_SETUP STATUS_MORE_PROCESSING_REQUIRED",
		errInfoCut:                "QUERY_INFO STATUS_BUFFER_OVERFLOW",
		protocol.ErrNotifyEnumDir: "CHANGE_NOTIFY STATUS_NOTIFY_ENUM_DIR",
		ioctl.ErrPipeCut:          "IOCTL STATUS_BUFFER_OVERFLOW",
		ioctl.ErrReparseCut:       "IOCTL STATUS_BUFFER_OVERFLOW",
		ioctl.ErrCopyLimits:       "IOCTL STATUS_INVALID_PARAMETER",
	}
	got := map[error]string{}
	for _, r := range Table(&Handlers{}).Errors.NotFailures() {
		var on []string
		for _, c := range r.Ops {
			on = append(on, commands[c])
		}
		name := fmt.Sprintf("%#x", uint32(r.Status))
		for n, s := range statuses {
			if s == r.Status {
				name = n
			}
		}
		got[r.Err] = strings.Join(on, ",") + " " + name
	}
	if !maps.Equal(got, want) {
		t.Errorf("the rows that are no failures are\n%v\nwant\n%v", got, want)
	}
}

// While the adapter drains, only the commands that release or flush what the
// service waits on run (RFC 22 §16.5): a break's acknowledgement refused there
// would leave the break to its deadline. A LOCK and a WRITE say what they do
// per request. The rows served are asked too, each under its command's name.
func TestEachCommandsRole(t *testing.T) {
	want := map[string]core.Role{
		"LOGOFF": core.RoleRelease, "CLOSE": core.RoleRelease, "OPLOCK_BREAK": core.RoleRelease, "FLUSH": core.RoleFlush,
	}
	var rows []*core.Op
	for code, name := range commands {
		rows = append(rows, core.Row(uint32(code), name, core.NeedsNothing, node().negotiate))
	}
	served := Table(&Handlers{}).Ops
	for _, op := range slices.Concat(slices.Collect(maps.Values(table(holds{}, rows...).Ops)), slices.Collect(maps.Values(served))) {
		if op.Role != want[op.Name] {
			t.Errorf("%s has role %d, want %d", op.Name, op.Role, want[op.Name])
		}
	}
	for code, name := range commands {
		if op := served[uint32(code)]; op != nil && op.Name != name {
			t.Errorf("command %#x is served as %s, want %s", code, op.Name, name)
		}
	}
}
