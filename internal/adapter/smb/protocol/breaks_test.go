package protocol

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// A break is found under its key until it is acknowledged, and for a minute at most.
// A newer one of the same grant takes its place, and the end of the first, whose
// acknowledgement may return only after the second went out, leaves that one. Catches
// breaks kept for ever for clients that never answer, a client whose second break
// finds nothing in flight, and a first one's time ending the second.
func TestABreakWaitsForItsAcknowledgement(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var bs breaks
		key, other := breakKey{client: 1, lease: vfs.LeaseKey{1}}, breakKey{client: 2, lease: vfs.LeaseKey{1}}
		first := bs.add(key, vfs.GrantID{Token: 1}, 0, 7)
		if bs.find(key) != first || first.Grant.Token != 1 || bs.find(other) != nil {
			t.Fatal("a break is not found under its own key alone")
		}
		time.Sleep(breakWait / 2)
		second := bs.add(key, vfs.GrantID{Token: 1}, 0, 7)
		first.End()
		if bs.find(key) != second {
			t.Error("the end of the first stage forgot the second")
		}
		time.Sleep(breakWait - time.Second)
		if bs.find(key) != second {
			t.Error("the second stage was forgotten when the first one's time was up")
		}
		time.Sleep(2 * time.Second)
		if bs.find(key) != nil || len(bs.sent) != 0 {
			t.Error("a break nobody acknowledged is still kept")
		}
		third := bs.add(key, vfs.GrantID{Token: 1}, 0, 7)
		third.End()
		if bs.find(key) != nil {
			t.Error("a break that ended is still kept")
		}
	})
}

// An oplock's break names the FileId of that oplock's own open, and an oplock of no
// open in the session none. Catches a client told to drop its cache of another file.
func TestAnOplockIsFoundByItsOwn(t *testing.T) {
	f, want := newFileIDs(1), map[vfs.GrantID]wire.FileID{}
	for n := range uint64(8) {
		o := openOf(1, vfs.OpenID(n+1))
		o.Oplock = vfs.GrantID{Token: n + 1}
		want[o.Oplock] = mustOpen(t, f, o)
	}
	for g, id := range want {
		if got, ok := f.oplocked(g); !ok || got.ID != id {
			t.Errorf("the open of oplock %d is %v, %t; want %v", g.Token, got.ID, ok, id)
		}
	}
	if o, ok := f.oplocked(vfs.GrantID{Token: 9}); ok {
		t.Errorf("an oplock of no open here has %v", o.ID)
	}
}

// A replay of a CREATE is answered the entry its first run made on its own tree, and
// none of another tree's. Catches a FileId handed out on a tree it isn't of, which
// every later request through it is refused.
func TestAnOpenIsFoundOnItsOwnTree(t *testing.T) {
	f := newFileIDs(1, 2)
	want := mustOpen(t, f, openOf(1, 7))
	mustOpen(t, f, openOf(2, 8))
	if o, ok := f.Opened(1, 7); !ok || o.ID != want {
		t.Errorf("the open is found as %v, %t; want %v", o.ID, ok, want)
	}
	for _, c := range []struct {
		tree uint32
		id   vfs.OpenID
	}{{2, 7}, {1, 8}, {1, 9}} {
		if o, ok := f.Opened(c.tree, c.id); ok {
			t.Errorf("open %d is found on tree %d as %v, want none", c.id, c.tree, o.ID)
		}
	}
}

// An acknowledgement's call counts, on 3.x, in the channel of the open whose oplock
// was broken, under the sequence of its own request, whether or not the connection
// still holds the session the break went to (RFC 22 §6.5). Catches a sequence lost
// with the change of session, and one taken from a 2.1 client.
func TestAnAcknowledgementsCallNamesItsOpen(t *testing.T) {
	const open, seq = 7, 3
	const held, gone = 1, 99 // sessions
	for dialect, named := range map[uint16]vfs.OpenID{0x0210: 0, 0x0300: open, 0x0311: open} {
		e := newEnds()
		e.Negotiated.Store(talking(dialect).Negotiated.Load())
		for _, session := range []uint64{held, gone} {
			request := vfs.Call{Channel: vfs.ChannelCheck{Seq: seq}}
			got, err := (&State{Conn: e.Conn}).CallFor(&Break{open: open, session: session}, request)
			if want := (vfs.ChannelCheck{Open: named, Seq: seq}); err != nil || got.Channel != want {
				t.Errorf("dialect %#x, session %d: the channel is %+v, %v; want %+v", dialect, session, got.Channel, err, want)
			}
		}
	}
}
