package ops

import (
	"bytes"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest"
)

// backV1 and backV2 are the contexts that take back the open res answered, the second
// under the CreateGuid id.
func backV1(res createResponse) createContext {
	return createContext{Name: []byte("DHnC"), Reconnect: durableReconnect{FileIDPersistent: res.FileIDPersistent, FileIDVolatile: res.FileIDVolatile}}
}

func backV2(res createResponse, id byte) createContext {
	return createContext{Name: []byte("DH2C"), ReconnectV2: durableReconnectV2{FileIDPersistent: res.FileIDPersistent, FileIDVolatile: res.FileIDVolatile, CreateGUID: [16]byte{id}}}
}

// loses ends f's session as a lost connection does, and signs its user in again.
func (f *opened) loses(t *testing.T) {
	t.Helper()
	if _, err := f.Mem.Disconnect(t.Context(), f.call, f.call.Client, f.call.Session, vfs.SessionEnd{}); err != nil {
		t.Fatalf("Disconnect: %v", err)
	}
	f.arrives(t)
}

// arrives has f's next requests come on a new session of its user, on a connection
// that negotiated what the one before it did, with the share connected.
func (f *opened) arrives(t *testing.T) {
	t.Helper()
	f.call.Session.ID++
	f.state = f.trees.state(protocol.SessionAuthenticated, f.state.Conn.Negotiated.Load())
	f.state.Session.ID = f.call.Session.ID
	rep, _ := f.run(t, f.state, f.call, connect(t, f.share()))
	connected(t, rep, f.state)
}

// entry is what the FileId table holds for the open res answers.
func (f *opened) entry(res createResponse) (protocol.Open, bool) {
	return f.state.Files.Get(f.state.Tree.ID, wire.FileID{Persistent: res.FileIDPersistent, Volatile: res.FileIDVolatile})
}

// leaseIn is the lease context of a reply, nil for none.
func leaseIn(res createResponse) []byte {
	for _, c := range res.Contexts {
		if string(c.Name) == "RqLs" {
			return c.Data
		}
	}
	return nil
}

// A client that lost its connection takes its open back by its FileId: the caching,
// the access and the mode it had, whatever else the CREATE asks, on the new session
// and so again when that one is lost too (RFC 22 §6.4). The reply tells of the caching
// and of no durable handle. Catches a reconnect that runs as the CREATE it looks like,
// which would truncate the file, one refused for its name, and an open that stays the
// lost session's, whose second loss nobody is told of.
func TestALostOpenIsTakenBack(t *testing.T) {
	const all, size, wasOpened = stateR | stateH | stateW, 7, 1
	for name, tc := range map[string]struct {
		level uint8
		lease []byte
		ask   createContext
		v2    bool
	}{
		"v1, an oplock": {level: levelBatch, ask: asksV1},
		"v1, a lease":   {level: levelLease, lease: lease(9, stateR|stateH, 0), ask: asksV1},
		"v2, an oplock": {level: levelBatch, ask: asksV2(0, 0, 1), v2: true},
		"v2, a lease":   {level: levelLease, lease: leaseV2(9, all, 0, 0, 5), ask: asksV2(0, 0, 1), v2: true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newMachine(t)
			h := f.make(t, "f", vfs.CreateArgs{Kind: vfs.CreateRegular})
			if _, err := f.Mem.SetAttr(t.Context(), f.Mem.Admin(), vfs.Target{H: h}, vfs.AttrChange{Attrs: vfs.Attrs{}.WithSize(size)}); err != nil {
				t.Fatal(err)
			}
			made := createMessage{Name: "f", CreateDisposition: openOnly, DesiredAccess: readData | writeData, CreateOptions: writeThrough, RequestedOplockLevel: tc.level, Contexts: []createContext{tc.ask}}
			back := createMessage{Name: `gone\with the "wind"`, CreateDisposition: overwrite, CreateOptions: directoryFile | nonDirectoryFile, Contexts: []createContext{{}}}
			if tc.lease != nil {
				c := createContext{Name: []byte("RqLs"), Data: tc.lease}
				made.Contexts, back.Contexts, back.Name = append(made.Contexts, c), append(back.Contexts, c), `gone\f`
			}
			st, first := f.create(t, made, true)
			if st != 0 || kept(first) == "" {
				t.Fatalf("the CREATE is answered %#x and told %q, want a durable handle", uint32(st), kept(first))
			}
			had := *f.state.Current
			back.Contexts[0] = backV1(first)
			if tc.v2 {
				back.Contexts[0] = backV2(first, 1)
			}
			for _, lost := range []string{"the first session", "the second"} {
				f.loses(t)
				st, res := f.create(t, back, true)
				if st != 0 || res.FileIDPersistent != first.FileIDPersistent || res.CreateAction != wasOpened || res.EndOfFile != size {
					t.Fatalf("%s lost: the reconnect is answered %#x and %+v, want the open of %d bytes %#x names", lost, uint32(st), res, size, first.FileIDPersistent)
				}
				if res.OplockLevel != first.OplockLevel || !bytes.Equal(leaseIn(res), leaseIn(first)) || kept(res) != "" {
					t.Errorf("%s lost: the reply tells of level %#x, the lease % x and %q; want %#x, % x and no durable handle", lost, res.OplockLevel, leaseIn(res), kept(res), first.OplockLevel, leaseIn(first))
				}
				now, ok := f.entry(res)
				if !ok || now.Access != had.Access || !now.WriteThrough || now.LockReplay != tc.v2 || now.Oplock != had.Oplock || now.Lease != had.Lease {
					t.Errorf("%s lost: the open is entered as %+v, %t; want what it was, %+v", lost, now, ok, had)
				}
			}
		})
	}
}

