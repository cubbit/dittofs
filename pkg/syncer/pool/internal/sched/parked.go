package sched

// Parked reports whether f's queue of class c is parked in debt: in its
// wheel until a later round, waiting out what its overrun owes, so it is not
// work waiting and holds no other flow on its store at its cap.
//
// decision: only pool's tests call it, to tell a dispatch past a flow's cap
// that the cap forbids from one beside a flow parked in debt; pool itself
// never asks. Drop it if those tests read the state another way.
func (s *Sched) Parked(f FlowKey, c Class) bool {
	fl, ok := s.flows[f]

	return ok && s.parked(&fl.fc[c])
}
