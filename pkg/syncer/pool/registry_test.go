package pool_test

import (
	"errors"
	"fmt"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/syncer"
)

// The registry makes no Store call, so its tests register a nil Store; the
// opener's rows repeat them over a real one.
var bothProbes = syncer.Probes{PutProbe: true, GetProbe: true}

func register(t *testing.T, s syncer.Syncer, name string) syncer.StoreID {
	t.Helper()
	id, err := s.Register(name, nil, syncer.ProbeKey{}, bothProbes)
	if err != nil {
		t.Fatalf("Register(%q) = %v, want nil", name, err)
	}
	return id
}

func openFlow(t *testing.T, s syncer.Syncer, id syncer.StoreID) syncer.Flow {
	t.Helper()
	f, err := s.OpenFlow(id, false)
	if err != nil {
		t.Fatalf("OpenFlow(%d) = %v, want nil", id, err)
	}
	return f
}

// drain ranges over a stream and returns the first error it yields.
func drain(seq func(func(remote.Chunk, error) bool)) error {
	for _, err := range seq {
		if err != nil {
			return err
		}
	}
	return nil
}

func TestRegistryRefusesEachInvalidCall(t *testing.T) {
	prof.Watch(t, prof.Options{})
	cases := []struct {
		name string
		call func(t *testing.T) error
	}{
		{"OpenFlow on StoreID 0", func(t *testing.T) error {
			_, err := newSyncer(t).OpenFlow(0, false)
			return err
		}},
		{"OpenFlow on a StoreID never minted", func(t *testing.T) error {
			s := newSyncer(t)
			id := register(t, s, "a")
			_, err := s.OpenFlow(id+1, false)
			return err
		}},
		{"OpenFlow on an unregistered store", func(t *testing.T) error {
			s := newSyncer(t)
			id := register(t, s, "a")
			if err := s.Unregister(id); err != nil {
				t.Fatalf("Unregister(%d) = %v, want nil", id, err)
			}
			_, err := s.OpenFlow(id, true)
			return err
		}},
		{"OpenFlow after Close", func(t *testing.T) error {
			s := newSyncer(t)
			id := register(t, s, "a")
			closeSyncer(t, s)
			_, err := s.OpenFlow(id, false)
			return err
		}},
		{"Register after Close", func(t *testing.T) error {
			s := newSyncer(t)
			closeSyncer(t, s)
			_, err := s.Register("a", nil, syncer.ProbeKey{}, bothProbes)
			return err
		}},
		{"Unregister of a StoreID never minted", func(t *testing.T) error {
			return newSyncer(t).Unregister(7)
		}},
		{"Unregister twice", func(t *testing.T) error {
			s := newSyncer(t)
			id := register(t, s, "a")
			if err := s.Unregister(id); err != nil {
				t.Fatalf("first Unregister(%d) = %v, want nil", id, err)
			}
			return s.Unregister(id)
		}},
		{"Unregister with a flow open", func(t *testing.T) error {
			s := newSyncer(t)
			id := register(t, s, "a")
			closed := openFlow(t, s, id)
			openFlow(t, s, id)
			if err := closed.Close(); err != nil {
				t.Fatalf("Flow.Close = %v, want nil", err)
			}
			return s.Unregister(id)
		}},
		{"Unregister after Close", func(t *testing.T) error {
			s := newSyncer(t)
			id := register(t, s, "a")
			closeSyncer(t, s)
			return s.Unregister(id)
		}},
		{"Close twice", func(t *testing.T) error {
			s := newSyncer(t)
			closeSyncer(t, s)
			return s.Close()
		}},
		{"Flow.Close twice", func(t *testing.T) error {
			f := closedFlow(t)
			return f.Close()
		}},
		{"Flow.Close after Close", func(t *testing.T) error {
			s := newSyncer(t)
			f := openFlow(t, s, register(t, s, "a"))
			closeSyncer(t, s)
			return f.Close()
		}},
		{"Upload on a closed flow", func(t *testing.T) error {
			return closedFlow(t).Upload(t.Context(), remote.Name{}, 1, nil)
		}},
		{"Fetch on a closed flow", func(t *testing.T) error {
			return drain(closedFlow(t).Fetch(t.Context(), remote.Name{}, nil))
		}},
		{"Prefetch on a closed flow", func(t *testing.T) error {
			return drain(closedFlow(t).Prefetch(t.Context(), remote.Name{}, nil))
		}},
		{"Upload after Close", func(t *testing.T) error {
			s := newSyncer(t)
			f := openFlow(t, s, register(t, s, "a"))
			closeSyncer(t, s)
			return f.Upload(t.Context(), remote.Name{}, 1, nil)
		}},
		{"Fetch first ranged after Close", func(t *testing.T) error {
			s := newSyncer(t)
			seq := openFlow(t, s, register(t, s, "a")).Fetch(t.Context(), remote.Name{}, nil)
			closeSyncer(t, s)
			return drain(seq)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.call(t); !errors.Is(err, remote.ErrInvalid) {
				t.Errorf("%s = %v, want an error wrapping remote.ErrInvalid", tc.name, err)
			}
		})
	}
}

func closeSyncer(t *testing.T, s syncer.Syncer) {
	t.Helper()
	if err := s.Close(); err != nil {
		t.Fatalf("Close = %v, want nil", err)
	}
}

func closedFlow(t *testing.T) syncer.Flow {
	t.Helper()
	s := newSyncer(t)
	f := openFlow(t, s, register(t, s, "a"))
	if err := f.Close(); err != nil {
		t.Fatalf("first Flow.Close = %v, want nil", err)
	}
	return f
}

