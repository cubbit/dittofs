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

// NoticesDropped is how many notices n has dropped.
func NoticesDropped(n *Notices) uint64 {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.dropped
}

// NoticesPending is how many notices n holds.
func NoticesPending(n *Notices) int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return len(n.m)
}

// NoticeIdle reports whether n holds a notice for host from from with no
// send of it handed to a worker or in flight.
func NoticeIdle(n *Notices, from, host netip.Addr) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	no := n.m[noticeKey{from, host}]
	return no != nil && !no.busy
}
