package datapath

// SetReconcilePause installs a hook c's Reconciled runs between its steps'
// commit and the settle's gate, with the state's mutex held by nobody —
// a test can append to the debt from inside it, the shape a concurrent
// DropOlder takes behind a run's snapshot. Nil removes it.
func (c *Core) SetReconcilePause(f func()) {
	c.reconcile.mu.Lock()
	defer c.reconcile.mu.Unlock()
	c.reconcile.pause = f
}
