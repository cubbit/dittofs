package ops

import (
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/ops/ioctl"
	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// The statuses, written from MS-ERREF 2.3, not from wire.
const (
	statusInvalidParameter      core.Status = 0xC000000D
	statusEndOfFile             core.Status = 0xC0000011
	statusAccessDenied          core.Status = 0xC0000022
	statusFileLockConflict      core.Status = 0xC0000054
	statusLockNotGranted        core.Status = 0xC0000055
	statusRangeNotLocked        core.Status = 0xC000007E
	statusInsufficientResources core.Status = 0xC000009A
	statusMediaWriteProtected   core.Status = 0xC00000A2
	statusNotSupported          core.Status = 0xC00000BB
	statusNetworkNameDeleted    core.Status = 0xC00000C9
	statusBadNetworkName        core.Status = 0xC00000CC
	statusInternalError         core.Status = 0xC00000E5
	statusCancelled             core.Status = 0xC0000120
	statusInvalidLockRange      core.Status = 0xC00001A1
	statusUserSessionDeleted    core.Status = 0xC0000203
)

// Table's errors answer core's refusals as SMB does: a malformed message
// STATUS_INVALID_PARAMETER, a command the table or the dialect lacks
// STATUS_NOT_SUPPORTED, one that needs a session and has none
// STATUS_USER_SESSION_DELETED, a request cancelled STATUS_CANCELLED, one the
// node or its connection has no room to hold STATUS_INSUFFICIENT_RESOURCES, a
// VALIDATE_NEGOTIATE_INFO that closed its connection and a drain's refusal
// nothing, and any other error STATUS_INTERNAL_ERROR, each also when wrapped.
func TestTableAnswersCoreRefusals(t *testing.T) {
	errs := Table(&Handlers{}).Errors
	for _, c := range []struct {
		name   string
		err    error
		status core.Status
		reply  bool
	}{
		{"a malformed message", core.ErrDecode, statusInvalidParameter, true},
		{"a command the table lacks", core.ErrNotSupported, statusNotSupported, true},
		{"a command the dialect lacks", core.ErrVersion, statusNotSupported, true},
		{"a request its client cancelled", core.ErrCancelled, statusCancelled, true},
		{"one more to wait than may", core.ErrTooManyPending, statusInsufficientResources, true},
		{"a node pool that is spent", &vfs.Delay{Cause: vfs.DelayResources}, statusInsufficientResources, true},
		{"a request a drain refuses", core.ErrDraining, 0, false},
		{"one whose share moved", core.ErrMoved, 0, false},
		{"a VALIDATE_NEGOTIATE_INFO refused", ioctl.ErrValidate, 0, false},
		{"a request with no session", core.ErrNoSession, statusUserSessionDeleted, true},
		{"a request with no tree", core.ErrNoTree, statusNetworkNameDeleted, true},
		{"another error", errors.New("other"), statusInternalError, true},
	} {
		for _, err := range []error{c.err, fmt.Errorf("wrapped: %w", c.err)} {
			s, reply, _, _ := errs.Map(err, &core.Op{}, 0)
			if reply != c.reply || (reply && s != c.status) {
				t.Errorf("%s, %v, is answered status %#x, reply %t; want %#x, reply %t", c.name, err, uint32(s), reply, uint32(c.status), c.reply)
			}
		}
	}
}

// The commands that set a connection, a session or a tree up are answered once, however long they
// take (RFC 22 §16.5). Catches one whose client is sent an interim it does not
// expect.
func TestASetupIsAnsweredOnce(t *testing.T) {
	ops := Table(&Handlers{}).Ops
	for name, code := range map[string]uint32{
		"a NEGOTIATE":       0,
		"an SMB1 NEGOTIATE": protocol.OpMultiProtocol,
		"a SESSION_SETUP":   1,
		"a TREE_CONNECT":    3,
	} {
		if !ops[code].Unannounced {
			t.Errorf("%s that lasts is sent an interim", name)
		}
	}
}

// A failure is passed on to the related requests after it from a command that makes what
// they inherit, and from no other (RFC 22 §16.5). Catches a failed QUERY_INFO that
// cancels the CLOSE after it, and a failed CREATE whose chain runs on with no file.
func TestTheCommandsWhoseFailureTheirChainShares(t *testing.T) {
	var got []uint32
	for code, op := range Table(&Handlers{}).Ops {
		if op.FailsRelated {
			got = append(got, code)
		}
	}
	slices.Sort(got)
	if want := []uint32{wire.CommandSessionSetup, wire.CommandTreeConnect, wire.CommandCreate}; !slices.Equal(got, want) {
		t.Errorf("the failures of commands %d are passed on, want those of %d", got, want)
	}
}
