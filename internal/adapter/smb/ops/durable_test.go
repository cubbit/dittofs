package ops

import (
	"bytes"
	"cmp"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest"
)

const (
	statusDuplicateObjectID core.Status = 0xC000022A
	statusFileForcedClosed  core.Status = 0xC00000B6

	askPersistent = 0x2 // SMB2_DHANDLE_FLAG_PERSISTENT (MS-SMB2 2.2.13.2.11)

	persistentHandles = 0x10       // SMB2_GLOBAL_CAP_PERSISTENT_HANDLES (MS-SMB2 2.2.3)
	everyCapability   = 0xFFFFFFFF // of a NEGOTIATE
)

// asksV1 and asksV2 are the contexts that ask a durable handle, the second for ms
// milliseconds, under the CreateGuid id.
var asksV1 = createContext{Name: []byte("DHnQ")}

func asksV2(ms, flags uint32, id byte) createContext {
	return createContext{Name: []byte("DH2Q"), DurableV2: durableRequestV2{Timeout: ms, Flags: flags, CreateGUID: [16]byte{id}}}
}

// leaseOf is the context that asks the lease key for state.
func leaseOf(key byte, state uint32) createContext {
	return createContext{Name: []byte("RqLs"), Data: lease(key, state, 0)}
}

// kept is the durable contexts of a reply, "" for none.
func kept(res createResponse) string {
	var out []string
	for _, c := range res.Contexts {
		switch string(c.Name) {
		case "DHnQ":
			out = append(out, "v1")
		case "DH2Q":
			out = append(out, fmt.Sprintf("v2 %d ms, flags %#x", c.DurableV2.Timeout, c.DurableV2.Flags))
		}
	}
	return strings.Join(out, ", ")
}

// speaks has the connection of f's client on dialect d with the capabilities caps.
func (f *opened) speaks(d uint16, caps uint32) {
	f.state.Conn.Negotiated.Store(protocol.NewNegotiated(d, protocol.Client{GUID: [16]byte{7}, Capabilities: caps}, nil, nil))
}

// available has f's share continuously available, and its tree know it.
func (f *opened) available(t *testing.T) {
	t.Helper()
	f.Mem.SMBFlags(t, f.Mem.Store.Share.ID, vfs.SMBContinuouslyAvailable)
	f.state.Tree.Available = true
}

// comesBack ends f's session and reports whether another of its client's reconnects
// to the chain's current open, which asked made.
func (f *opened) comesBack(t *testing.T, asked vfs.OpenRequest) bool {
	t.Helper()
	ref := f.state.Current.Ref
	if _, err := f.Mem.Disconnect(t.Context(), f.call, f.call.Client, f.call.Session, vfs.SessionEnd{}); err != nil {
		t.Fatalf("Disconnect: %v", err)
	}
	next := f.call
	next.Session.ID++
	asked.Reconnect = &ref
	_, err := f.Mem.Open(t.Context(), next, asked)
	return err == nil
}

