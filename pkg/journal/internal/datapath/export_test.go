package datapath

import "github.com/cubbit/dittofs/pkg/journal/internal/core"

// SetHoldBetween installs a hook c's Hold runs between one hold record's
// append and its mark's raise, still under the file's append domain — a
// test can run the re-test another cut's unhold takes from inside it, the
// exact shape a racing one takes after its own unlock. Nil removes it.
func (c *Core) SetHoldBetween(f func(core.FileID)) {
	c.holdBetween = f
}

// SetReconcilePause installs a hook c's Reconciled runs between its steps'
// commit and the settle's gate, with the state's mutex held by nobody —
// a test can append to the debt from inside it, the shape a concurrent
// DropOlder takes behind a run's snapshot. Nil removes it.
func (c *Core) SetReconcilePause(f func()) {
	c.reconcile.mu.Lock()
	defer c.reconcile.mu.Unlock()
	c.reconcile.pause = f
}

// SetSettlingPause installs a hook c's settle runs inside its window,
// after the gate's read and before the settling record's append, with the
// state's mutex held by nobody — a test can note a drop from inside it, the
// shape a concurrent DropOlder takes while the record syncs. Nil removes it.
func (c *Core) SetSettlingPause(f func()) {
	c.reconcile.mu.Lock()
	defer c.reconcile.mu.Unlock()
	c.reconcile.settling = f
}
