package smb_test

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"
)

// cut waits for the server to close c's connection with nothing sent, and returns how
// long after from it did.
func (c *onTree) cut(t *testing.T, from time.Time) time.Duration {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), ages)
	defer cancel()
	if rs, err := c.Read(ctx); !errors.Is(err, io.EOF) {
		t.Fatalf("read %+v, %v; want the connection closed", rs, err)
	}
	return time.Since(from)
}

// A quiet connection is closed at the idle timeout, but not while its session has a file
// open, durable or not, however long that is: the timeout runs again from the last of
// its opens, or from the session's end (RFC 20 §6.4). Catches a client that loses the
// file it left open over lunch, a connection let go at the first open closed, and one
// kept for good.
func TestAnOpenKeepsItsConnection(t *testing.T) {
	const statusEndOfFile = 0xC0000011
	idle := loopback().IdleTimeout
	past := 3 * idle // not a day: the store's own timers run through each second of it
	ends := func(t *testing.T, c *onTree, cmd uint16, tree uint32) {
		t.Helper()
		if r := c.asks(t, cmd, tree, empty); r.Status != 0 {
			t.Fatalf("command %#x was answered %+v, want a success", cmd, r)
		}
	}
	for name, letGo := range map[string]func(t *testing.T, c *onTree, other uint32){
		"no open": nil,
		"its trees disconnected": func(t *testing.T, c *onTree, other uint32) {
			ends(t, c, cmdTreeDisconnect, c.tree)
			time.Sleep(past)
			ends(t, c, cmdTreeDisconnect, other)
		},
		"a LOGOFF": func(t *testing.T, c *onTree, _ uint32) { ends(t, c, cmdLogoff, 0) },
	} {
		t.Run(name, func(t *testing.T) {
			held(t, 1<<20, func(t *testing.T, w *waiting) {
				file(t, w.svc)
				c := w.connected(t)
				if letGo != nil {
					f := c.opens(t, "f", readData, oplockNone)
					other := c.connects(t, w.svc.Store.Share.Name)
					if r := c.asks(t, cmdCreate, other, plain("f", readData, oplockNone)); r.Status != 0 {
						t.Fatalf("a CREATE on another tree was answered %+v, want a success", r)
					}
					time.Sleep(past)
					if r := c.asks(t, cmdRead, c.tree, reads(f)); r.Status != statusEndOfFile {
						t.Fatalf("a READ of the empty file past the idle timeout was answered %+v, want %#x", r, uint32(statusEndOfFile))
					}
					letGo(t, c, other)
				}
				if took := c.cut(t, time.Now()); took != idle {
					t.Errorf("the connection was closed after %v, want %v", took, idle)
				}
			})
		})
	}
}
