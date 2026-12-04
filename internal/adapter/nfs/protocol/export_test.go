package protocol

// pauseAfterWindow makes every check on t's contexts call f once the window
// has taken its number and before the table's lists move, so a test holds a
// call there while another runs.
func (t *gssTable) pauseAfterWindow(f func(*gssContext)) { t.afterWindow = f }

// onEvict makes every eviction from o call f with the key it dropped and why.
func (o *Owners) onEvict(f func(OwnerKey, eviction)) { o.evicted = f }

// onWait makes every Last on o call f with its key as it starts waiting for
// the key's turn.
func (o *Owners) onWait(f func(OwnerKey)) { o.waiting = f }

// callArgs is the message of the call on slot idx as the channel holds it:
// the bytes it last handed a connection's writer.
func (b *BackChannel) callArgs(idx int) []byte {
	return b.tab[idx].call.args
}

// pauseAfterFreeLen makes every takeLocked on b call f between its read of
// the free slots' count and its receive, with the channel's mutex held.
func (b *BackChannel) pauseAfterFreeLen(f func()) {
	b.mu.Lock()

	defer b.mu.Unlock()

	b.afterFreeLen = f
}

// pauseBeforeWait makes every Send of b that waits for a slot call f once it
// has registered to wait, before it receives from the free slots. Set before
// the Send starts.
func (b *BackChannel) pauseBeforeWait(f func()) {
	b.beforeWait = f
}

// waiting reports whether a Send of b has registered to wait for a slot.
func (b *BackChannel) waiting() bool {
	b.mu.Lock()

	defer b.mu.Unlock()

	return b.wake != nil
}
