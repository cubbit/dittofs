package workqueue

import "time"

// Start begins dispatch.
func (s *Scheduler) Start() {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.started = true
	s.wakeUp()
}

// wakeUp asks the dispatcher for a pass. It never blocks: the slot holds one
// request, and a pass serves every post made before it. It is called under the
// lock, so a pass, which empties the slot as it takes the lock, leaves no
// request it has already served.
func (s *Scheduler) wakeUp() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// dispatch is the instance's one dispatcher. Each pass dispatches every entry
// due, then it waits for a wake, for the earliest entry not yet due, or for
// Stop.
func (s *Scheduler) dispatch() {
	defer close(s.exited)

	for {
		wait, end, ok := s.pass()
		if !ok {
			return
		}

		var timer <-chan struct{}
		if wait > 0 {
			// ponytail: Clock.After has no stop, so a wait a later pass
			// supersedes stays armed until its time passes, one per pass at
			// most. Upgrade to a clock with a stoppable timer if a profile
			// shows them.
			timer = s.clk.After(wait)
		}

		if end != nil {
			end()
		}

		select {
		case <-s.wake:
		case <-timer:
		case <-s.quit:
			return
		}
	}
}

// pass dispatches every entry due, in batches of one tenant, and returns how
// long until the earliest entry not yet due, 0 for none. It reports false once
// Stop has run.
func (s *Scheduler) pass() (wait time.Duration, end func(), ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.stopped {
		return 0, nil, false
	}

	select {
	case <-s.wake:
	default:
	}

	if s.onPass != nil {
		end = s.onPass()
	}

	if !s.started {
		return 0, end, true
	}

	now := s.clk.Elapsed()

	for _, so := range s.sources {
		for _, t := range so.tenants {
			for batch := t.take(now, so.limits.Batch); len(batch) > 0; batch = t.take(
				now,
				so.limits.Batch,
			) {
				s.launch(so, t, batch)
			}

			if len(t.due) > 0 && (wait == 0 || t.due[0].due-now < wait) {
				wait = t.due[0].due - now
			}
		}
	}

	return wait, end, true
}