// What a durable handle is asked of the service for, what the client is told of it,
// and whether the open outlives its session, which is what the client was told and
// nothing else (RFC 22 §6.4). Catches a handle granted without the caching that
// protects it, one the reply hides and the service keeps, a persistent one on a share
// or a connection that has none, a guest's kept for whoever comes next, and a time of
// zero or of days passed on as it was sent.
func TestADurableHandleIsKeptAsTheClientIsTold(t *testing.T) {
	const minute = time.Minute
	guest := func(_ *testing.T, f *opened) { f.state.Session.Kind = protocol.SessionGuest }
	nameless := func(_ *testing.T, f *opened) { f.state.Conn.Negotiated.Store(sealed()) }
	available := func(t *testing.T, f *opened) { f.available(t) }
	for name, tc := range map[string]struct {
		set   func(*testing.T, *opened)
		file  string // "" for f
		level uint8
		lease uint32 // the states asked under levelLease
		ask   createContext
		as    vfs.Durability
		time  time.Duration
		want  string
	}{
		"v1, a batch oplock":                  {level: levelBatch, ask: asksV1, as: vfs.DurabilityDurable, time: minute, want: "v1"},
		"v1, a lease of handles":              {level: levelLease, lease: stateR | stateH, ask: asksV1, as: vfs.DurabilityDurable, time: minute, want: "v1"},
		"v1, a lease of reads":                {level: levelLease, lease: stateR, ask: asksV1, as: vfs.DurabilityDurable, time: minute},
		"v1, an exclusive oplock":             {level: levelExclusive, ask: asksV1, as: vfs.DurabilityDurable, time: minute},
		"v1, no caching":                      {ask: asksV1, as: vfs.DurabilityDurable, time: minute},
		"v1, on 2.1":                          {set: func(_ *testing.T, f *opened) { f.speaks(0x0210, 0) }, level: levelBatch, ask: asksV1, as: vfs.DurabilityDurable, time: minute, want: "v1"},
		"v2, no time":                         {level: levelBatch, ask: asksV2(0, 0, 1), as: vfs.DurabilityDurable, time: minute, want: "v2 60000 ms, flags 0x0"},
		"v2, a time":                          {level: levelBatch, ask: asksV2(1500, 0, 1), as: vfs.DurabilityDurable, time: 1500 * time.Millisecond, want: "v2 1500 ms, flags 0x0"},
		"v2, the longest time":                {level: levelBatch, ask: asksV2(300_000, 0, 1), as: vfs.DurabilityDurable, time: 5 * minute, want: "v2 300000 ms, flags 0x0"},
		"v2, too long a time":                 {level: levelBatch, ask: asksV2(300_001, 0, 1), as: vfs.DurabilityDurable, time: 5 * minute, want: "v2 300000 ms, flags 0x0"},
		"v2, the longest time there is":       {level: levelBatch, ask: asksV2(0xFFFFFFFF, 0, 1), as: vfs.DurabilityDurable, time: 5 * minute, want: "v2 300000 ms, flags 0x0"},
		"v2, no caching":                      {ask: asksV2(0, 0, 1), as: vfs.DurabilityDurable, time: minute},
		"v2, on 2.1":                          {set: func(_ *testing.T, f *opened) { f.speaks(0x0210, 0) }, level: levelBatch, ask: asksV2(0, 0, 1)},
		"persistent":                          {set: available, ask: asksV2(2000, askPersistent, 1), as: vfs.DurabilityPersistent, time: 2 * time.Second, want: "v2 2000 ms, flags 0x2"},
		"persistent, not asked":               {set: available, level: levelBatch, ask: asksV2(0, 0, 1), as: vfs.DurabilityDurable, time: minute, want: "v2 60000 ms, flags 0x0"},
		"persistent, by the other flags":      {set: available, level: levelBatch, ask: asksV2(0, 0xFFFFFFFF&^askPersistent, 1), as: vfs.DurabilityDurable, time: minute, want: "v2 60000 ms, flags 0x0"},
		"persistent, on a plain share":        {level: levelBatch, ask: asksV2(0, askPersistent, 1), as: vfs.DurabilityDurable, time: minute, want: "v2 60000 ms, flags 0x0"},
		"persistent, on a plain share alone":  {ask: asksV2(0, askPersistent, 1), as: vfs.DurabilityDurable, time: minute},
		"persistent, by a client that cannot": {set: func(t *testing.T, f *opened) { f.available(t); f.speaks(0x0311, everyCapability&^persistentHandles) }, level: levelBatch, ask: asksV2(0, askPersistent, 1), as: vfs.DurabilityDurable, time: minute, want: "v2 60000 ms, flags 0x0"},
		"a directory":                         {file: "d", level: levelBatch, ask: asksV2(0, 0, 1), as: vfs.DurabilityDurable, time: minute},
		"a directory, persistent":             {set: available, file: "d", level: levelBatch, ask: asksV2(0, askPersistent, 1), as: vfs.DurabilityPersistent, time: minute},
		"a guest's session, v1":               {set: guest, level: levelBatch, ask: asksV1},
		"a guest's session, v2":               {set: guest, level: levelBatch, ask: asksV2(0, 0, 1)},
		"a machine of no name, v1":            {set: nameless, level: levelBatch, ask: asksV1},
		"a machine of no name, persistent":    {set: func(t *testing.T, f *opened) { f.available(t); nameless(t, f) }, level: levelBatch, ask: asksV2(0, askPersistent, 1)},
	} {
		t.Run(name, func(t *testing.T) {
			f := newMachine(t)
			f.make(t, "f", vfs.CreateArgs{Kind: vfs.CreateRegular})
			f.make(t, "d", vfs.CreateArgs{Kind: vfs.CreateDir})
			if tc.set != nil {
				tc.set(t, f)
			}
			m := createMessage{Name: cmp.Or(tc.file, "f"), CreateDisposition: openIf, DesiredAccess: readData, RequestedOplockLevel: tc.level, Contexts: []createContext{tc.ask}}
			if tc.level == levelLease {
				m.Contexts = append(m.Contexts, leaseOf(9, tc.lease))
			}
			st, res := f.create(t, m, true)
			if st != 0 {
				t.Fatalf("the CREATE is answered %#x, want a success", uint32(st))
			}
			asked := f.calls.opens[0]
			if asked.Durability != tc.as || asked.Timeout != tc.time {
				t.Errorf("the Open asks durability %v for %v, want %v for %v", asked.Durability, asked.Timeout, tc.as, tc.time)
			}
			if got := kept(res); got != tc.want {
				t.Errorf("the client is told %q, want %q", got, tc.want)
			}
			if back := f.comesBack(t, asked); back != (tc.want != "") {
				t.Errorf("the open is there for a reconnect: %t, told %q", back, tc.want)
			}
		})
	}
}

