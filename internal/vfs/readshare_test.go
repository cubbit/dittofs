package vfs

import (
	"sync"
	"sync/atomic"
	"testing"

	"github.com/cubbit/dittofs/internal/vfs/contenttest"
	"github.com/cubbit/dittofs/internal/vfs/lockorder"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// readHold holds the first read that reaches the engine there until let is
// called, and passes every later read through, counting each arrival.
type readHold struct {
	arrived atomic.Int32
	held    chan struct{} // closed once the first read is inside the engine
	gate    chan struct{} // closed to let the first read go on
	once    sync.Once
}

// holdFirstRead sets a readHold on s's engine reads until the test ends.
func holdFirstRead(t *testing.T, s *attrs) *readHold {
	t.Helper()
	r := &readHold{held: make(chan struct{}), gate: make(chan struct{})}
	s.on(contenttest.OpRead, func(entity.FileID) {
		if r.arrived.Add(1) == 1 {
			close(r.held)
			<-r.gate
		}
	})
	t.Cleanup(func() { s.on(contenttest.OpRead, nil); r.let() })
	return r
}

// let lets the held read go on.
func (r *readHold) let() { r.once.Do(func() { close(r.gate) }) }

// readContent is the bytes a read of h from 0 answers, read by c.
func readContent(t *testing.T, s *attrs, c vfs.Call, h vfs.Handle) (string, error) {
	buf := make([]byte, len(readShareData))
	rd, err := s.Read(t.Context(), c, vfs.Anonymous(h), 0, buf)
	n := rd.N
	return string(buf[:n]), err
}

// readShareData is what each test writes to its file before reading it.
const readShareData = "shared"

// newReadShare is a file holding readShareData that alice and bob may both
// read, and the two of them as callers.
func newReadShare(t *testing.T) (s *attrs, h vfs.Handle, alice, bob vfs.Call) {
	t.Helper()
	s = newAttrs(t)
	h = s.file(t, "f", s.alice.Principal, 0o666)
	alice, bob = proven(s.alice.Principal, inLab), proven(s.bob.Principal, inLab)
	if _, err := s.Write(t.Context(), alice, vfs.Anonymous(h), 0, []byte(readShareData), vfs.Unstable); err != nil {
		t.Fatalf("writing the file: %v", err)
	}
	return s, h, alice, bob
}

// RFC 14 §3: two reads of one file run side by side. The first is held
// inside the engine read, holding the file's admission lock shared, and the
// second reaches the engine and answers before the first is let go.
func TestTwoReadsOfOneFileOverlap(t *testing.T) {
	s, h, alice, bob := newReadShare(t)
	hold := holdFirstRead(t, s)
	first := make(chan error, 1)
	go func() { _, err := readContent(t, s, alice, h); first <- err }()
	<-hold.held

	second := make(chan error, 1)
	go func() {
		got, err := readContent(t, s, bob, h)
		if err == nil && got != readShareData {
			t.Errorf("the second read answered %q, want %q", got, readShareData)
		}
		second <- err
	}()
	until(t, "the second read answering while the first is inside the engine", func() bool {
		return len(second) == 1
	})
	if err := <-second; err != nil {
		t.Errorf("the second read, beside the held first: %v, want nil", err)
	}
	hold.let()
	if err := <-first; err != nil {
		t.Errorf("the first read, let go: %v, want nil", err)
	}
}

// RFC 14 §3: a deny-read open and a mandatory lock, each taking the file's
// admission lock exclusive, wait for a read inside the engine, so the read
// answers the bytes it was admitted for and the open or lock is granted only
// once it has.
func TestAConflictingOpenOrLockWaitsForAnInFlightRead(t *testing.T) {
	for _, tc := range []struct {
		name string
		take func(t *testing.T, s *attrs, h vfs.Handle) error
	}{
		{"a deny-read open", func(t *testing.T, s *attrs, h vfs.Handle) error {
			pc := s.smb(t, "pc", s.alice.Principal)
			_, err := s.Open(t.Context(), pc, vfs.OpenRequest{H: h, Disposition: vfs.OpenExisting, Access: entity.ReadData, Deny: entity.ReadData})
			return err
		}},
		{"a mandatory lock", func(t *testing.T, s *attrs, _ vfs.Handle) error {
			pc := s.smb(t, "pc", s.alice.Principal)
			ref := s.opener(t, pc, "f", entity.ReadData|entity.WriteData)
			_, err := s.Lock(t.Context(), pc, ref, vfs.LockReq{
				Owner:  vfs.LockOwner{Client: pc.Client, Name: []byte("mandatory"), Stack: true},
				Ranges: []vfs.LockRange{{ByteRange: vfs.ByteRange{Offset: 0, Length: uint64(len(readShareData))}, Exclusive: true}},
			})
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, h, _, bob := newReadShare(t)
			hold := holdFirstRead(t, s)
			type answer struct {
				got string
				err error
			}
			read := make(chan answer, 1)
			go func() { got, err := readContent(t, s, bob, h); read <- answer{got, err} }()
			<-hold.held

			taken := make(chan error, 1)
			go func() { taken <- tc.take(t, s, h) }()
			admit := lockorder.Set{Admit: []lockorder.Key{lockorder.Key(fileOf(h))}}
			until(t, tc.name+" waiting for the file's admission lock, or granted", func() bool {
				return s.locks.Waiters(admit) > 0 || len(taken) == 1
			})
			if len(taken) == 1 {
				t.Fatalf("%s was answered (%v) while a read held the file's admission lock inside the engine", tc.name, <-taken)
			}
			hold.let()
			if r := <-read; r.err != nil || r.got != readShareData {
				t.Errorf("the read %s waited for: %q, %v; want %q, nil", tc.name, r.got, r.err, readShareData)
			}
			if err := <-taken; err != nil {
				t.Errorf("%s once the read answered: %v, want granted", tc.name, err)
			}
		})
	}
}

// RFC 14 §3: a call waiting for the file's admission lock exclusive is not
// starved by reads: while it waits behind a read inside the engine, a later
// read waits behind it rather than joining the first.
func TestAWriteWaitingIsNotStarvedByReads(t *testing.T) {
	s, h, alice, bob := newReadShare(t)
	hold := holdFirstRead(t, s)
	first := make(chan error, 1)
	go func() { _, err := readContent(t, s, alice, h); first <- err }()
	<-hold.held

	admit := lockorder.Set{Admit: []lockorder.Key{lockorder.Key(fileOf(h))}}
	wrote := make(chan error, 1)
	go func() {
		_, err := s.Write(t.Context(), alice, vfs.Anonymous(h), 0, []byte(readShareData), vfs.Unstable)
		wrote <- err
	}()
	until(t, "the write waiting for the file's admission lock", func() bool { return s.locks.Waiters(admit) == 1 })

	later := make(chan error, 1)
	go func() { _, err := readContent(t, s, bob, h); later <- err }()
	const waiting = 2 // the write and the later read
	until(t, "the later read waiting behind the write, or reaching the engine", func() bool {
		return s.locks.Waiters(admit) == waiting || hold.arrived.Load() > 1
	})
	if hold.arrived.Load() > 1 {
		t.Fatal("a read reached the engine while a write waited for the file's admission lock behind an earlier read")
	}
	hold.let()
	for what, ch := range map[string]chan error{"the first read": first, "the write": wrote, "the later read": later} {
		if err := <-ch; err != nil {
			t.Errorf("%s: %v, want nil", what, err)
		}
	}
}