// Each reconnect that is not the open's is refused with its status, whichever version
// asks, and leaves the open for the one that is (RFC 22 §6.4). Catches a condition not
// passed on, by which one user or program takes another's open, and a refusal that
// costs its owner the open.
func TestAReconnectThatIsNotTheOpens(t *testing.T) {
	const theLease = stateR | stateH
	stranger := func(t *testing.T, f *opened, _ *createMessage) {
		f.call.Identity = adaptertest.OtherUser(t, f.Mem).Identity
	}
	for name, tc := range map[string]struct {
		leased bool
		live   bool // the open's session is not lost
		change func(*testing.T, *opened, *createMessage)
		want   core.Status
	}{
		"another CreateGuid": {change: func(_ *testing.T, _ *opened, m *createMessage) { m.Contexts[0].ReconnectV2.CreateGUID[0]++ }, want: statusObjectNameNotFound},
		"v1, of an open with a CreateGuid": {change: func(_ *testing.T, _ *opened, m *createMessage) {
			m.Contexts[0] = backV1(createResponse{FileIDPersistent: m.Contexts[0].ReconnectV2.FileIDPersistent})
		}, want: statusObjectNameNotFound},
		"another open": {change: func(_ *testing.T, _ *opened, m *createMessage) { m.Contexts[0].ReconnectV2.FileIDPersistent++ }, want: statusObjectNameNotFound},
		"another user": {change: stranger, want: statusAccessDenied},
		"another user and CreateGuid": {change: func(t *testing.T, f *opened, m *createMessage) {
			stranger(t, f, m)
			m.Contexts[0].ReconnectV2.CreateGUID[0]++
		}, want: statusObjectNameNotFound},
		"a live session's":                  {live: true, want: statusObjectNameNotFound},
		"of a file, or a share, removed":    {change: func(_ *testing.T, f *opened, _ *createMessage) { f.Faults.Fail(vfs.OpOpen, vfs.ErrStale) }, want: statusObjectNameNotFound},
		"a lease, of an oplock's":           {change: func(_ *testing.T, _ *opened, m *createMessage) { m.Contexts = append(m.Contexts, leaseOf(9, theLease)) }, want: statusObjectNameNotFound},
		"no lease, of a leased one":         {leased: true, change: func(_ *testing.T, _ *opened, m *createMessage) { m.Contexts = m.Contexts[:1] }, want: statusObjectNameNotFound},
		"another lease":                     {leased: true, change: func(_ *testing.T, _ *opened, m *createMessage) { m.Contexts[1] = leaseOf(8, theLease) }, want: statusObjectNameNotFound},
		"another name, of a leased one":     {leased: true, change: func(_ *testing.T, _ *opened, m *createMessage) { m.Name = "g" }, want: statusInvalidParameter},
		"another case, of a leased one":     {leased: true, change: func(_ *testing.T, _ *opened, m *createMessage) { m.Name = "FILE.TXT" }, want: statusInvalidParameter},
		"no name, of a leased one":          {leased: true, change: func(_ *testing.T, _ *opened, m *createMessage) { m.Name = "" }, want: statusInvalidParameter},
		"no file's name, of a leased one":   {leased: true, change: func(_ *testing.T, _ *opened, m *createMessage) { m.Name = "file.txt?" }, want: statusInvalidParameter},
		"another user and name, of a lease": {leased: true, change: func(t *testing.T, f *opened, m *createMessage) { stranger(t, f, m); m.Name = "g" }, want: statusInvalidParameter},
	} {
		t.Run(name, func(t *testing.T) {
			f := newMachine(t)
			level, contexts := uint8(levelBatch), []createContext{asksV2(0, 0, 1)}
			if tc.leased {
				level, contexts = levelLease, append(contexts, leaseOf(9, theLease))
			}
			st, first := f.create(t, createMessage{Name: "file.txt", CreateDisposition: openOnly, DesiredAccess: readData, RequestedOplockLevel: level, Contexts: contexts}, true)
			if st != 0 || kept(first) == "" {
				t.Fatalf("the CREATE is answered %#x and told %q, want a durable handle", uint32(st), kept(first))
			}
			right := func() createMessage {
				m := createMessage{Name: "file.txt", CreateDisposition: openOnly, Contexts: []createContext{backV2(first, 1)}}
				if tc.leased {
					m.Contexts = append(m.Contexts, leaseOf(9, theLease))
				}
				return m
			}
			own, m := f.call, right()
			if tc.live {
				f.arrives(t)
			} else {
				f.loses(t)
			}
			if tc.change != nil {
				tc.change(t, f, &m)
			}
			if st, _ := f.create(t, m, true); st != tc.want {
				t.Errorf("it is answered %#x, want %#x", uint32(st), uint32(tc.want))
			}
			if tc.live {
				if _, err := f.Mem.Disconnect(t.Context(), own, own.Client, own.Session, vfs.SessionEnd{}); err != nil {
					t.Fatalf("Disconnect: %v", err)
				}
			}
			f.call.Identity = own.Identity
			if st, _ := f.create(t, right(), true); st != 0 {
				t.Errorf("the open's own reconnect after it is answered %#x, want a success", uint32(st))
			}
		})
	}
}

