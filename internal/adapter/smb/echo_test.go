package smb_test

import (
	"slices"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
)

// echoing is an ECHO under message ID id, next bytes before the one after it
// in its chain.
func echoing(id uint64, flags, next uint32) []byte {
	msg := request(cmdEcho, flags, next, id, 4, 0, 0, 0)
	return append(msg, make([]byte, max(int(next)-len(msg), 0))...)
}

// echoed reports whether r is an ECHO's success under message ID id: 4 bytes,
// and no ERROR body.
func echoed(r reply, id uint64) bool {
	return r.Status == 0 && r.ID == id && r.Flags&^flagRelated == flagServerToRedir && len(r.Body) >= 4 && string(r.Body[:4]) == "\x04\x00\x00\x00"
}

// The reference client's own ECHO is answered on a connection of each dialect,
// with the reference server's bytes. Catches a row served at some dialects only,
// and a success that carries the ERROR body.
func TestAnEchoIsAnsweredAtEachDialect(t *testing.T) {
	d := newDeps(t)
	adaptertest.CheckLeaks(t, d.Budgets)
	_, a := serve(t, d)
	want := captured(t, "samba-session-echo-reply")[64:]
	for _, dialect := range []string{"210", "300", "302", "311"} {
		c := dial(t, a)
		negotiated(t, c, captured(t, "samba-session-negotiate"+dialect+"-request"))
		send(t, c, withID(captured(t, "samba-session-echo-request"), 1))
		if rs := recv(t, c); len(rs) != 1 || !echoed(rs[0], 1) || string(rs[0].Body) != string(want) {
			t.Errorf("an ECHO at %s was answered %+v; want one success under message ID 1 with the body % x", dialect, rs, want)
		}
	}
}

// A chain of ECHOs is answered a reply for each, in the order sent. Those of a
// related chain come in one record, all but the last padded to 8 bytes and
// chained. Catches a chain cut short, a reply under another's message ID, and one
// that starts off its alignment.
func TestAChainOfEchoesIsAnswered(t *testing.T) {
	d := newDeps(t)
	adaptertest.CheckLeaks(t, d.Budgets)
	_, a := serve(t, d)
	c := ready(t, a, 8)
	for i, flags := range []uint32{0, flagRelated} {
		first := uint64(1 + 3*i)
		send(t, c, slices.Concat(echoing(first, 0, 72), echoing(first+1, flags, 72), echoing(first+2, flags, 0)))
		var rs []reply
		for flags == 0 && len(rs) < 3 || len(rs) == 0 {
			rs = append(rs, recv(t, c)...)
		}
		if len(rs) != 3 {
			t.Fatalf("a chain of 3 ECHOs with flags %#x was answered %d replies: %+v", flags, len(rs), rs)
		}
		for j, r := range rs {
			if !echoed(r, first+uint64(j)) {
				t.Errorf("reply %d to a chain with flags %#x is %+v; want a success under message ID %d", j, flags, r, first+uint64(j))
			}
		}
	}
}

// A CANCEL alone or in a chain is answered nothing, and the ECHOs around it run:
// a related one after it starts from no request, so it runs too, where one after
// a TREE_CONNECT refused for having no session is refused for the same (MS-SMB2
// 3.3.5.2.7.2, 3.3.5.16, RFC 22 §16.5).
// Catches a CANCEL that ends its chain, or that a related member takes for a
// failure.
func TestAnEchoRunsAfterACancel(t *testing.T) {
	d := newDeps(t)
	adaptertest.CheckLeaks(t, d.Budgets)
	srv, a := serve(t, d)
	c := ready(t, a, 8)
	send(t, c,
		request(cmdCancel, 0, 0, 9, 4, 0, 0, 0),
		slices.Concat(echoing(1, 0, 72), request(cmdCancel, 0, 72, 9, make([]byte, 8)...), echoing(2, flagRelated, 72), echoing(3, 0, 0)),
	)
	seen := map[uint64]bool{}
	for len(seen) < 3 {
		for _, r := range recv(t, c) {
			if !echoed(r, r.ID) || r.ID == 0 || r.ID > 3 || seen[r.ID] {
				t.Fatalf("a chain of ECHOs around a CANCEL was answered %+v; want one success under each of message IDs 1 to 3", r)
			}
			seen[r.ID] = true
		}
	}
	send(t, c, slices.Concat(request(cmdTreeConnect, 0, 64, 4), echoing(5, flagRelated, 0)))
	if rs := recv(t, c); len(rs) != 2 || rs[0].Status != statusSessionDeleted || rs[1].Status != statusSessionDeleted {
		t.Errorf("an ECHO related to a TREE_CONNECT with no session was answered %+v; want both STATUS_USER_SESSION_DELETED", rs)
	}
	if err := srv.Stop(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := closed(c); err != nil {
		t.Errorf("after the last reply: %v", err)
	}
}
