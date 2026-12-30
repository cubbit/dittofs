package ops

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest"
)

// The levels of an oplock, the states of a lease and the flags of its context, from
// MS-SMB2 2.2.13, 2.2.13.2.8 and 2.2.14.2.11, not from wire.
const (
	levelNone, levelII, levelExclusive, levelBatch, levelLease = 0x00, 0x01, 0x08, 0x09, 0xFF

	stateR, stateH, stateW            = 0x1, 0x2, 0x4
	flagBreakInProgress, flagParentID = 0x2, 0x4
)

// lease is a lease's context of the first version, as it is sent and answered.
func lease(key byte, state, flags uint32) []byte {
	b := make([]byte, 32)
	b[0] = key
	binary.LittleEndian.PutUint32(b[16:], state)
	binary.LittleEndian.PutUint32(b[20:], flags)
	return b
}

// leaseV2 is one of the second version.
func leaseV2(key byte, state, flags uint32, parent byte, epoch uint16) []byte {
	b := append(lease(key, state, flags), make([]byte, 20)...)
	b[32] = parent
	binary.LittleEndian.PutUint16(b[48:], epoch)
	return b
}

// newMachine is newOpened with no open, on a connection whose client named itself.
func newMachine(t *testing.T) *opened {
	t.Helper()
	f := newOpened(t, 0)
	f.state.Conn.Negotiated.Store(protocol.NewNegotiated(0x0311, protocol.Client{GUID: [16]byte{7}, Capabilities: 0xFFFFFFFF}, []protocol.Cipher{protocol.CipherAES128GCM}, nil))
	return f
}

// caches opens name with level and, where it is not nil, the lease context data, and
// answers the reply's level and its own lease context, nil for none.
func (f *opened) caches(t *testing.T, name string, level uint8, data []byte) (uint8, []byte) {
	t.Helper()
	m := createMessage{Name: name, CreateDisposition: openIf, DesiredAccess: readData, RequestedOplockLevel: level}
	if data != nil {
		m.Contexts = []createContext{{Name: []byte("RqLs"), Data: data}}
	}
	st, res := f.create(t, m, true)
	if st != 0 {
		t.Fatalf("a CREATE of %q was answered %#x, want a success", name, uint32(st))
	}
	if len(res.Contexts) == 0 {
		return res.OplockLevel, nil
	}
	if len(res.Contexts) > 1 || string(res.Contexts[0].Name) != "RqLs" {
		t.Fatalf("the reply has contexts %+v, want a lease's alone", res.Contexts)
	}
	return res.OplockLevel, res.Contexts[0].Data
}

// elsewhere opens name as another machine for access, which it must be granted, or
// must wait for a break where waits.
func (f *opened) elsewhere(t *testing.T, name string, access vfs.Access, waits bool) {
	t.Helper()
	c := f.signedIn()
	id, _, err := f.Mem.Connect(t.Context(), c, vfs.ClientInfo{Protocol: vfs.ProtocolSMB, Name: []byte("elsewhere"), Recovery: vfs.RecoverReconnect}, &vfstest.Callbacks{})
	if err != nil {
		t.Fatal(err)
	}
	c.Client, c.Session = id, vfs.SessionRef{ID: 2}
	h, _, err := f.Mem.Lookup(t.Context(), c, f.Mem.Store.Root, []byte(name))
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.Mem.Open(t.Context(), c, vfs.OpenRequest{H: h, Disposition: vfs.OpenExisting, Access: access})
	if d := (*vfs.Delay)(nil); errors.As(err, &d) != waits || !waits && err != nil {
		t.Fatalf("another machine's open was answered %v, want it to wait: %t", err, waits)
	}
}

// Each oplock level asks its caching and is answered as it, and beside another
// machine's reader the most that an oplock may cache there, Level II, whatever a
// lease would be granted. An oplock's open is found by it, for its break. Catches a
// level mapped to another's caching, a client told it caches writes it may not, and
// an oplock whose break names no file.
func TestOplocksAreGranted(t *testing.T) {
	for name, tc := range map[string]struct {
		level  uint8
		beside bool // another machine's reader
		want   vfs.GrantKind
		answer uint8
	}{
		"none":                             {levelNone, false, vfs.GrantNone, levelNone},
		"Level II":                         {levelII, false, vfs.GrantRead, levelII},
		"exclusive":                        {levelExclusive, false, vfs.GrantRead | vfs.GrantWrite, levelExclusive},
		"batch":                            {levelBatch, false, vfs.GrantRead | vfs.GrantWrite | vfs.GrantHandle, levelBatch},
		"batch, beside a reader":           {levelBatch, true, vfs.GrantRead | vfs.GrantWrite | vfs.GrantHandle, levelII},
		"a level that means nothing":       {0x44, false, vfs.GrantNone, levelNone},
		"a lease's, with none to go by it": {levelLease, false, vfs.GrantNone, levelNone},
	} {
		t.Run(name, func(t *testing.T) {
			f := newMachine(t)
			f.make(t, "f", vfs.CreateArgs{Kind: vfs.CreateRegular})
			if tc.beside {
				f.elsewhere(t, "f", vfs.ReadData, false)
			}
			level, data := f.caches(t, "f", tc.level, nil)
			if level != tc.answer || data != nil {
				t.Errorf("answered level %#x and a lease % x, want %#x and none", level, data, tc.answer)
			}
			if got := f.calls.opens[0]; got.Want != tc.want || got.Lease != (vfs.LeaseKey{}) {
				t.Errorf("the open asked %v under %x, want %v under no key", got.Want, got.Lease, tc.want)
			}
			if open, ok := f.state.Files.Get(f.state.Tree.ID, f.state.Current.ID); !ok || (open.Oplock != vfs.GrantID{}) != (level != levelNone) {
				t.Errorf("the open is kept, %t, with the oplock %v", ok, open.Oplock)
			}
		})
	}
}

