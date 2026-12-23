package sched

// Parked reports whether f's queue of class c is parked in debt: in its
// wheel until a later round, waiting out what its overrun owes, so it is not
// work waiting and holds no other flow on its store at its cap.
//
// decision: only tests call it: pool's, to tell a dispatch past a flow's cap
// that the cap forbids from one beside a flow parked in debt, and this
// package's own; pool itself never asks. It reads the store's round as last
// settled, exact after any dispatch from the store. Drop it if those tests
// read the state another way.
func (s *Sched) Parked(f FlowKey, c Class) bool {
	fl, ok := s.flows[f]
	return ok && s.parked(&fl.fc[c])
}
