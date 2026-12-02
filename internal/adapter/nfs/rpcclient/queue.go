package rpcclient

import (
	"context"
	"net/netip"
	"sync"
)

// queueWorkers is how many sends a Queue makes at once.
const queueWorkers = 4

// Queue is the outbound queue of the results NLM's asynchronous procedures
// send a host, each a *_RES call: a record per result, sent through its
// Client by a fixed set of workers, so no pending result has a goroutine of
// its own (RFC 24 section 6.1). A host has at most one result queued or in
// flight.
//
// ponytail: 4 workers over one queue whose length the adapter sets, 256, with
// no setting for either; a silent host holds a worker for up to a Client's 8
// s, its two connections' dial and reply wait. Raise both by setting if drops
// are counted under load. The workers start on demand and end once the queue
// is empty, since core gives a protocol no hook at Stop: a send in flight at
// an adapter's Stop runs out its bounds. End them at Stop when core has that
// hook.
type Queue struct {
	c    *Client
	size int

	mu      sync.Mutex
	pending []queued
	hosts   map[netip.Addr]struct{} // a result queued or in flight
	workers int
	dropped uint64
}

// queued is one *_RES call waiting for a worker.
type queued struct {
	from, host       netip.Addr
	prog, vers, proc uint32
	args             []byte
}

// NewQueue is a Queue of at most size results sending through c.
func NewQueue(c *Client, size int) *Queue {
	return &Queue{c: c, size: size, hosts: map[netip.Addr]struct{}{}}
}

// Send queues the call of prog, vers and proc with args, its XDR arguments,
// to host's service from from, and returns at once; a worker makes it
// through the Client's Call, bounded as every Call is. A worker is started
// only while fewer than 4 run, and returns once the queue is empty.
//
// decision: a result is dropped and counted when its host already has one
// queued or in flight, when the queue is full, or when its call fails; the
// host's own timer resends its *_MSG, whose next result is sent then, so a
// host's results are never capped by more than the one it waits for and a
// silent or forged host holds at most one place and one worker. Overturned if
// a host is seen waiting out its timer on results dropped behind a full
// queue, then by a larger queue.
func (q *Queue) Send(from, host netip.Addr, prog, vers, proc uint32, args []byte) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if _, ok := q.hosts[host]; ok || len(q.pending) >= q.size {
		q.dropped++
		return
	}
	q.hosts[host] = struct{}{}
	q.pending = append(q.pending, queued{from: from, host: host, prog: prog, vers: vers, proc: proc, args: args})
	if q.workers < queueWorkers {
		q.workers++
		go q.work()
	}
}

// work sends the queued results, oldest first, until none is left.
func (q *Queue) work() {
	for {
		q.mu.Lock()
		if len(q.pending) == 0 {
			q.workers--
			q.mu.Unlock()
			return
		}
		r := q.pending[0]
		q.pending[0] = queued{}
		q.pending = q.pending[1:]
		q.mu.Unlock()

		_, err := q.c.Call(context.Background(), r.from, r.host, r.prog, r.vers, r.proc, r.args)

		q.mu.Lock()
		delete(q.hosts, r.host)
		if err != nil {
			q.dropped++
		}
		q.mu.Unlock()
	}
}