// A lease is answered under its key, in its own version, with the states it was
// granted, the epoch one past the one sent, and its parent. One granted nothing is
// answered as well, with no state: beside another machine's writer, or where the
// client asks a caching that no lease has alone. Catches a state mapped to another's
// caching, a client whose lease comes back in a form or with an epoch it drops, one
// told it caches what another machine is writing, and a parent made of the bytes a
// client left in the field.
func TestLeasesAreGranted(t *testing.T) {
	const r, rh, rw, rwh = stateR, stateR | stateH, stateR | stateW, stateR | stateH | stateW
	for name, tc := range map[string]struct {
		ask, want []byte
		beside    bool // another machine's writer
	}{
		"v1, all":                      {ask: lease(9, rwh, 0), want: lease(9, rwh, 0)},
		"v2, all":                      {ask: leaseV2(9, rwh, 0, 0, 5), want: leaseV2(9, rwh, 0, 0, 6)},
		"v2, read":                     {ask: leaseV2(9, r, 0, 0, 0), want: leaseV2(9, r, 0, 0, 1)},
		"v2, read and handle":          {ask: leaseV2(9, rh, 0, 0, 0xFFFF), want: leaseV2(9, rh, 0, 0, 0)},
		"v2, read and write":           {ask: leaseV2(9, rw, 0, 0, 1), want: leaseV2(9, rw, 0, 0, 2)},
		"v2, with a parent":            {ask: leaseV2(9, r, flagParentID, 3, 1), want: leaseV2(9, r, flagParentID, 3, 2)},
		"v2, with a parent not named":  {ask: leaseV2(9, r, 0, 3, 1), want: leaseV2(9, r, 0, 0, 2)},
		"a state that means nothing":   {ask: lease(9, r|0x8, 0), want: lease(9, r, 0)},
		"write alone":                  {ask: lease(9, stateW, 0), want: lease(9, 0, 0)},
		"v1, beside a writer":          {ask: lease(9, rwh, 0), want: lease(9, 0, 0), beside: true},
		"v2, beside a writer":          {ask: leaseV2(9, rwh, flagParentID, 3, 5), want: leaseV2(9, 0, flagParentID, 3, 6), beside: true},
		"no lease: a key of all zeros": {ask: leaseV2(0, rwh, 0, 0, 5)},
	} {
		t.Run(name, func(t *testing.T) {
			f := newMachine(t)
			f.make(t, "f", vfs.CreateArgs{Kind: vfs.CreateRegular})
			if tc.beside {
				f.elsewhere(t, "f", vfs.WriteData, false)
			}
			level, got := f.caches(t, "f", levelLease, tc.ask)
			want := uint8(levelLease)
			if tc.want == nil {
				want = levelNone
			}
			if level != want || !bytes.Equal(got, tc.want) {
				t.Errorf("answered level %#x and\n% x, want %#x and\n% x", level, got, want, tc.want)
			}
			if open, _ := f.state.Files.Get(f.state.Tree.ID, f.state.Current.ID); open.Oplock != (vfs.GrantID{}) {
				t.Errorf("the open of a lease is kept with the oplock %v", open.Oplock)
			}
		})
	}
}

// Under an oplock's level a lease's context asks nothing, and the oplock is granted
// (MS-SMB2 3.3.5.9). Catches a client that asked an oplock and is answered a lease.
func TestALeaseCountsUnderItsLevelAlone(t *testing.T) {
	for _, asked := range []uint8{levelNone, levelBatch} {
		t.Run(fmt.Sprintf("%#x", asked), func(t *testing.T) {
			f := newMachine(t)
			if level, data := f.caches(t, "f", asked, lease(9, stateR, 0)); level != asked || data != nil {
				t.Errorf("answered level %#x and a lease % x, want the level asked and none", level, data)
			}
		})
	}
}

