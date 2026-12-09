package api

import (
	"fmt"
	"runtime/debug"
	"sync"
	"time"

	"github.com/cubbit/dittofs/pkg/node/apiv1"
)

// maxCalls is how many API calls a node runs at once.
const maxCalls = 64

// callBound is how long a call may run before it is answered 503. It is
// under the API listener's write timeout, so that answer is written before
// the connection's write deadline passes; a call that takes longer than the
// write timeout had its connection closed with no answer.
const callBound = 8 * time.Second

var (
	// errUnanswered is a call that outlasted callBound, most often on a
	// metadata store that does not answer.
	errUnanswered = &refusal{code: apiv1.CodeUnavailable, detail: "the node did not answer the call within " + callBound.String() + "; a write it carried may still commit"}
	errStarting   = &refusal{code: apiv1.CodeStarting, detail: "the node is starting"}
	// errStartFailed carries no wait: a start that failed does not start
	// again, so a retry is answered the same way until the node is restarted.
	errStartFailed = &refusal{code: apiv1.CodeUnavailable, detail: "the node's start failed; it serves no call until it is restarted", wait: -1}
	errBusy        = &refusal{code: apiv1.CodeUnavailable, detail: "the node runs as many API calls as it may"}
	errStopping    = &refusal{code: apiv1.CodeUnavailable, detail: "the node is stopping"}
)

// accept admits a call on rt while the server takes calls and returns what
// marks it answered, which Close waits for. Once Close ran, a call on a row
// that answers before ready is still admitted, untracked, so the health and
// version rows answer a stopping node, and a failed start's, until Stop
// closes the listeners; every other call is refused, as a failed start's
// calls are refused before it.
func (s *Server) accept(rt *route) (done func(), err error) {
	s.closing.RLock()
	defer s.closing.RUnlock()
	switch {
	case !s.closed:
		s.running.Add(1)
		return s.running.Done, nil
	case rt != nil && rt.beforeReady:
		return func() {}, nil
	case s.d.Served != nil && !s.d.Served():
		return nil, errStartFailed
	}
	return nil, errStopping
}

// enter admits a call on rt into one of the 64 slots and returns what gives it back once.
//
// ponytail: one node-wide bound of 64 calls, with no per-account share, so
// one account's script can hold every slot. Upgrade to a per-account share of
// the 64 when another account is refused while one account's script runs.
//
// decision: a call is refused only on a row that does not answer before
// ready, and only while the node is starting or has never been ready since it
// started: a failed start leaves the store open but nothing that applies a
// record. Draining, and not_ready after ready, do not refuse here. A draining
// node's calls run to their answer until its stop reaches the API, where
// accept refuses new ones, and a node not ready after it was ready answers each call by what failed, a store
// unreachable among them. Overturned if a call answered on a node not ready
// can do harm a refusal would have prevented.
func (s *Server) enter(rt *route) (release func(), err error) {
	if rt == nil || !rt.beforeReady {
		admit := s.d.Admit
		if admit == nil {
			admit = s.d.Ready
		}
		if admit() == "starting" {
			return nil, errStarting
		}
		if s.d.Served != nil && !s.d.Served() {
			return nil, errStartFailed
		}
	}
	select {
	case s.calls <- struct{}{}:
		return sync.OnceFunc(func() { <-s.calls }), nil
	default:
		return nil, errBusy
	}
}

// bounded answers f's answer, or errUnanswered once callBound has passed
// with f still running. It then drops f's answer and calls late once f
// returns; left reports that, so the caller gives back nothing late does.
// The request's context ends once its handler returns, which is what then
// reaches a store call of f's that honours it. A panic of f is the caller's,
// with f's stack in it, when f answered in time, and is logged otherwise.
//
// decision: a call past its bound is answered and left running, never
// killed. A store call that honours its context returns at once; one that
// does not, a read of the embedded store held by its disk, runs until the
// store lets it go, and late keeps the call's slot and the server's Close
// until then. So a store that never answers leaks at most maxCalls calls,
// the next refused 503 as busy, and holds Close as a call with no bound did.
// Overturned if a call past its bound must not hold a stop: give Close a
// deadline of its own then.
//
// decision: a write past its bound is answered 503 retryable though its
// commit may still land, as a write whose answer was lost on the wire may
// have. The retry is safe by what the write carried: its Idempotency-Key
// answers the recorded answer when the first commit landed, and its If-Match
// or If-None-Match is refused 412. A call that takes neither, a sign-in or a
// credential's, is a new call when retried, as it is after any lost answer.
// Overturned if a write is ever admitted with neither a key nor a
// precondition and is not safe to repeat.
//
// ponytail: each call arms a wait of callBound that nothing stops when the
// call answers first, so a node holds one pending wait per call of the last
// 8 s. Take a stoppable wait from the clock once those show in a heap
// profile.
func (s *Server) bounded(late func(), f func() (answer, error)) (a answer, left bool, err error) {
	type result struct {
		a        answer
		err      error
		panicked any
	}
	out, gone := make(chan result), make(chan struct{})
	bound := s.bound()
	go func() {
		var r result
		defer func() {
			// The panic handed on carries this goroutine's stack, since it
			// is raised again from the caller's, whose stack is not this one.
			if p := recover(); p != nil {
				r.panicked = fmt.Errorf("%v\n%s", p, debug.Stack())
			}
			select {
			case out <- r:
			case <-gone:
				if r.panicked != nil {
					s.d.Logger.Error("node api: a call past its bound panicked", "panic", r.panicked)
				}
				late()
			}
		}()
		r.a, r.err = f()
	}()
	select {
	case r := <-out:
		if r.panicked != nil {
			panic(r.panicked)
		}
		return r.a, false, r.err
	case <-bound:
		close(gone)
		return answer{}, true, errUnanswered
	}
}

// bound is a channel closed once callBound has passed from now.
func (s *Server) bound() <-chan struct{} {
	if s.d.Bound != nil {
		return s.d.Bound(callBound)
	}
	ch := make(chan struct{})
	time.AfterFunc(callBound, func() { close(ch) })
	return ch
}