// A persistent handle on a stream is asked as a durable one, since open state keeps
// none (RFC 22 §6.4). The service serves no stream yet, so what it is asked is all
// there is to see. Catches a stream's open that is refused for the flag alone.
func TestAStreamIsAskedNoPersistentHandle(t *testing.T) {
	f := newMachine(t)
	f.available(t)
	f.create(t, createMessage{Name: "file.txt:s", CreateDisposition: openIf, DesiredAccess: readData, RequestedOplockLevel: levelBatch, Contexts: []createContext{asksV2(0, askPersistent, 1)}}, true)
	if asked := f.calls.opens; len(asked) != 1 || asked[0].Durability != vfs.DurabilityDurable {
		t.Errorf("the Opens asked are %+v, want one that is durable", asked)
	}
}

// The fields of RFC 22 §16.4 that the contexts of a durable handle and an app instance
// fill, each from its own bytes, and none on a connection before 3.0. Catches an ID or
// half a version read into another's place, and a 2.1 client served what its dialect
// does not have.
func TestTheDurableContextsReachTheOpen(t *testing.T) {
	guid, id := [16]byte([]byte("the CREATE's own")), [16]byte([]byte("its app instance"))
	contexts := []createContext{
		{Name: []byte("DH2Q"), DurableV2: durableRequestV2{Timeout: 7000, CreateGUID: guid}},
		{Name: []byte(contextAppInstance), Instance: appInstance{ID: id}},
		{Name: []byte(contextAppInstanceVersion), InstanceVersion: appInstanceVersion{High: 3, Low: 8}},
	}
	for dialect, want := range map[uint16]vfs.OpenRequest{
		0x0210: {},
		0x0300: {Durability: vfs.DurabilityDurable, Timeout: 7 * time.Second, CreateID: guid, Instance: vfs.AppInstance{ID: id, Version: [2]uint64{3, 8}}},
	} {
		t.Run(fmt.Sprintf("%#x", dialect), func(t *testing.T) {
			f := newMachine(t)
			f.speaks(dialect, 0)
			if st, _ := f.create(t, createMessage{Name: "file.txt", CreateDisposition: openOnly, Contexts: contexts}, true); st != 0 {
				t.Fatalf("the CREATE is answered %#x, want a success", uint32(st))
			}
			asked := f.calls.opens[0]
			got := vfs.OpenRequest{Durability: asked.Durability, Timeout: asked.Timeout, CreateID: asked.CreateID, Instance: asked.Instance}
			if fmt.Sprint(got) != fmt.Sprint(want) {
				t.Errorf("the Open asks\n%+v, want\n%+v", got, want)
			}
		})
	}
}