// A session with a client record of its own caches nothing, and neither does a
// directory: each opens, with no caching and no word of a lease (RFC 22 §4.4, §6.2).
// Catches a guest that keeps a file from every other client, two machines of no name
// taken for one, and a client that keeps a directory's listing, whose changes nobody
// tells it.
func TestWhoAndWhatCachesNothing(t *testing.T) {
	for name, set := range map[string]func(t *testing.T, f *opened){
		"a guest's session": func(_ *testing.T, f *opened) { f.state.Session.Kind = protocol.SessionGuest },
		"a machine of no name": func(_ *testing.T, f *opened) {
			f.state.Conn.Negotiated.Store(sealed())
		},
		"a directory": func(t *testing.T, f *opened) { f.make(t, "f", vfs.CreateArgs{Kind: vfs.CreateDir}) },
	} {
		for ask, tc := range map[string]struct {
			level uint8
			data  []byte
		}{
			"a lease": {levelLease, leaseV2(9, stateR|stateH, 0, 0, 1)},
			"oplock":  {levelBatch, nil},
		} {
			t.Run(name+", "+ask, func(t *testing.T) {
				f := newMachine(t)
				set(t, f)
				if level, data := f.caches(t, "f", tc.level, tc.data); level != levelNone || data != nil {
					t.Errorf("answered level %#x and a lease % x, want neither", level, data)
				}
			})
		}
	}
}

// A lease's key is of one file: asked on another it is refused (MS-SMB2 3.3.5.9.8).
// Catches a client whose break of one file drops its cache of another.
func TestALeasesKeyIsOfOneFile(t *testing.T) {
	f := newMachine(t)
	f.caches(t, "f", levelLease, lease(9, stateR, 0))
	m := createMessage{Name: "g", CreateDisposition: openIf, RequestedOplockLevel: levelLease, Contexts: []createContext{{Name: []byte("RqLs"), Data: lease(9, stateR, 0)}}}
	if st, _ := f.create(t, m, true); st != statusInvalidParameter {
		t.Errorf("the key on another file is answered %#x, want %#x", uint32(st), uint32(statusInvalidParameter))
	}
}

// What a later CREATE under a lease's key is answered is the lease as it stands: wider
// where it was widened, with the epoch raised by one and not the one sent, in the
// version of the lease, and while a break is in flight what the client still holds,
// marked so (MS-SMB2 3.3.5.9.8, 3.3.5.9.11). Catches the states asked answered for the
// ones granted, an epoch that makes a client drop a cache it may keep, and one that
// takes a lease in its break for one it may go on using.
func TestALeaseAskedAgain(t *testing.T) {
	const r, rh, rwh = stateR, stateR | stateH, stateR | stateH | stateW
	for name, tc := range map[string]struct {
		first, again, want []byte
		broken             bool // by another machine's reader, before it is asked again
	}{
		"for the same":                {first: leaseV2(9, rh, 0, 0, 1), again: leaseV2(9, rh, 0, 0, 7), want: leaseV2(9, rh, 0, 0, 2)},
		"for less":                    {first: leaseV2(9, rh, 0, 0, 1), again: leaseV2(9, r, 0, 0, 2), want: leaseV2(9, rh, 0, 0, 2)},
		"for more":                    {first: leaseV2(9, r, 0, 0, 1), again: leaseV2(9, rwh, 0, 0, 7), want: leaseV2(9, rwh, 0, 0, 3)},
		"a v2 lease, by a v1 context": {first: leaseV2(9, rh, 0, 0, 1), again: lease(9, rh, 0), want: leaseV2(9, rh, 0, 0, 2)},
		"a v1 lease, by a v2 context": {first: lease(9, rh, 0), again: leaseV2(9, rh, 0, 0, 7), want: lease(9, rh, 0)},
		"a v2 lease in its break":     {first: leaseV2(9, rwh, 0, 0, 1), again: leaseV2(9, rwh, 0, 0, 2), want: leaseV2(9, rwh, flagBreakInProgress, 0, 3), broken: true},
		"one with a parent":           {first: leaseV2(9, rwh, flagParentID, 3, 1), again: leaseV2(9, rwh, flagParentID, 3, 2), want: leaseV2(9, rwh, flagBreakInProgress|flagParentID, 3, 3), broken: true},
		"a v1 lease in its break":     {first: lease(9, rwh, 0), again: lease(9, rwh, 0), want: lease(9, rwh, flagBreakInProgress), broken: true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newMachine(t)
			f.make(t, "f", vfs.CreateArgs{Kind: vfs.CreateRegular})
			f.caches(t, "f", levelLease, tc.first)
			if tc.broken {
				f.elsewhere(t, "f", vfs.ReadData, true)
			}
			if level, got := f.caches(t, "f", levelLease, tc.again); level != levelLease || !bytes.Equal(got, tc.want) {
				t.Errorf("answered level %#x and\n% x, want a lease and\n% x", level, got, tc.want)
			}
		})
	}
}
