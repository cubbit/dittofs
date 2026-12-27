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
	statusInsufficientResources core.Status = 0xC000009A
	statusNotSupported          core.Status = 0xC00000BB
	statusInternalError         core.Status = 0xC00000E5
	statusCancelled             core.Status = 0xC0000120
	statusSessionDeleted        core.Status = 0xC0000203
)

// Table's errors answer core's refusals as SMB does: a malformed message
// STATUS_INVALID_PARAMETER, a command the table lacks, or sent before the
// connection has a dialect, STATUS_NOT_SUPPORTED, one that needs a session and
// has none STATUS_USER_SESSION_DELETED, a request cancelled STATUS_CANCELLED,
// one the node or its connection has no room to hold
// STATUS_INSUFFICIENT_RESOURCES, a second NEGOTIATE, a VALIDATE_NEGOTIATE_INFO
// that closed its connection and a drain's refusal nothing, and any other error
// STATUS_INTERNAL_ERROR, each also when wrapped.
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
		{"a command before NEGOTIATE", core.ErrVersion, statusNotSupported, true},
		{"a command with no session", core.ErrNoSession, statusSessionDeleted, true},
		{"a request its client cancelled", core.ErrCancelled, statusCancelled, true},
		{"one more to wait than may", core.ErrTooManyPending, statusInsufficientResources, true},
		{"a node pool that is spent", &vfs.Delay{Cause: vfs.DelayResources}, statusInsufficientResources, true},
		{"a request a drain refuses", core.ErrDraining, 0, false},
		{"one whose share moved", core.ErrMoved, 0, false},
		{"a VALIDATE_NEGOTIATE_INFO refused", ioctl.ErrValidate, 0, false},
		{"a second NEGOTIATE", protocol.ErrNegotiated, 0, false},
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
