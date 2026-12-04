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