// Two CREATEs of an all-zero CreateGuid are two opens, and so is one marked as a
// replay of them (MS-SMB2 3.3.5.9.10). Catches zero taken for an ID, by which the
// second is refused or answered the first.
func TestAnAllZeroCreateGuidNamesNoCreate(t *testing.T) {
	f := newMachine(t)
	seen := map[uint64]bool{}
	for i := range 3 {
		f.call.Channel.Replay = i == 2
		st, res := f.create(t, createMessage{Name: "file.txt", CreateDisposition: openOnly, Contexts: []createContext{asksV2(0, 0, 0)}}, true)
		if st != 0 || seen[res.FileIDPersistent] {
			t.Errorf("the CREATE %d is answered %#x and the FileId %#x, want an open of its own", i, uint32(st), res.FileIDPersistent)
		}
		seen[res.FileIDPersistent] = true
	}
}

// replayed sends m, marked as a replay or not, and answers what create does.
func (f *opened) replayed(t *testing.T, m createMessage, marked bool) (core.Status, createResponse) {
	t.Helper()
	f.call.Channel.Replay = marked
	defer func() { f.call.Channel.Replay = false }()
	return f.create(t, m, true)
}

// A replayed CREATE is answered the open of its first run, whatever its disposition
// and wherever its file went since, with the same FileId and the same action, and the
// bytes written meanwhile stay (RFC 22 §6.5). Catches the flag or the CreateGuid
// dropped, by which the replay empties the file or makes a second open, and a reply
// that tells the client the file it made was there before it.
func TestAReplayedCreateIsAnsweredItsOpen(t *testing.T) {
	const content = "0123456789"
	for name, tc := range map[string]struct {
		file        string
		disposition uint32
	}{
		"made":        {"new", makeNew},
		"overwritten": {"f", overwrite},
		"superseded":  {"f", supersede},
	} {
		t.Run(name, func(t *testing.T) {
			f := newMachine(t)
			f.make(t, "f", vfs.CreateArgs{Kind: vfs.CreateRegular})
			m := createMessage{Name: tc.file, CreateDisposition: tc.disposition, DesiredAccess: readData | writeData, RequestedOplockLevel: levelBatch, Contexts: []createContext{asksV2(0, 0, 1)}}
			st, first := f.create(t, m, true)
			if st != 0 {
				t.Fatalf("the CREATE is answered %#x, want a success", uint32(st))
			}
			if _, err := f.Mem.Write(t.Context(), f.call, f.state.Current.Ref, 0, []byte(content), vfs.Unstable); err != nil {
				t.Fatalf("Write: %v", err)
			}
			root := f.Mem.Store.Root
			if _, err := f.Mem.Rename(t.Context(), f.call, vfs.Target{H: root}, []byte(tc.file), root, []byte("moved"), false); err != nil {
				t.Fatalf("Rename: %v", err)
			}
			for range 2 {
				f.state.Current = nil
				st, again := f.replayed(t, m, true)
				if st != 0 || again.FileIDPersistent != first.FileIDPersistent || again.FileIDVolatile != first.FileIDVolatile || again.CreateAction != first.CreateAction {
					t.Errorf("the replay is answered %#x, the FileId %#x:%#x and the action %d; want success, %#x:%#x and %d", uint32(st),
						again.FileIDPersistent, again.FileIDVolatile, again.CreateAction, first.FileIDPersistent, first.FileIDVolatile, first.CreateAction)
				}
				if again.EndOfFile != uint64(len(content)) || again.OplockLevel != levelBatch || kept(again) != kept(first) || kept(first) == "" {
					t.Errorf("the replay is answered %d bytes, level %#x and %q; want %d, %#x and %q", again.EndOfFile, again.OplockLevel, kept(again), len(content), levelBatch, kept(first))
				}
				if f.state.Current == nil {
					t.Error("the replay leaves the chain no current open")
				}
			}
			if _, there := f.stat(t, tc.file); there {
				t.Errorf("the replay made %q anew", tc.file)
			}
		})
	}
}

