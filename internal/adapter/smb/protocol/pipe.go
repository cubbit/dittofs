package protocol

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"sync"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/dcerpc"
	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// ErrPipeClosed is a request on a pipe that was closed since its open was looked
// up.
var ErrPipeClosed = errors.New("smb: the named pipe is closed")

const (
	// smallReply is the size of the reply buffer a parked request keeps.
	smallReply = 4 << 10
	// KeylessReply is the most a response of a session with no key takes, its header
	// aside, to be held by the small buffer. Nothing encrypts that session's replies.
	KeylessReply = smallReply - replyLen
	// readFixed is a READ response before its data (MS-SMB2 2.2.20).
	readFixed = 16
	// parkedRead is the most data a parked READ is answered: what the small
	// buffer holds once core kept the room of an error and of its encryption.
	parkedRead = smallReply - replyLen - sealRoom - wire.HeaderLen - readFixed
)

// Pipe is an open named pipe of IPC$: the bytes a client writes go to the RPC
// endpoint behind it, whose answers it reads. It is safe for concurrent use.
type Pipe struct {
	end *dcerpc.Endpoint

	// asking holds a token while no transceive runs, so each reads its own
	// answer.
	asking chan struct{}

	// mu is held to move reply bytes and to change waiting, never across a call
	// or a request's answer.
	mu      sync.Mutex
	waiting []*waiter // the parked READs, the oldest first; the pipe is empty while there is one
	closed  bool
}

// waiter is a READ of an empty pipe. The Pipe's mu guards it until it is over.
type waiter struct {
	most int
	data *resources.Buf // what it is answered
	done func(error)    // core's, nil until Park returned it
	over bool           // it left waiting, answered or ended by err
	err  error
}

// OpenPipe opens a pipe to i for the session of a request that came on conn, nil
// where a handler runs with no connection. dcerpc.ErrTooMany is a connection with
// no place for it, or a pool that cannot charge it. The caller enters it in Files, or closes it.
func (s *State) OpenPipe(conn *core.Conn, i dcerpc.Interface) (*Pipe, error) {
	var addr netip.Addr
	if conn != nil {
		addr = conn.Remote()
	}
	kind := s.Session.Kind
	end, err := s.Conn.pipes.Open(i, dcerpc.Client{
		Pool: s.Files.pool, Addr: addr, Keyless: kind != SessionAuthenticated,
		Null: kind != SessionAuthenticated && kind != SessionGuest, Lookup: s.Session.Lookups.Do,
	})
	if err != nil {
		return nil, err
	}
	p := &Pipe{end: end, asking: make(chan struct{}, 1)}
	p.asking <- struct{}{}
	return p, nil
}

// Close ends the pipe and reports whether this call did: its parked READs end
// as cancelled, its unread bytes go, and every later request on it is
// ErrPipeClosed.
func (p *Pipe) Close() bool {
	p.mu.Lock()
	var answers []func()
	for _, w := range p.waiting {
		answers = append(answers, w.endLocked(core.ErrCancelled))
	}
	p.waiting, p.closed = nil, true
	first := p.end.Close()
	p.mu.Unlock()
	for _, answer := range answers {
		answer()
	}
	return first
}

// endLocked marks w, which leaves waiting, over with err, and is what answers
// it once mu is free: nothing where its Park has not returned, whose caller then
// answers it.
func (w *waiter) endLocked(err error) (answer func()) {
	w.over, w.err = true, err
	if done := w.done; done != nil {
		return func() { done(err) }
	}
	return func() {}
}

