package smb_test

import (
	"bytes"
	"slices"
	"testing"

	"github.com/cubbit/dittofs/pkg/metrics"
)

// A CREATE sent again is answered the open of its first run where its header marks it
// a replay, on a session that signs, and refused where it does not, and only the
// replay is counted (RFC 22 §6.5). Catches the flag not read, by which every client
// that lost a reply is refused its own open, and one that makes a second.
func TestACreateSentAgainOverTheWire(t *testing.T) {
	const (
		oplockBatch             = 0x09
		flagReplay              = 0x20000000 // SMB2_FLAGS_REPLAY_OPERATION (MS-SMB2 2.2.1.2)
		statusDuplicateObjectID = 0xC000022A

		header, action, fileID = 64, 4, 64 // of the reply's body (MS-SMB2 2.2.14)
	)
	d, svc := withPassword(t)
	d.Metrics = metrics.New("v", "c")
	file(t, svc)
	_, at := serve(t, d)
	c := signedIn(t, at)
	tree := c.connects(t, svc.Store.Share.Name)
	durable := append(make([]byte, 16), bytes.Repeat([]byte{7}, 16)...) // for the server's time, under a CreateGuid
	create := func(flags uint32) reply {
		t.Helper()
		ask := c.Request(cmdCreate, createsAt("f", readData, oplockBatch, "DH2Q", durable)...)
		ask.Tree, ask.Flags = tree, flags
		send(t, c.Client, c.Encode(ask))
		rs := recv(t, c.Client)
		if len(rs) != 1 || rs[0].ID != ask.ID {
			t.Fatalf("a CREATE was answered %+v, want one reply", rs)
		}
		return rs[0]
	}
	first := create(0)
	if first.Status != 0 || !bytes.Contains(first.Body, []byte("DH2Q")) {
		t.Fatalf("the CREATE was answered %+v, want a durable open", first)
	}
	if r := create(0); r.Status != statusDuplicateObjectID {
		t.Errorf("the CREATE sent again was answered %#x, want %#x", r.Status, uint32(statusDuplicateObjectID))
	}
	again := create(flagReplay)
	if again.Status != 0 || !bytes.Equal(again.Body[fileID:fileID+16], first.Body[fileID:fileID+16]) || again.Body[action] != first.Body[action] {
		t.Errorf("its replay was answered %+v, want the reply of its first run, %+v", again, first)
	}
	if again.Flags&flagReplay == 0 {
		t.Errorf("the replay's reply has the flags %#x, want it marked as one", again.Flags)
	}
	if n := counted(t, d.Metrics, "dittofs_adapter_record_replays_total"); n != 1 {
		t.Errorf("%v replays were counted, want 1", n)
	}
}

// A client whose connection died signs in over another, naming the session it had, and
// goes on with the file it had open: its reconnect is answered the same open, and the
// FileId of that answer is served (RFC 22 §6.4). Catches a durable open closed with its
// session, a context read at the wrong bytes, and an open taken back that no request on
// the new session reaches.
func TestAnOpenOutlivesItsConnection(t *testing.T) {
	const (
		cmdRead         = 0x0008
		oplockBatch     = 0x09
		statusEndOfFile = 0xC0000011

		fileID = 64 // of a CREATE's reply (MS-SMB2 2.2.14)
	)
	d, svc := withPassword(t)
	file(t, svc)
	_, at := serve(t, d)
	guid := bytes.Repeat([]byte{7}, 16)
	old := signedIn(t, at)
	first := old.asks(t, cmdCreate, old.connects(t, svc.Store.Share.Name), createsAt("f", readData, oplockBatch, "DH2Q", append(make([]byte, 16), guid...)))
	if first.Status != 0 || !bytes.Contains(first.Body, []byte("DH2Q")) {
		t.Fatalf("the CREATE was answered %+v, want a durable open", first)
	}

	c := on311(t, at)
	c.Previous = old.ID
	if r := c.signsIn(t, bare()); r.Status != 0 {
		t.Fatalf("the second sign-in was answered %+v, want a success", r)
	}
	tree := c.connects(t, svc.Store.Share.Name)
	back := slices.Concat(first.Body[fileID:fileID+16], guid, make([]byte, 4)) // no flags (MS-SMB2 2.2.13.2.12)
	again := c.asks(t, cmdCreate, tree, createsAt("f", readData, 0, "DH2C", back))
	if again.Status != 0 || !bytes.Equal(again.Body[fileID:fileID+8], first.Body[fileID:fileID+8]) || again.Body[2] != oplockBatch || bytes.Contains(again.Body, []byte("DH2Q")) {
		t.Fatalf("the reconnect was answered %+v, want the open and its oplock, and no durable handle", again)
	}

	read := make([]byte, 49) // MS-SMB2 2.2.19
	read[0], read[4] = 49, 1 // one byte, of an empty file
	copy(read[16:], again.Body[fileID:fileID+16])
	if r := c.asks(t, cmdRead, tree, read); r.Status != statusEndOfFile {
		t.Errorf("a READ through it was answered %#x, want %#x", r.Status, uint32(statusEndOfFile))
	}
}

// counted is the value of the counter name of the smb protocol, whose one series it is.
func counted(t *testing.T, m *metrics.Registry, name string) float64 {
	t.Helper()
	mfs, err := m.Registry().Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, mf := range mfs {
		if mf.GetName() != name {
			continue
		}
		for _, mt := range mf.GetMetric() {
			if l := mt.GetLabel(); len(l) == 1 && l[0].GetValue() == "smb" {
				return mt.GetCounter().GetValue()
			}
		}
	}
	return 0
}
