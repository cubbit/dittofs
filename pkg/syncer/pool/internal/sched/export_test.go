package sched

// Quantum is class c's quantum as the scheduler computes it, for the model's checks.
func (s *Sched) Quantum(c Class) int64 { return s.cls[c].quantum() }
