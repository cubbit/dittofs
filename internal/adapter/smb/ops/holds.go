package ops

import (
	"errors"
	"time"

	"github.com/cubbit/dittofs/pkg/adapter/settings"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// breakDeadline is how long the holder of a lease or an oplock has to answer its
// break (RFC 22 §6.3). A request refused for a grace or a freeze is held that much
// past its end, since its re-run may meet a break.
const breakDeadline = 35 * time.Second

// holds is when a request the service refused for a cause that passes stops being
// held, and is answered its row's status (RFC 22 §16.5). start is the request's
// arrival. live is the adapter's settings now, so a change reaches a request held
// already, at its next re-run.
type holds struct{ live func() settings.SMB }

// recall is for a break, a recall or a clone in the way.
func (h holds) recall(_ error, start time.Time) time.Time {
	return start.Add(h.live().RecallTimeout)
}

// pending is for a cause that names no end.
func (h holds) pending(_ error, start time.Time) time.Time {
	return start.Add(h.live().PendingTimeout)
}

// frozen is for a share frozen for a move, whose delay says when that ends, or
// quiesced, whose doesn't.
//
// decision: the cap is pending_timeout, not migration.freeze_timeout plus the
// break's deadline: the adapter is not told that setting, and the control plane
// keeps pending_timeout above that sum, so a freeze's own end is always the
// earlier. The cap ends the wait of a request that meets one freeze after another.
// Overturned if the adapter is handed the migration's settings.
func (h holds) frozen(err error, start time.Time) time.Time {
	end := h.pending(err, start)
	var d *vfs.Delay
	if errors.As(err, &d) && !d.Until.IsZero() {
		if at := d.Until.Add(breakDeadline); at.Before(end) {
			return at
		}
	}
	return end
}

// grace is for a shard in its grace, which only ends early.
func (h holds) grace(err error, start time.Time) time.Time {
	var g *vfs.Grace
	if errors.As(err, &g) {
		return g.Until.Add(breakDeadline)
	}
	return h.pending(err, start)
}
