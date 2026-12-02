package rpcclient

import (
	"net/netip"
	"time"
)

// DialDefault is DialClient's nil, the dialer New and Notify fall back to.
var DialDefault = dialDefault

// SetBound sets c's bound on each connection's dial and reply wait, so a test
// can hold calls at a host past the 2 s a production client gives them.
func SetBound(c *Client, d time.Duration) { c.bound = d }

// Records sweeps c's records on its clock now and counts them: the back-off
// records and the proven ones.
func Records(c *Client) (backoff, proven int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.swept = time.Time{}
	c.sweep(c.clock.Now())
	return len(c.backoff), len(c.proven)
}

// InFlight is how many calls hold host's connection now.
func InFlight(c *Client, host netip.Addr) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	if hc := c.hosts[host]; hc != nil {
		return hc.refs
	}
	return 0
}

// Dropped is how many results q has dropped.
func Dropped(q *Queue) uint64 {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.dropped
}