// A FileId that names no open to take back is answered as a file that is not there: an
// open that was not durable, closed with its session, and an ID that names none, before
// any call. An ordinary CREATE on a share being removed is still told so. Catches the
// status a request on a closed handle gets, on which the client doesn't open the file
// anew, and a client that keeps a tree whose share is gone.
func TestAReconnectToNoOpen(t *testing.T) {
	f := newMachine(t)
	st, first := f.create(t, createMessage{Name: "file.txt", CreateDisposition: openOnly, RequestedOplockLevel: levelBatch}, true)
	if st != 0 {
		t.Fatalf("the CREATE is answered %#x, want a success", uint32(st))
	}
	f.loses(t)
	for _, back := range []createContext{backV1(first), backV2(first, 0), backV1(createResponse{}), backV2(createResponse{}, 1)} {
		asks := back.Reconnect.FileIDPersistent != 0 || back.ReconnectV2.FileIDPersistent != 0
		if st, _ := f.create(t, createMessage{Name: "file.txt", CreateDisposition: openOnly, Contexts: []createContext{back}}, asks); st != statusObjectNameNotFound {
			t.Errorf("%s of %#x is answered %#x, want %#x", back.Name, back.Reconnect.FileIDPersistent, uint32(st), uint32(statusObjectNameNotFound))
		}
	}
	f.Faults.Fail(vfs.OpOpen, vfs.ErrStale)
	if st, _ := f.create(t, createMessage{Name: "file.txt", CreateDisposition: openOnly}, true); st != statusNetworkNameDeleted {
		t.Errorf("a CREATE on a share being removed is answered %#x, want %#x", uint32(st), uint32(statusNetworkNameDeleted))
	}
}

// An open under an oplock follows its user to another machine, and one under a lease
// doesn't, nor to a client that named itself by no ClientGuid, to which no later session
// can come back (RFC 22 §6.4, §16.4). Catches ReconnectMatch.Adopt never set, or set for
// a client that would lose the open for good.
func TestAnOpenFollowsItsUserToAnotherMachine(t *testing.T) {
	for name, tc := range map[string]struct {
		leased, nameless bool
		want             core.Status
	}{
		"an oplock":                       {want: 0},
		"a lease":                         {leased: true, want: statusObjectNameNotFound},
		"an oplock, to a nameless client": {nameless: true, want: statusObjectNameNotFound},
	} {
		t.Run(name, func(t *testing.T) {
			f := newMachine(t)
			level, contexts := uint8(levelBatch), []createContext{asksV2(0, 0, 1)}
			if tc.leased {
				level, contexts = levelLease, append(contexts, leaseOf(9, stateR|stateH))
			}
			st, first := f.create(t, createMessage{Name: "file.txt", CreateDisposition: openOnly, DesiredAccess: readData, RequestedOplockLevel: level, Contexts: contexts}, true)
			if st != 0 {
				t.Fatalf("the CREATE is answered %#x, want a success", uint32(st))
			}
			f.loses(t)
			contexts[0] = backV2(first, 1)
			m := createMessage{Name: "file.txt", CreateDisposition: openOnly, Contexts: contexts}
			home, at := f.call.Client, f.state.Conn.Negotiated.Load()
			info := vfs.ClientInfo{Protocol: vfs.ProtocolSMB, Name: []byte("elsewhere"), Recovery: vfs.RecoverReconnect}
			var err error
			if f.call.Client, _, err = f.Mem.Connect(t.Context(), f.call, info, &vfstest.Callbacks{}); err != nil {
				t.Fatalf("Connect: %v", err)
			}
			if tc.nameless {
				f.state.Conn.Negotiated.Store(sealed())
			}
			if st, _ := f.create(t, m, true); st != tc.want {
				t.Errorf("the reconnect from another client is answered %#x, want %#x", uint32(st), uint32(tc.want))
			}
			if tc.want == 0 {
				return
			}
			f.call.Client = home
			f.state.Conn.Negotiated.Store(at)
			if st, _ := f.create(t, m, true); st != 0 {
				t.Errorf("the open's own reconnect after it is answered %#x, want a success", uint32(st))
			}
		})
	}
}