// Read answers up to n of the oldest reply bytes, or, where there are none or
// READs wait for them already, parks r until there are and answers
// core.ErrParked with the buffer they will be in, whose bytes stay nil where the
// READ ends without an answer. One of no byte waits as any other. A parked READ
// gets no more than parkedRead bytes, and the rest stay for the next (RFC 22
// §3.3). dcerpc.ErrBroken is a pipe with none left and none to come.
//
// It joins the waiting before it parks, under the lock it looked at the pipe
// with, so a reply that comes between the two finds it.
func (p *Pipe) Read(r *core.Request, n int) (*resources.Buf, error) {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil, ErrPipeClosed
	}
	broken := p.end.Broken() // before the bytes, since the last reply comes before it is
	if _, held := p.end.Peek(nil); held > 0 && len(p.waiting) == 0 {
		b, _ := p.takeLocked(n)
		p.mu.Unlock()
		return &resources.Buf{B: b}, nil
	}
	if broken {
		p.mu.Unlock()
		return nil, dcerpc.ErrBroken
	}
	w := &waiter{most: min(n, parkedRead), data: &resources.Buf{}}
	p.waiting = append(p.waiting, w)
	p.mu.Unlock()

	done, refused := r.Park(func() { p.cancel(w, core.ErrCancelled) })
	if refused != nil {
		p.cancel(w, refused)
		return w.data, w.err // nil where its bytes came first
	}
	p.mu.Lock()
	w.done = done
	over := w.over
	p.mu.Unlock()
	if over {
		done(w.err)
	}
	return w.data, core.ErrParked
}

// cancel ends w by err, unless it is over already.
func (p *Pipe) cancel(w *waiter, err error) {
	p.mu.Lock()
	if w.over {
		p.mu.Unlock()
		return
	}
	p.waiting = slices.DeleteFunc(p.waiting, func(o *waiter) bool { return o == w })
	answer := w.endLocked(err)
	p.mu.Unlock()
	answer()
}

// takeLocked moves up to n of the oldest reply bytes out of the pipe, and says
// how many it left.
func (p *Pipe) takeLocked(n int) (b []byte, left int) {
	_, held := p.end.Peek(nil)
	b = make([]byte, min(n, held))
	_, left = p.end.Read(b)
	return b, left
}

// Write hands b to the pipe's service as c, which has answered what b completes
// when Write returns, and the READs that waited for it are answered.
// dcerpc.ErrLimit is bytes the pipe has no room for, and dcerpc.ErrBroken a pipe
// whose bytes before these were no RPC.
func (p *Pipe) Write(ctx context.Context, c vfs.Call, b []byte) error {
	err := p.end.Write(ctx, c, b)
	p.deliver()
	return pipeError(err)
}

// deliver answers the READs that wait, the oldest first, for as long as there
// are bytes, and ends those left where none are to come.
func (p *Pipe) deliver() {
	p.mu.Lock()
	var answers []func()
	broken := p.end.Broken() // before the bytes, as in Read
	for _, w := range p.waiting {
		if _, held := p.end.Peek(nil); held == 0 {
			break
		}
		w.data.B, _ = p.takeLocked(w.most)
		answers = append(answers, w.endLocked(nil))
	}
	p.waiting = p.waiting[len(answers):]
	if broken {
		for _, w := range p.waiting {
			answers = append(answers, w.endLocked(dcerpc.ErrBroken))
		}
		p.waiting = nil
	}
	p.mu.Unlock()
	for _, answer := range answers {
		answer()
	}
}

// pipeError is an endpoint's refusal of a write as SMB's table maps it. A write
// that spent its time waiting for the ones before it is one the pipe had no room
// for.
func pipeError(err error) error {
	switch {
	case errors.Is(err, dcerpc.ErrClosed):
		return ErrPipeClosed
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return fmt.Errorf("%w: a named pipe's turn: %v", &vfs.Delay{Cause: vfs.DelayResources}, err)
	}
	return err
}

// Transceive writes b and answers up to n bytes of the reply, the oldest unread
// first, and how many it left. READs parked before it are answered first.
//
// decision: a b that completes no request, or whose reply a parked READ took, is
// answered no byte at once: a transceive never waits. Overturned if a client is
// found that sends one request in two.
func (p *Pipe) Transceive(ctx context.Context, c vfs.Call, b []byte, n int) (out []byte, left int, err error) {
	select {
	case <-p.asking:
	case <-ctx.Done():
		return nil, 0, pipeError(ctx.Err())
	}
	defer func() { p.asking <- struct{}{} }()
	if err := p.Write(ctx, c, b); err != nil {
		return nil, 0, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil, 0, ErrPipeClosed
	}
	out, left = p.takeLocked(n)
	return out, left, nil
}

// Peek copies the oldest reply bytes into b, which stay in the pipe, and says
// how many, and how many it left out.
func (p *Pipe) Peek(b []byte) (n, left int, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return 0, 0, ErrPipeClosed
	}
	n, left = p.end.Peek(b)
	return n, left, nil
}
