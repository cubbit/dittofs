package codec

// allocRecord is a decoder's allocator that records each size it is asked
// for, so a test asserts a bound held before anything was allocated.
type allocRecord struct{ sizes []int }

func (a *allocRecord) alloc(n int) []byte {
	a.sizes = append(a.sizes, n)
	return make([]byte, n)
}

// makeBuf is an allocator that records nothing.
func makeBuf(n int) []byte { return make([]byte, n) }

// buffers is the count of chunk buffers p's Attempts hold now.
func (p *Put) buffers() int { return int(p.bufs.Load()) }

// onPlanning sets f to run as each of p's plans starts, holding the slot.
func (p *Put) onPlanning(f func()) { p.planning = f }

// onWaiting sets f to run as each of p's Attempts starts to wait for the slot.
func (p *Put) onWaiting(f func()) { p.waiting = f }
