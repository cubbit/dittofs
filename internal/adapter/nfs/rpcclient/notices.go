package rpcclient

import (
	"context"
	"net/netip"
	"sync"
	"time"
)

const (
	noticeWorkers = 4                // sends the notice table makes at once
	noticeRound   = 10 * time.Second // a pending notice is sent again this often
	noticeFor     = 15 * time.Minute // a notice unanswered this long after its report is dropped
)

// Ticker is the notice table's clock: how far it has run, and a channel
// closed once it has run d further. The host's clock in production, a test's
// own.
type Ticker interface {
	Elapsed() time.Duration
	After(d time.Duration) <-chan struct{}
}

// Notices is the notice table: the SM_NOTIFY each host is owed, one per host
// and address it is sent from, sent by a fixed set of workers of its own, so
// a silent host never holds a worker a *_RES needs and no pending notice has
// a goroutine of its own (RFC 24 section 6.1). A notice is sent at once, and
// again every 10 s on the table's clock until the host's NSM service
// answers; it is dropped and counted 15 minutes after the report that made
// it. Each send, its GETPORT included, runs under one 2 s deadline, and the
// port the first GETPORT names is kept for the notice's resends.
//
// ponytail: 4 workers, so a round's first sends take up to a 2 s bound per 4
// silent hosts, about 20 s behind 40 silent ones, inside the 90 s grace a
// told host reclaims in. Send without waiting for the reply, over one socket
// whose replies are matched by xid, when silent hosts make a round approach
// the grace.
//
// ponytail: a host silent for 15 minutes is never told. Hand the notice to
// the node's retrier if a host is seen coming back later than that.
//
// ponytail: the workers and the round's timer start on demand and end once
// the table is empty, since core gives a protocol no hook at Stop, so a
// notice pending at an adapter's Stop is sent until answered or 15 minutes
// pass, not dropped at the Stop. Drop and count them at Stop when core has
// that hook.
type Notices struct {
	dial  DialFunc
	clock Ticker

	mu      sync.Mutex
	m       map[noticeKey]*notice
	first   []*notice // never sent under their state, sent ahead of resends
	resend  []*notice
	workers int
	ticking bool
	dropped uint64
}

// noticeKey is the host a notice goes to and the address it leaves from.
type noticeKey struct{ from, host netip.Addr }

// notice is one host's pending SM_NOTIFY.
type notice struct {
	key  noticeKey
	args []byte        // its encoded stat_chge
	gen  uint64        // raised by each report that replaces args
	at   time.Duration // the table's clock at the report that made args
	port uint16        // the NSM port GETPORT named, 0 until it answers
	busy bool          // handed to a worker and not yet ended
}

// NewNotices is an empty notice table sending through dial, nil for a
// net.Dialer, on clock.
func NewNotices(dial DialFunc, clock Ticker) *Notices {
	return &Notices{dial: dial, clock: clock, m: map[noticeKey]*notice{}}
}

// Report owes host the SM_NOTIFY args, its encoded stat_chge, from from, and
// returns at once: the notice goes to the workers ahead of every resend. A
// notice already pending for host from from takes args in place of its own,
// and its 15 minutes run again from now, since the host has not been told
// these; a send of the old args still in flight leaves the notice pending
// when it ends.
func (n *Notices) Report(from, host netip.Addr, args []byte) {
	n.mu.Lock()
	defer n.mu.Unlock()
	k := noticeKey{from, host}
	no := n.m[k]
	if no == nil {
		no = &notice{key: k}
		n.m[k] = no
	}
	no.args, no.gen, no.at = args, no.gen+1, n.clock.Elapsed()
	if !no.busy {
		no.busy = true
		n.first = append(n.first, no)
		n.startWorker()
	}
	if !n.ticking {
		n.ticking = true
		// Armed here, not in the goroutine, so the first round falls 10 s
		// after this report however late the goroutine starts.
		go n.tick(n.clock.After(noticeRound))
	}
}

// tick starts a round when next closes, and every 10 s on the clock after
// it, while a notice is pending.
func (n *Notices) tick(next <-chan struct{}) {
	for {
		<-next
		n.mu.Lock()
		n.round()
		if len(n.m) == 0 {
			n.ticking = false
			n.mu.Unlock()
			return
		}
		n.mu.Unlock()
		next = n.clock.After(noticeRound)
	}
}

// round drops and counts each notice 15 minutes past its report, and hands
// every other one with no send in flight to the workers, under n.mu. One
// whose last send has not ended is passed over, so a silent host has at most
// one send in flight.
func (n *Notices) round() {
	now := n.clock.Elapsed()
	for k, no := range n.m {
		switch {
		case now-no.at >= noticeFor:
			delete(n.m, k)
			n.dropped++
		case !no.busy:
			no.busy = true
			n.resend = append(n.resend, no)
			n.startWorker()
		}
	}
}

// startWorker starts a worker while fewer than 4 run, under n.mu.
func (n *Notices) startWorker() {
	if n.workers < noticeWorkers {
		n.workers++
		go n.work()
	}
}

// work sends the notices handed to the workers, first sends ahead of
// resends, until none is left.
func (n *Notices) work() {
	for {
		n.mu.Lock()
		var no *notice
		switch {
		case len(n.first) > 0:
			no, n.first[0], n.first = n.first[0], nil, n.first[1:]
		case len(n.resend) > 0:
			no, n.resend[0], n.resend = n.resend[0], nil, n.resend[1:]
		default:
			n.workers--
			n.mu.Unlock()
			return
		}
		args, gen, port := no.args, no.gen, no.port
		n.mu.Unlock()

		port, err := Notify(context.Background(), n.dial, no.key.from, no.key.host, port, args)

		n.mu.Lock()
		no.busy = false
		if port != 0 {
			no.port = port
		}
		if n.m[no.key] == no {
			switch {
			case no.gen != gen:
				// A report replaced the args while they were in flight: the
				// host has yet to be told the new ones.
				no.busy = true
				n.first = append(n.first, no)
			case err == nil:
				delete(n.m, no.key)
			}
		}
		n.mu.Unlock()
	}
}