// Every open on a continuously available share, a directory's too, is write-through on a
// connection given persistent handles, and any other as its CREATE asks (RFC 22 §9.4,
// §16.4). A mode changed since is the one a reconnect finds. Catches a share that
// promises to outlive its server and loses a write it answered, and the CREATE's mode
// put back by a reconnect.
func TestWhichOpensAreWriteThrough(t *testing.T) {
	for name, tc := range map[string]struct {
		available bool
		caps      uint32
		file      string
		options   uint32
		want      bool
	}{
		"as asked":                             {caps: everyCapability, file: "file.txt", options: writeThrough, want: true},
		"as not asked":                         {caps: everyCapability, file: "file.txt"},
		"an available share's":                 {available: true, caps: everyCapability, file: "file.txt", want: true},
		"an available share's directory":       {available: true, caps: everyCapability, file: "d", want: true},
		"an available share's, not persistent": {available: true, caps: everyCapability &^ persistentHandles, file: "file.txt"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newMachine(t)
			f.make(t, "d", vfs.CreateArgs{Kind: vfs.CreateDir})
			f.speaks(0x0311, tc.caps)
			if tc.available {
				f.available(t)
			}
			if st, _ := f.create(t, createMessage{Name: tc.file, CreateDisposition: openOnly, CreateOptions: tc.options}, true); st != 0 {
				t.Fatalf("the CREATE is answered %#x, want a success", uint32(st))
			}
			if asked, open := f.calls.opens[0].WriteThrough, f.state.Current.WriteThrough; asked != tc.want || open != tc.want {
				t.Errorf("the Open asks write-through %t and its entry says %t, want %t", asked, open, tc.want)
			}
		})
	}

	t.Run("changed since", func(t *testing.T) {
		f := newMachine(t)
		m := createMessage{Name: "file.txt", CreateDisposition: openOnly, DesiredAccess: readData | writeData, CreateOptions: writeThrough, RequestedOplockLevel: levelBatch, Contexts: []createContext{asksV2(0, 0, 1)}}
		st, first := f.create(t, m, true)
		if st != 0 {
			t.Fatalf("the CREATE is answered %#x, want a success", uint32(st))
		}
		id := wire.FileID{Persistent: first.FileIDPersistent, Volatile: first.FileIDVolatile}
		if st := f.sets(t, id, setMode, le(uint32(0)), vfs.OpSetAttr); st != 0 {
			t.Fatalf("a mode of 0 is answered %#x, want a success", uint32(st))
		}
		f.loses(t)
		m.Contexts[0] = backV2(first, 1)
		if st, _ := f.create(t, m, true); st != 0 {
			t.Fatalf("the reconnect is answered %#x, want a success", uint32(st))
		}
		if f.state.Current.WriteThrough {
			t.Error("the open taken back is write-through, want the mode it was left in")
		}
	})

	t.Run("a persistent open's, asked away", func(t *testing.T) {
		f := newMachine(t)
		f.available(t)
		st, res := f.create(t, createMessage{Name: "file.txt", CreateDisposition: openOnly, RequestedOplockLevel: levelBatch, Contexts: []createContext{asksV2(0, askPersistent, 1)}}, true)
		if st != 0 || !f.state.Current.Persistent {
			t.Fatalf("the CREATE is answered %#x and its open is entered as %+v, want a persistent one", uint32(st), f.state.Current)
		}
		id := wire.FileID{Persistent: res.FileIDPersistent, Volatile: res.FileIDVolatile}
		if st := f.sets(t, id, setMode, le(uint32(0))); st != 0 {
			t.Fatalf("a mode of 0 is answered %#x, want a success", uint32(st))
		}
		if mode := f.tells(t, id, setMode); !bytes.Equal(mode, le(uint32(writeThrough))) {
			t.Errorf("after a mode of 0 a query answers % x, want write-through still", mode)
		}
	})
}