// What a CREATE under an open's CreateGuid is refused with where it is no replay of
// that open's, or another's; the open stays, for its own (RFC 22 §6.5). Catches a
// second open made, and one handed to another session, user or lease.
func TestAReplayThatIsNotTheOpensIsRefused(t *testing.T) {
	for name, tc := range map[string]struct {
		edit   func(t *testing.T, f *opened, m *createMessage)
		marked bool
		want   core.Status
	}{
		"not marked":         {func(*testing.T, *opened, *createMessage) {}, false, statusDuplicateObjectID},
		"on another session": {func(_ *testing.T, f *opened, _ *createMessage) { f.call.Session.ID++ }, true, statusDuplicateObjectID},
		"under another key":  {func(_ *testing.T, _ *opened, m *createMessage) { m.Contexts[1] = leaseOf(8, stateR|stateH) }, true, statusAccessDenied},
		"by another user": {func(t *testing.T, f *opened, _ *createMessage) {
			f.call.Identity = adaptertest.OtherUser(t, f.Mem).Identity
		}, true, statusAccessDenied},
		"of no open's CREATE": {func(_ *testing.T, _ *opened, m *createMessage) { m.Contexts[0] = asksV2(0, 0, 2) }, true, statusNameCollision},
	} {
		t.Run(name, func(t *testing.T) {
			f := newMachine(t)
			ask := func() createMessage {
				return createMessage{Name: "new", CreateDisposition: makeNew, RequestedOplockLevel: levelLease, Contexts: []createContext{asksV2(0, 0, 1), leaseOf(9, stateR|stateH)}}
			}
			st, first := f.create(t, ask(), true)
			if st != 0 {
				t.Fatalf("the CREATE is answered %#x, want a success", uint32(st))
			}
			own, m := f.call, ask()
			tc.edit(t, f, &m)
			if st, _ := f.replayed(t, m, tc.marked); st != tc.want {
				t.Errorf("it is answered %#x, want %#x", uint32(st), uint32(tc.want))
			}
			f.call = own
			if st, again := f.replayed(t, ask(), true); st != 0 || again.FileIDPersistent != first.FileIDPersistent {
				t.Errorf("the open's own replay is then answered %#x and the FileId %#x, want its open", uint32(st), again.FileIDPersistent)
			}
		})
	}
}

