package ops

import (
	"errors"
	"fmt"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/ops/ioctl"
	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// The statuses, written from MS-ERREF 2.3, not from wire.
const (
	statusInvalidParameter      core.Status = 0xC000000D
	statusAccessDenied          core.Status = 0xC0000022
	statusInsufficientResources core.Status = 0xC000009A
	statusNotSupported          core.Status = 0xC00000BB
	statusNetworkNameDeleted    core.Status = 0xC00000C9
	statusBadNetworkName        core.Status = 0xC00000CC
	statusInternalError         core.Status = 0xC00000E5
	statusUserSessionDeleted    core.Status = 0xC0000203
)

// Table's errors answer core's refusals as SMB does: a malformed message
// STATUS_INVALID_PARAMETER, a command the table lacks, or sent before the
// connection has a dialect, STATUS_NOT_SUPPORTED, one that needs a session and
// has none STATUS_USER_SESSION_DELETED, a CANCEL, a second NEGOTIATE and a
// VALIDATE_NEGOTIATE_INFO that closed its connection nothing, and any other
// error STATUS_INTERNAL_ERROR, each also when wrapped.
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
		{"a command before a dialect is chosen", core.ErrVersion, statusNotSupported, true},
		{"a CANCEL", protocol.ErrCancel, 0, false},
		{"a VALIDATE_NEGOTIATE_INFO refused", ioctl.ErrValidate, 0, false},
		{"a second NEGOTIATE", protocol.ErrNegotiated, 0, false},
		{"a request with no session", core.ErrNoSession, statusUserSessionDeleted, true},
		{"a request with no tree", core.ErrNoTree, statusNetworkNameDeleted, true},
		{"a missing file", vfs.ErrNotFound, statusInternalError, true}, // a missing share's status is TREE_CONNECT's alone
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