// An open flow's transfer calls are not refused as closed: the refusals above
// come from the closed flow or syncer, not from every call.
func TestRegistryLeavesAnOpenFlowsCallsUnrefused(t *testing.T) {
	prof.Watch(t, prof.Options{})
	s := newSyncer(t)
	f := openFlow(t, s, register(t, s, "a"))
	if err := f.Upload(t.Context(), remote.Name{}, 1, nil); errors.Is(err, remote.ErrInvalid) {
		t.Errorf("Upload on an open flow = %v, want no remote.ErrInvalid", err)
	}
	if err := drain(f.Fetch(t.Context(), remote.Name{}, nil)); errors.Is(err, remote.ErrInvalid) {
		t.Errorf("Fetch on an open flow = %v, want no remote.ErrInvalid", err)
	}
}

func TestUnregisterDropsTheStoreOnceItsFlowsAreClosed(t *testing.T) {
	prof.Watch(t, prof.Options{})
	s := newSyncer(t)
	gone, kept := register(t, s, "gone"), register(t, s, "kept")
	f := openFlow(t, s, gone)
	keptFlow := openFlow(t, s, kept)

	st := s.Stats()
	for _, h := range []syncer.Half{st.Upload, st.Fetch} {
		if len(h.Stores) != 2 || h.Stores[0].Store != gone || h.Stores[0].Name != "gone" || h.Stores[1].Store != kept {
			t.Fatalf("Stats().Stores before Unregister = %v, want gone (%d) then kept (%d)", storeIDs(h), gone, kept)
		}
		if len(h.Flows) != 2 || h.Flows[0] != (syncer.FlowStats{Flow: f.ID(), Store: gone}) {
			t.Fatalf("Stats().Flows before Unregister = %+v, want flow %d on store %d first", h.Flows, f.ID(), gone)
		}
	}

	if err := f.Close(); err != nil {
		t.Fatalf("Flow.Close = %v, want nil", err)
	}
	if err := s.Unregister(gone); err != nil {
		t.Fatalf("Unregister(%d) after its flow closed = %v, want nil", gone, err)
	}

	st = s.Stats()
	for _, h := range []syncer.Half{st.Upload, st.Fetch} {
		if len(h.Stores) != 1 || h.Stores[0].Store != kept {
			t.Errorf("Stats().Stores after Unregister(%d) = %v, want only store %d", gone, storeIDs(h), kept)
		}
		if len(h.Flows) != 1 || h.Flows[0] != (syncer.FlowStats{Flow: keptFlow.ID(), Store: kept}) {
			t.Errorf("Stats().Flows after Unregister(%d) = %+v, want only flow %d", gone, h.Flows, keptFlow.ID())
		}
	}
}

// storeIDs names each store a half lists by its id and name.
func storeIDs(h syncer.Half) []string {
	var out []string
	for _, st := range h.Stores {
		out = append(out, fmt.Sprintf("%d:%s", st.Store, st.Name))
	}
	return out
}

func TestIDsAreNeverZeroNorReused(t *testing.T) {
	prof.Watch(t, prof.Options{})
	s := newSyncer(t)
	seen := map[uint64]string{}
	note := func(id uint64, what string) {
		if id == 0 {
			t.Fatalf("%s minted id 0", what)
		}
		if prev, ok := seen[id]; ok {
			t.Fatalf("%s minted id %d, already minted by %s", what, id, prev)
		}
		seen[id] = what
	}
	for range 3 {
		st := register(t, s, "a")
		note(uint64(st), "Register")
		for range 3 {
			f := openFlow(t, s, st)
			note(uint64(f.ID()), "OpenFlow")
			if err := f.Close(); err != nil {
				t.Fatalf("Flow.Close = %v, want nil", err)
			}
		}
		if err := s.Unregister(st); err != nil {
			t.Fatalf("Unregister(%d) = %v, want nil", st, err)
		}
	}
}

// A thousand flows opened and closed at once on one store leave it with none
// open, so Unregister succeeds.
func TestManyFlowsOpenedAndClosedLeaveNoneOpen(t *testing.T) {
	prof.Watch(t, prof.Options{})
	s := newSyncer(t)
	id := register(t, s, "a")
	const flows = 1000
	errs := make(chan error, flows)
	var wg sync.WaitGroup
	for i := range flows {
		wg.Go(func() {
			f, err := s.OpenFlow(id, i%2 == 0)
			if err == nil {
				err = f.Close()
			}
			errs <- err
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("OpenFlow then Flow.Close = %v, want nil", err)
		}
	}
	if err := s.Unregister(id); err != nil {
		t.Fatalf("Unregister after %d flows opened and closed = %v, want nil", flows, err)
	}
}

// Close returns only once a fetch whose stream its caller is still ranging
// over has ended.
func TestCloseWaitsForACallerInside(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		s := newSyncer(t)
		f := openFlow(t, s, register(t, s, "a"))
		closed := make(chan error, 1)
		for _, err := range f.Fetch(t.Context(), remote.Name{}, nil) {
			if errors.Is(err, remote.ErrInvalid) {
				t.Fatalf("Fetch on an open flow yielded %v, want no remote.ErrInvalid", err)
			}
			go func() { closed <- s.Close() }()
			synctest.Wait()
			select {
			case err := <-closed:
				t.Fatalf("Close returned %v while a caller ranged over a stream, want it to wait", err)
			default:
			}
			break
		}
		synctest.Wait()
		select {
		case err := <-closed:
			if err != nil {
				t.Fatalf("Close = %v, want nil", err)
			}
		default:
			t.Fatal("Close did not return once the stream's loop ended")
		}
	})
}