// What a replay that asks another caching than its first run is told of the open's,
// which keeps what it has: under an oplock the lower level of the two, and no durable
// handle below a batch one that is not persistent, and under a lease the lease (RFC 22
// §6.4, §6.5). Catches the level held or the one asked answered as it is, the time of
// the replay for the open's, and an open downgraded by what its replay asks.
func TestAReplayThatAsksOtherCaching(t *testing.T) {
	const v2 = "v2 60000 ms, flags 0x0"
	rh := leaseOf(9, stateR|stateH)
	batch := createMessage{RequestedOplockLevel: levelBatch, Contexts: []createContext{asksV2(0, 0, 1)}}
	leased := createMessage{RequestedOplockLevel: levelLease, Contexts: []createContext{asksV2(0, 0, 1), rh}}
	for name, tc := range map[string]struct {
		available bool
		first     createMessage
		level     uint8
		contexts  []createContext
		answered  uint8
		lease     []byte
		want      string
	}{
		"batch, for none":                {first: batch, level: levelNone, contexts: batch.Contexts, answered: levelNone},
		"batch, for level II":            {first: batch, level: levelII, contexts: batch.Contexts, answered: levelII},
		"batch, for exclusive":           {first: batch, level: levelExclusive, contexts: batch.Contexts, answered: levelExclusive},
		"batch, for another time":        {first: batch, level: levelBatch, contexts: []createContext{asksV2(5000, 0, 1)}, answered: levelBatch, want: v2},
		"level II, for batch":            {first: createMessage{RequestedOplockLevel: levelII, Contexts: batch.Contexts}, level: levelBatch, contexts: batch.Contexts, answered: levelII},
		"persistent, for none":           {available: true, first: createMessage{RequestedOplockLevel: levelBatch, Contexts: []createContext{asksV2(0, askPersistent, 1)}}, level: levelNone, contexts: []createContext{asksV2(0, askPersistent, 1)}, answered: levelNone, want: "v2 60000 ms, flags 0x2"},
		"a lease, for the same":          {first: leased, level: levelLease, contexts: leased.Contexts, answered: levelLease, lease: rh.Data, want: v2},
		"a lease, for an oplock of none": {first: leased, level: levelNone, contexts: batch.Contexts, answered: levelLease, lease: rh.Data, want: v2},
		"a lease, for a batch oplock":    {first: leased, level: levelBatch, contexts: batch.Contexts, answered: levelLease, lease: rh.Data, want: v2},
	} {
		t.Run(name, func(t *testing.T) {
			f := newMachine(t)
			if tc.available {
				f.available(t)
			}
			tc.first.Name, tc.first.CreateDisposition, tc.first.DesiredAccess = "file.txt", openOnly, readData
			st, res := f.create(t, tc.first, true)
			if st != 0 {
				t.Fatalf("the CREATE is answered %#x, want a success", uint32(st))
			}
			asked, durable := f.calls.opens[0], kept(res) != ""
			again := tc.first
			again.RequestedOplockLevel, again.Contexts = tc.level, tc.contexts
			st, res = f.replayed(t, again, true)
			var held []byte
			for _, c := range res.Contexts {
				if string(c.Name) == "RqLs" {
					held = c.Data
				}
			}
			if st != 0 || res.OplockLevel != tc.answered || !bytes.Equal(held, tc.lease) || kept(res) != tc.want {
				t.Errorf("the replay is answered %#x, level %#x, a lease % x and %q; want success, %#x, % x and %q", uint32(st), res.OplockLevel, held, kept(res), tc.answered, tc.lease, tc.want)
			}
			if back := f.comesBack(t, asked); back != durable {
				t.Errorf("after it the open is there for a reconnect: %t, want %t, as before it", back, durable)
			}
		})
	}
}

