package core_test

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/adaptertest/testproto"
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/pkg/adapter"
	"github.com/cubbit/dittofs/pkg/resources"
)

// Outlast's context keeps its request's values and not its end. It ends 30 s
// from the call, and 30 s from the connection's close where that came first.
func TestOutlastEndsAfterTheConnection(t *testing.T) {
	type key struct{}
	for _, c := range []struct {
		name   string
		served bool          // the request has a connection
		closed time.Duration // how long before the call it closed; 0: not yet
		want   time.Duration
	}{
		{"an open connection", true, 0, 30 * time.Second},
		{"a connection closed 10 s before", true, 10 * time.Second, 20 * time.Second},
		{"no connection", false, 0, 30 * time.Second},
	} {
		synctest.Test(t, func(t *testing.T) {
			b := budgets()
			adaptertest.CheckLeaks(t, b)
			srv, l := bubbleServer(t, b, drainSnap(), nil)
			conn, _ := servedConn(t, srv, &l)
			r := &core.Request{}
			if c.served {
				r.Conn = conn
			}
			if c.closed > 0 {
				conn.Close(nil)
				time.Sleep(c.closed)
			}
			ctx, end := context.WithCancel(context.WithValue(t.Context(), key{}, "kept"))
			start := time.Now()
			out, cancel := r.Outlast(ctx)
			defer cancel()
			end()
			conn.Close(nil)
			synctest.Wait()
			if out.Err() != nil || out.Value(key{}) != "kept" {
				t.Errorf("%s: once it closed, the context's error is %v and its value %v; want none and the request's", c.name, out.Err(), out.Value(key{}))
			}
			<-out.Done()
			if got := time.Since(start); got != c.want || !errors.Is(out.Err(), context.DeadlineExceeded) {
				t.Errorf("%s: it ended after %s with %v, want %s and its deadline", c.name, got, out.Err(), c.want)
			}
		})
	}
}

// Outlast's context ends at the drain's deadline and not as the drain starts,
// on a connection its client closed too.
func TestOutlastEndsAtTheDrainDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := budgets()
		b.Reply = resources.NewWaitBudget("reply", chargeOfReply(t, 8))
		adaptertest.CheckLeaks(t, b)
		srv, l := bubbleServer(t, b, drainSnap(), nil)
		_, peer := servedConn(t, srv, &l)
		gone, _ := servedConn(t, srv, &l)
		gone.Close(nil)
		free := holdsRoom(t, b, 1)
		defer free()
		// An Echo waiting for its reply room keeps the drain to its deadline.
		if err := testproto.NewClient(peer).Send(testproto.Msg{Op: testproto.OpEcho, Version: 1, ID: 7, Payload: []byte("hi")}); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		out, cancel := (&core.Request{Conn: gone}).Outlast(t.Context())
		defer cancel()
		start := time.Now()
		stopped := make(chan error, 1)
		go func() { stopped <- srv.Stop(context.Background()) }()
		<-out.Done()
		if got := time.Since(start); got != 200*time.Millisecond {
			t.Errorf("the context ended %s into the drain, want its deadline, 200ms", got)
		}
		if err := <-stopped; err != nil {
			t.Errorf("Stop: %v", err)
		}
	})
}

// Stop does not wait out a request that runs under Outlast's context: that
// context ends at the drain's deadline, before Stop waits for the request.
func TestStopDoesNotWaitOutOutlast(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := budgets()
		adaptertest.CheckLeaks(t, b)
		reached := make(chan struct{})
		l := core.Listener{Services: []string{"test"}, Network: "tcp"}
		l.Protocol = retable(testproto.New(adapter.Deps{}).Bare(), func(op *core.Op, _ bool) {
			if op.Code != testproto.OpEcho {
				return
			}
			decode := op.Decode
			op.Decode = func(body []byte, v core.Version) (core.Invocation, int, error) {
				inv, n, err := decode(body, v)
				inv.Call = func(ctx context.Context, r *core.Request) error {
					out, cancel := r.Outlast(ctx)
					defer cancel()
					close(reached)
					<-out.Done()
					return nil
				}
				return inv, n, err
			}
		})
		srv, err := core.NewServer(adapter.Deps{Budgets: b}, drainSnap(), l)
		if err != nil {
			t.Fatal(err)
		}
		core.Serving(srv)
		if err := connPair(t, srv, l).Send(testproto.Msg{Op: testproto.OpEcho, Version: 1, ID: 7, Payload: []byte("hi")}); err != nil {
			t.Fatal(err)
		}
		<-reached
		start := time.Now()
		if err := srv.Stop(context.Background()); err != nil {
			t.Errorf("Stop: %v", err)
		}
		if got := time.Since(start); got != 200*time.Millisecond {
			t.Errorf("Stop took %s, want the drain's 200ms", got)
		}
	})
}
