package protocol

import (
	"sync"
	"sync/atomic"
	"testing"
)

// A session's places for waits behind a clone are the larger of 1 and a
// quarter of its fore-channel slots, rounded down, written from RFC 21 section
// 9.3 rather than from waitPlaces: past them AdmitWait refuses, and a place
// given back is taken again. 2 slots give 1, not 0, and 5 give 1, not 2.
func TestAdmitWaitAdmitsAQuarterOfTheSlots(t *testing.T) {
	for _, c := range []struct{ slots, places uint32 }{
		{1, 1}, {2, 1}, {3, 1}, {4, 1}, {5, 1}, {16, 4}, {64, 16},
	} {
		s := &Session{Fore: Channel{Slots: c.slots}}

		var releases []func()

		for i := range c.places {
			release, ok := s.AdmitWait()
			if !ok {
				t.Fatalf("%d slots: wait %d refused, want %d places", c.slots, i+1, c.places)
			}

			releases = append(releases, release)
		}

		if _, ok := s.AdmitWait(); ok {
			t.Fatalf("%d slots: wait %d admitted, want %d places", c.slots, c.places+1, c.places)
		}

		releases[0]()

		if _, ok := s.AdmitWait(); !ok {
			t.Errorf("%d slots: a wait after a place was given back refused, want it admitted", c.slots)
		}

		if _, ok := s.AdmitWait(); ok {
			t.Errorf("%d slots: a second wait after one place was given back admitted, want refused", c.slots)
		}
	}
}

// waitWriters is how many goroutines take and give back places at once: one
// per slot of a session of 64 slots, each waiting behind a clone.
const waitWriters = 64

// waitRounds is how many places each writer takes and gives back.
const waitRounds = 200

// 64 goroutines taking and giving back places on one session, each through
// the registry lookup the NFS adapter's gate makes as a wait begins, never
// hold more places than the session has, and leave none taken. Run with -race,
// and with -mutexprofile and -blockprofile for the registry's lock.
func TestAdmitWaitUnderManyWriters(t *testing.T) {
	s := newSlottedWith(t, waitWriters)
	places := waitPlaces(s.sess.Fore.Slots)

	var (
		in, most atomic.Uint32
		wg       sync.WaitGroup
	)

	for range waitWriters {
		wg.Go(func() {
			for range waitRounds {
				sess := s.reg.ByRef(s.sess.Client, s.sess.Ref)

				release, ok := sess.AdmitWait()
				if !ok {
					continue
				}

				n := in.Add(1)
				for m := most.Load(); n > m && !most.CompareAndSwap(m, n); m = most.Load() {
				}

				in.Add(^uint32(0))
				release()
			}
		})
	}

	wg.Wait()

	if most.Load() > places {
		t.Errorf("%d waits held places at once, want at most %d", most.Load(), places)
	}

	if got := s.sess.waiting.Load(); got != 0 {
		t.Errorf("%d places taken once every wait gave its place back, want 0", got)
	}
}