// A replay whose first run's reply never entered its open in the session's table, as
// one that comes ahead of it, enters it, and one more is answered the same FileId.
// Where the tree is gone the replay is refused and leaves the open, which is its first
// run's to close. Catches a replay that names an open the table lacks, and one that
// closes it under the first run.
func TestAReplayAheadOfItsFirstRun(t *testing.T) {
	m := createMessage{Name: "file.txt", CreateDisposition: openOnly, DesiredAccess: readData, RequestedOplockLevel: levelBatch, Contexts: []createContext{asksV2(0, 0, 1)}}
	for _, gone := range []bool{false, true} {
		t.Run(fmt.Sprintf("tree gone %t", gone), func(t *testing.T) {
			f := newMachine(t)
			first, err := f.Mem.Open(t.Context(), f.call, vfs.OpenRequest{
				Dir: f.Mem.Store.Root, Name: []byte("file.txt"), Disposition: vfs.OpenExisting, Access: vfs.ReadData,
				Want: allCaching, Durability: vfs.DurabilityDurable, Timeout: time.Minute, CreateID: [16]byte{1},
			})
			if err != nil {
				t.Fatal(err)
			}
			if gone {
				f.state.Files.RemoveTree(f.state.Tree.ID)
				if st, _ := f.replayed(t, m, true); st != statusNetworkNameDeleted {
					t.Errorf("the replay on a tree that is gone is answered %#x, want %#x", uint32(st), uint32(statusNetworkNameDeleted))
				}
				if _, err := f.Mem.Close(t.Context(), f.call, first.Ref, vfs.Seqs{}); err != nil {
					t.Errorf("its first run finds the open closed: %v", err)
				}
				return
			}
			st, res := f.replayed(t, m, true)
			if st != 0 || f.state.Current == nil || f.state.Current.Ref.Open != first.Ref.Open {
				t.Fatalf("the replay is answered %#x with the open %+v, want its first run's", uint32(st), f.state.Current)
			}
			if st, again := f.replayed(t, m, true); st != 0 || again.FileIDPersistent != res.FileIDPersistent {
				t.Errorf("one more is answered %#x and the FileId %#x, want %#x", uint32(st), again.FileIDPersistent, res.FileIDPersistent)
			}
		})
	}
}

// Such a replay that asks an oplock, for an open under a lease, enters the open with its
// lease's key. Catches a break of the lease that finds no open of the session and is
// never sent.
func TestAReplayAheadEntersItsLease(t *testing.T) {
	f := newMachine(t)
	if _, err := f.Mem.Open(t.Context(), f.call, vfs.OpenRequest{
		Dir: f.Mem.Store.Root, Name: []byte("file.txt"), Disposition: vfs.OpenExisting, Access: vfs.ReadData,
		Lease: vfs.LeaseKey{9}, Want: allCaching, Durability: vfs.DurabilityDurable, Timeout: time.Minute, CreateID: [16]byte{1},
	}); err != nil {
		t.Fatal(err)
	}
	st, _ := f.replayed(t, createMessage{Name: "file.txt", CreateDisposition: openOnly, DesiredAccess: readData, RequestedOplockLevel: levelBatch, Contexts: []createContext{asksV2(0, 0, 1)}}, true)
	if st != 0 || f.state.Current == nil || f.state.Current.Lease != (vfs.LeaseKey{9}) || f.state.Current.Oplock != (vfs.GrantID{}) {
		t.Errorf("the replay is answered %#x with the open %+v, want one under the lease and no oplock", uint32(st), f.state.Current)
	}
}

