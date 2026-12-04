package protocol

// slotsPerWait is how many fore-channel slots each wait behind a clone takes
// a place of: a quarter of the slots wait at once (RFC 21 section 9.3).
const slotsPerWait = 4

// waitPlaces is how many calls of a session of slots fore-channel slots may
// wait behind a clone at once: the larger of 1 and a quarter of the slots,
// rounded down.
func waitPlaces(slots uint32) uint32 {
	return max(1, slots/slotsPerWait)
}

// AdmitWait admits one call's wait behind a clone into the session's places:
// the larger of 1 and a quarter of its fore-channel slots. ok false past them;
// release gives the place back and is called once. It is a wait gate.
//
// decision: only a call that waits takes a place, since the service asks the
// gate as the wait begins, so a write to a file no clone holds never takes a
// place from one that waits. A wait refused here is answered at once
// (NFS4ERR_DELAY), so the session's other slots keep moving. A release of a
// running clone's destination (a REMOVE or a last CLOSE) takes no place: the
// service defers it rather than hold the call. A session ended while calls
// wait keeps their places until they return: DESTROY_SESSION ends no call in
// flight, and no new call can name the ended session. Withdraw the release
// rule if the service ever holds a release in the call.
func (s *Session) AdmitWait() (release func(), ok bool) {
	places := waitPlaces(s.Fore.Slots)
	for {
		n := s.waiting.Load()
		if n >= places {
			return nil, false
		}
		if s.waiting.CompareAndSwap(n, n+1) {
			return s.releaseWait, true
		}
	}
}

// releaseWait gives back the place AdmitWait took.
func (s *Session) releaseWait() { s.waiting.Add(^uint32(0)) }
