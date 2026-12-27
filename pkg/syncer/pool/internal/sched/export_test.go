package sched

// Waiters is the half's waiter count, queued entries and joined callers, and
// FlowWaiters f's, for the model's comparison; 0 for a flow not open.
func (s *Sched) Waiters() int { return s.waiters }

func (s *Sched) FlowWaiters(f FlowKey) int {
	if fl, ok := s.flows[f]; ok {
		return fl.waiters
	}

	return 0
}