// Whether a CREATE that names the app instance of another machine's open closes it,
// by the two versions, and that its own machine's open, or one no name of whose
// machine it knows, it leaves (RFC 22 §6.4). Catches a version compared by its low half
// first or not at all, its refusal answered as a sharing violation, and two machines
// of no name closing each other's opens.
func TestAnAppInstanceTakesOverItsOpen(t *testing.T) {
	version := func(high, low uint64) *[2]uint64 { return &[2]uint64{high, low} }
	for name, tc := range map[string]struct {
		held, sent *[2]uint64 // the open's version and the CREATE's, nil for none
		same       bool       // the open is of the CREATE's own machine
		set        func(*opened)
		want       core.Status
		closed     bool
	}{
		"a higher version":      {held: version(1, 5), sent: version(1, 6), closed: true},
		"higher by its high":    {held: version(1, 5), sent: version(2, 0), closed: true},
		"the same version":      {held: version(1, 5), sent: version(1, 5), want: statusFileForcedClosed},
		"a lower version":       {held: version(1, 5), sent: version(0, 9), want: statusFileForcedClosed},
		"no version, over one":  {held: version(1, 5), want: statusFileForcedClosed},
		"a version, over none":  {sent: version(0, 1), closed: true},
		"no version, over none": {closed: true},
		"its own machine's":     {held: version(1, 5), sent: version(0, 9), same: true},
		"by a machine of none":  {sent: version(9, 9), set: func(f *opened) { f.state.Conn.Negotiated.Store(sealed()) }},
		"by a guest":            {sent: version(9, 9), set: func(f *opened) { f.state.Session.Kind = protocol.SessionGuest }},
	} {
		t.Run(name, func(t *testing.T) {
			f := newMachine(t)
			h := f.make(t, "f", vfs.CreateArgs{Kind: vfs.CreateRegular})
			if tc.set != nil {
				tc.set(f)
			}
			holder := f.call
			if !tc.same {
				var err error
				holder.Client, _, err = f.Mem.Connect(t.Context(), f.call, vfs.ClientInfo{Protocol: vfs.ProtocolSMB, Name: []byte("elsewhere"), Recovery: vfs.RecoverReconnect}, &vfstest.Callbacks{})
				if err != nil {
					t.Fatal(err)
				}
			}
			instance := vfs.AppInstance{ID: [16]byte{4}}
			contexts := []createContext{asksV2(0, 0, 1), {Name: []byte(contextAppInstance), Instance: appInstance{ID: instance.ID}}}
			if tc.held != nil {
				instance.Version = *tc.held
			}
			if tc.sent != nil {
				contexts = append(contexts, createContext{Name: []byte(contextAppInstanceVersion), InstanceVersion: appInstanceVersion{High: tc.sent[0], Low: tc.sent[1]}})
			}
			first, err := f.Mem.Open(t.Context(), holder, vfs.OpenRequest{H: h, Disposition: vfs.OpenExisting, Access: vfs.ReadData, CreateID: [16]byte{3}, Instance: instance})
			if err != nil {
				t.Fatal(err)
			}
			if st, _ := f.create(t, createMessage{Name: "f", CreateDisposition: openOnly, DesiredAccess: readData, Contexts: contexts}, true); st != tc.want {
				t.Errorf("the CREATE is answered %#x, want %#x", uint32(st), uint32(tc.want))
			}
			if _, err := f.Mem.Close(t.Context(), holder, first.Ref, vfs.Seqs{}); (err != nil) != tc.closed {
				t.Errorf("the open is then closed with %v, want it gone: %t", err, tc.closed)
			}
		})
	}
}

// A LOCK of a durable handle of the second version may be replayed, and one of any
// other open may not (MS-SMB2 3.3.5.14). Catches the mark left off, by which a lock
// sent twice is taken twice, and one put on an open that keeps no sequence.
func TestWhichOpensLocksAreReplayed(t *testing.T) {
	for name, tc := range map[string]struct {
		level uint8
		ask   []createContext
		want  bool
	}{
		"v2":                  {levelBatch, []createContext{asksV2(0, 0, 1)}, true},
		"v2, granted nothing": {levelNone, []createContext{asksV2(0, 0, 1)}, false},
		"v1":                  {levelBatch, []createContext{asksV1}, false},
		"no durable handle":   {levelBatch, nil, false},
	} {
		t.Run(name, func(t *testing.T) {
			f := newMachine(t)
			if st, _ := f.create(t, createMessage{Name: "file.txt", CreateDisposition: openOnly, DesiredAccess: readData, RequestedOplockLevel: tc.level, Contexts: tc.ask}, true); st != 0 {
				t.Fatalf("the CREATE is answered %#x, want a success", uint32(st))
			}
			if got := f.state.Current.LockReplay; got != tc.want {
				t.Errorf("its locks may be replayed: %t, want %t", got, tc.want)
			}
		})
	}
}
