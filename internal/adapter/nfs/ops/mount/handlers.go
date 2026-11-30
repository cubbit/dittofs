package mount

import (
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/cubbit/dittofs/pkg/vfs"
)

// Handlers is what MOUNT's handlers share: the service MNT and EXPORT call,
// and where and when EXPORT logs a list it cut. It is used by pointer.
type Handlers struct {
	VFS vfs.Service
	Log *slog.Logger     // nil: discards
	Now func() time.Time // the clock the cut's log line is limited by; nil: the host's

	cutAt atomic.Int64 // the time in Unix nanoseconds before which a cut is not logged again
}
