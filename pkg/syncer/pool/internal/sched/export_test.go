package sched

// Waiters is the half's waiter count, its queued entries not converted, and
// FlowWaiters f's, for the model's comparison; 0 for a flow not open.
func (s *Sched) Waiters() int { return s.waiters }

// JoinsPerQueue is the join cap in queue lengths, for the model's.
const JoinsPerQueue = joinsPerQueue

func (s *Sched) FlowWaiters(f FlowKey) int {
	if fl, ok := s.flows[f]; ok {
		return fl.waiters
	}

	return 0
}
