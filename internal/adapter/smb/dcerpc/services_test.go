package dcerpc_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/oiweiwei/go-msrpc/msrpc/dtyp"
	srvs "github.com/oiweiwei/go-msrpc/msrpc/srvs/srvsvc/v3"
	wkst "github.com/oiweiwei/go-msrpc/msrpc/wkst/wkssvc/v1"
	"github.com/oiweiwei/go-msrpc/ndr"

	"github.com/cubbit/dittofs/internal/adapter/smb/dcerpc"
	"github.com/cubbit/dittofs/internal/adapter/smb/dcerpc/srvsvc"
	"github.com/cubbit/dittofs/internal/adapter/smb/dcerpc/wkssvc"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest/memory"
)

// The server and the workstation service, called over a pipe as a client
// does. Their requests and replies are written and read by go-msrpc, whose
// codecs are generated from the interfaces' definitions, and which reads
// Samba's captured replies in the same tests: a field missing or out of place
// here is not one it was told of.

// The opnums, from the specifications.
const (
	opEnum, opShare, opServer = 15, 16, 21
	opWorkstation             = 0
)

// The statuses (MS-ERREF 2.2).
const (
	success, accessDenied, invalidParameter, invalidLevel, moreData, internalError, noSuchShare = 0, 5, 87, 124, 234, 1359, 2310
)

const unlimited = 1<<32 - 1 // MAX_PREFERRED_LENGTH, and unlimited uses

// Where a PDU's fields lie (C706 12.6).
const (
	typeAt, flagsAt, lengthAt, stubAt = 2, 3, 8, 24
	typeRequest, typeResponse         = 0, 2
	typeFault, typeBind, typeBindAck  = 3, 11, 12
)

var le = binary.LittleEndian

// client is a client's hold on a pipe it bound.
type client struct {
	t testing.TB
	*dcerpc.Endpoint
	call vfs.Call
}

func pduOf(ptype byte, body []byte) []byte {
	b := []byte{5, 0, ptype, 3, 0x10, 0, 0, 0}
	b = le.AppendUint16(b, uint16(16+len(body)))
	return append(append(b, 0, 0, 7, 0, 0, 0), body...)
}

// dial binds a client calling as c to a pipe of i on a connection of its own.
func dial(t testing.TB, i dcerpc.Interface, c vfs.Call) client {
	t.Helper()
	return dialAs(t, i, c, dcerpc.Client{})
}

// dialAs is dial for the client who, but for its pool.
func dialAs(t testing.TB, i dcerpc.Interface, c vfs.Call, who dcerpc.Client) client {
	t.Helper()
	who.Pool = resources.NewBudget("connection", 64<<20)
	e, err := new(dcerpc.Pipes).Open(i, who)
	if err != nil {
		t.Fatal(err)
	}
	p := client{t, e, c}
	body := []byte{0xb8, 0x10, 0xb8, 0x10, 0, 0, 0, 0, 1, 0, 0, 0, 0, 0, 1, 0}
	body = le.AppendUint32(body, i.ID.D1)
	body = le.AppendUint16(le.AppendUint16(body, i.ID.D2), i.ID.D3)
	body = append(body, i.ID.D4[:]...)
	body = le.AppendUint16(le.AppendUint16(body, i.Major), i.Minor)
	body = append(body, 0x04, 0x5d, 0x88, 0x8a, 0xeb, 0x1c, 0xc9, 0x11, 0x9f, 0xe8, 0x08, 0x00, 0x2b, 0x10, 0x48, 0x60, 2, 0, 0, 0)
	p.write(pduOf(typeBind, body))
	if got := p.drain(); len(got) == 0 || got[typeAt] != typeBindAck {
		t.Fatalf("a bind to %s is answered %x, want a bind_ack", i.Pipe, got)
	}
	return p
}

func (p client) write(b []byte) {
	p.t.Helper()
	if err := p.Write(p.t.Context(), p.call, b); err != nil {
		p.t.Fatalf("a write of %d bytes: %v", len(b), err)
	}
}

func (p client) drain() []byte {
	_, left := p.Read(nil)
	b := make([]byte, left)
	p.Read(b)
	return b
}

// ask sends a request and leaves its answer on the pipe.
func (p client) ask(opnum uint16, stub []byte) {
	p.t.Helper()
	p.write(requestOf(opnum, stub))
}

// requestOf is a request to call opnum with stub.
func requestOf(opnum uint16, stub []byte) []byte {
	b := append(le.AppendUint32(nil, uint32(len(stub))), 0, 0)
	return pduOf(typeRequest, append(le.AppendUint16(b, opnum), stub...))
}

// answer is one call's: its response's stub, or its fault's status.
type answer struct {
	stub  []byte
	fault uint32
}

// answers are those a pipe answered, each response's fragments joined.
func answers(t testing.TB, answered []byte) []answer {
	t.Helper()
	var all []answer
	for len(answered) > 0 {
		pdu := answered[:le.Uint16(answered[lengthAt:])]
		answered = answered[len(pdu):]
		if pdu[flagsAt]&1 != 0 {
			all = append(all, answer{})
		}
		switch a := &all[len(all)-1]; pdu[typeAt] {
		case typeResponse:
			a.stub = append(a.stub, pdu[stubAt:]...)
		case typeFault:
			a.fault = le.Uint32(pdu[stubAt:])
		default:
			t.Fatalf("answered a PDU of type %d", pdu[typeAt])
		}
	}
	return all
}

// stub is the one answer answered holds.
func stub(t testing.TB, answered []byte) (stub []byte, fault uint32) {
	t.Helper()
	all := answers(t, answered)
	if len(all) != 1 {
		t.Fatalf("%d answers to one call", len(all))
	}
	return all[0].stub, all[0].fault
}

// exchange makes the call opnum of q and reads its response into reply.
func (p client) exchange(opnum uint16, q ndr.Marshaler, reply ndr.Unmarshaler) {
	p.t.Helper()
	b, err := ndr.Marshal(q)
	if err != nil {
		p.t.Fatal(err)
	}
	p.ask(opnum, b)
	p.receive(reply)
}

func (p client) receive(reply ndr.Unmarshaler) {
	p.t.Helper()
	got, fault := stub(p.t, p.drain())
	if fault != 0 {
		p.t.Fatalf("answered the fault %#x, want a response", fault)
	}
	decode(p.t, got, reply)
}

func decode(t testing.TB, b []byte, reply ndr.Unmarshaler) {
	t.Helper()
	if err := ndr.Unmarshal(b, reply); err != nil {
		t.Fatalf("%x does not decode: %v", b, err)
	}
}

func show(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprintf("%#v", v)
	}
	return string(b)
}

func same(t testing.TB, what string, got, want any) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Errorf("%s answered\n  %s\nwant\n  %s", what, show(got), show(want))
	}
}

// captured is the stub of the RPC call or response the capture corpus's
// file name carries: the message ends with it, and its PDU states its length.
func captured(t testing.TB, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "wire", "testdata", "golden", "samba-tree-"+name+".hex"))
	if err != nil {
		t.Fatal(err)
	}
	var digits strings.Builder
	for line := range strings.Lines(string(data)) {
		line, _, _ = strings.Cut(line, "#")
		digits.WriteString(strings.Join(strings.Fields(line), ""))
	}
	b, err := hex.DecodeString(digits.String())
	if err != nil {
		t.Fatal(err)
	}
	const headerLen, requestLen, replyLen = 64, 56, 48 // the header and an IOCTL's fields (MS-SMB2 2.2.1.2, 2.2.31, 2.2.32)
	at := headerLen + replyLen
	if strings.HasSuffix(name, "-request") {
		at = headerLen + requestLen
	}
	if pdu := b[at:]; int(le.Uint16(pdu[lengthAt:])) == len(pdu) {
		return pdu[stubAt:]
	}
	t.Fatalf("%s: no RPC message ends it", name)
	return nil
}

// signedIn is the caller of a session with a key, and keyless that of a null
// or a guest session, which are one to the service.
func signedIn(s *memory.Service) vfs.Call {
	c := s.Admin()
	c.Caps = vfs.SMBCaps
	return c
}

func keyless(s *memory.Service) vfs.Call {
	c := signedIn(s)
	c.Identity = vfs.Identity{Client: c.Identity.Client}
	return c
}

// serving is a service named REF whose only shares are names, open to every
// caller, one that proved nothing included.
func serving(t *testing.T, names ...string) (*memory.Service, []vfs.ShareID) {
	t.Helper()
	s := memory.New(t)
	s.RemoveShare(t, s.Store.Share.ID)
	s.RenameServer(t, "REF")
	var ids []vfs.ShareID
	for i, name := range names {
		id, _ := s.AddShare(t, name, fmt.Sprintf("/share-%d", i))
		s.Admit(t, id, memory.Policy{})
		s.GrantEveryone(t, id)
		ids = append(ids, id)
	}
	return s, ids
}

// unnumbered is a stub with the referent ID of each pointer, which its writer
// makes up, made the same: Samba's and this server's all lie in one page.
func unnumbered(stub []byte) []byte {
	b := slices.Clone(stub)
	for at := 0; at+4 <= len(b); at += 4 {
		if v := le.Uint32(b[at:]); v>>8 == 0x00020000>>8 {
			le.PutUint32(b[at:], 0x00020000)
		}
	}
	return b
}

func enumAt(level uint32) *srvs.ShareEnumRequest {
	q := &srvs.ShareEnumRequest{ServerName: "nas", Info: &srvs.ShareEnum{Level: level, ShareInfo: &srvs.ShareEnumUnion{}}, PreferredMaximumLength: unlimited}
	switch level {
	case 0:
		q.Info.ShareInfo.Value = &srvs.ShareEnumUnion_Level0{Level0: &srvs.ShareInfo0Container{}}
	case 1:
		q.Info.ShareInfo.Value = &srvs.ShareEnumUnion_Level1{Level1: &srvs.ShareInfo1Container{}}
	case 2:
		q.Info.ShareInfo.Value = &srvs.ShareEnumUnion_Level2{Level2: &srvs.ShareInfo2Container{}}
	case 501:
		q.Info.ShareInfo.Value = &srvs.ShareEnumUnion_Level501{Level501: &srvs.ShareInfo501Container{}}
	case 502:
		q.Info.ShareInfo.Value = &srvs.ShareEnumUnion_Level502{Level502: &srvs.ShareInfo502Container{}}
	}
	return q
}

// listed is the names of the shares an enumeration answered, at any level.
func listed(t testing.TB, r *srvs.ShareEnumResponse) []string {
	t.Helper()
	var names []string
	switch c := r.Info.ShareInfo.GetValue().(type) {
	case *srvs.ShareInfo0Container:
		for _, sh := range c.Buffer {
			names = append(names, sh.NetworkName)
		}
	case *srvs.ShareInfo1Container:
		for _, sh := range c.Buffer {
			names = append(names, sh.NetworkName)
		}
	case *srvs.ShareInfo2Container:
		for _, sh := range c.Buffer {
			names = append(names, sh.NetworkName)
		}
	case *srvs.ShareInfo501Container:
		for _, sh := range c.Buffer {
			names = append(names, sh.NetworkName)
		}
	default:
		t.Fatalf("an enumeration answered %T", c)
	}
	return names
}

// Samba's client asks and is answered what Samba answered it, but for what the
// two servers state differently: this one lists no IPC$, shows no path, counts
// no users, has no comment, and is joined to no domain.
func TestCapturedCallsAreAnsweredAsSambaDoes(t *testing.T) {
	s, _ := serving(t, "profiles")
	server, workstation := dial(t, srvsvc.New(s), signedIn(s)), dial(t, wkssvc.New(s), signedIn(s))
	for _, c := range []struct {
		name  string
		p     client
		opnum uint16
		got   ndr.Unmarshaler
		want  ndr.Unmarshaler
		edit  func(any) // what Samba answered, made what this server states
	}{
		{"enumshares", server, opEnum, &srvs.ShareEnumResponse{}, &srvs.ShareEnumResponse{}, func(v any) {
			r := v.(*srvs.ShareEnumResponse)
			c := r.Info.ShareInfo.GetValue().(*srvs.ShareInfo1Container)
			c.Buffer, c.EntriesRead, r.TotalEntries = c.Buffer[:1], 1, 1
		}},
		{"enumshares-rpc", server, opEnum, &srvs.ShareEnumResponse{}, &srvs.ShareEnumResponse{}, func(v any) {
			r := v.(*srvs.ShareEnumResponse)
			c := r.Info.ShareInfo.GetValue().(*srvs.ShareInfo2Container)
			c.Buffer, c.EntriesRead, r.TotalEntries = c.Buffer[:1], 1, 1
			c.Buffer[0].Path, c.Buffer[0].CurrentUses = "", 0
		}},
		{"enumshares0", server, opEnum, &srvs.ShareEnumResponse{}, &srvs.ShareEnumResponse{}, func(v any) {
			r := v.(*srvs.ShareEnumResponse)
			c := r.Info.ShareInfo.GetValue().(*srvs.ShareInfo0Container)
			c.Buffer, c.EntriesRead, r.TotalEntries = c.Buffer[:1], 1, 1
		}},
		{"enumshares501", server, opEnum, &srvs.ShareEnumResponse{}, &srvs.ShareEnumResponse{}, func(v any) {
			r := v.(*srvs.ShareEnumResponse)
			c := r.Info.ShareInfo.GetValue().(*srvs.ShareInfo501Container)
			c.Buffer, c.EntriesRead, r.TotalEntries = c.Buffer[:1], 1, 1
		}},
		{"shareinfo0", server, opShare, &srvs.ShareGetInfoResponse{}, &srvs.ShareGetInfoResponse{}, nil},
		{"shareinfo1", server, opShare, &srvs.ShareGetInfoResponse{}, &srvs.ShareGetInfoResponse{}, nil},
		{"shareinfo2", server, opShare, &srvs.ShareGetInfoResponse{}, &srvs.ShareGetInfoResponse{}, func(v any) {
			sh := v.(*srvs.ShareGetInfoResponse).Info.GetValue().(*srvs.ShareInfo2)
			sh.Path, sh.CurrentUses = "", 0
		}},
		{"shareinfo501", server, opShare, &srvs.ShareGetInfoResponse{}, &srvs.ShareGetInfoResponse{}, nil},
		{"shareinfo1005", server, opShare, &srvs.ShareGetInfoResponse{}, &srvs.ShareGetInfoResponse{}, nil},
		{"srvinfo", server, opServer, &srvs.GetInfoResponse{}, &srvs.GetInfoResponse{}, func(v any) {
			i := v.(*srvs.GetInfoResponse).Info.GetValue().(*dtyp.ServerInfo101)
			i.Comment, i.VersionType = "", 0x9003 // a workstation and a server, of NT
		}},
		{"srvinfo100", server, opServer, &srvs.GetInfoResponse{}, &srvs.GetInfoResponse{}, nil},
		{"wkstainfo100", workstation, opWorkstation, &wkst.GetInfoResponse{}, &wkst.GetInfoResponse{}, func(v any) {
			v.(*wkst.GetInfoResponse).WorkstationInfo.GetValue().(*wkst.WorkstationInfo100).LANGroup = "REF"
		}},
		{"wkstainfo101", workstation, opWorkstation, &wkst.GetInfoResponse{}, &wkst.GetInfoResponse{}, func(v any) {
			v.(*wkst.GetInfoResponse).WorkstationInfo.GetValue().(*wkst.WorkstationInfo101).LANGroup = "REF"
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			c.p.t = t
			c.p.ask(c.opnum, captured(t, c.name+"-request"))
			got, fault := stub(t, c.p.drain())
			if fault != 0 {
				t.Fatalf("answered the fault %#x", fault)
			}
			samba := captured(t, c.name+"-reply")
			if c.edit == nil && !slices.Equal(unnumbered(got), unnumbered(samba)) {
				t.Errorf("answered\n  %x\nwant Samba's\n  %x", got, samba)
			}
			decode(t, got, c.got)
			decode(t, samba, c.want)
			if c.edit != nil {
				c.edit(c.want)
			}
			same(t, c.name, c.got, c.want)
		})
	}
}

// The levels that list no more than names and flags, of two shares, and the flags,
// which the share of the capture did not set.
func TestSharesAtEveryLevel(t *testing.T) {
	s, ids := serving(t, "plain", "listed")
	s.SMBFlags(t, ids[1], vfs.SMBAccessBasedEnumeration)
	p := dial(t, srvsvc.New(s), signedIn(s))
	const byAccess = 0x800 // SHI1005_FLAGS_ACCESS_BASED_DIRECTORY_ENUM

	for _, c := range []struct {
		level uint32
		want  any
	}{
		{0, &srvs.ShareInfo0Container{EntriesRead: 2, Buffer: []*srvs.ShareInfo0{{NetworkName: "listed"}, {NetworkName: "plain"}}}},
		{501, &srvs.ShareInfo501Container{EntriesRead: 2, Buffer: []*srvs.ShareInfo501{{NetworkName: "listed", Flags: byAccess}, {NetworkName: "plain"}}}},
	} {
		var got srvs.ShareEnumResponse
		p.exchange(opEnum, enumAt(c.level), &got)
		if got.Return != success || got.TotalEntries != 2 || got.Resume != 0 {
			t.Errorf("an enumeration at %d: status %d, %d entries in all, resume handle %d; want 0, 2, 0", c.level, got.Return, got.TotalEntries, got.Resume)
		}
		same(t, fmt.Sprintf("an enumeration at %d", c.level), got.Info.ShareInfo.GetValue(), c.want)
	}
	for _, c := range []struct {
		level uint32
		name  string
		want  any
	}{
		{0, "plain", &srvs.ShareInfo0{NetworkName: "plain"}},
		{501, "plain", &srvs.ShareInfo501{NetworkName: "plain"}},
		{501, "listed", &srvs.ShareInfo501{NetworkName: "listed", Flags: byAccess}},
		{1005, "plain", &srvs.ShareInfo1005{}},
		{1005, "listed", &srvs.ShareInfo1005{Flags: byAccess}},
	} {
		var got srvs.ShareGetInfoResponse
		p.exchange(opShare, &srvs.ShareGetInfoRequest{NetName: c.name, Level: c.level}, &got)
		if got.Return != success {
			t.Errorf("%s at %d: status %d, want 0", c.name, c.level, got.Return)
		}
		same(t, fmt.Sprintf("%s at %d", c.name, c.level), got.Info.GetValue(), c.want)
	}
	var got srvs.GetInfoResponse
	p.exchange(opServer, &srvs.GetInfoRequest{Level: 100}, &got)
	same(t, "the server at 100", got.Info.GetValue(), &dtyp.ServerInfo100{PlatformID: 500, Name: "REF"})
}

// A share the caller is not listed is as unknown by its name as one that does
// not exist, and a listed one is found in any case, as the shares are at each
// call.
func TestAShareNotListedIsUnknownByName(t *testing.T) {
	s, ids := serving(t, "Open", "hidden$", "refused")
	s.Admit(t, ids[2], memory.Policy{Clients: []netip.Prefix{netip.MustParsePrefix("203.0.113.0/24")}})
	p := dial(t, srvsvc.New(s), signedIn(s))

	var all srvs.ShareEnumResponse
	p.exchange(opEnum, enumAt(1), &all)
	same(t, "an enumeration", listed(t, &all), []string{"Open"})

	for name, want := range map[string]uint32{"Open": success, "oPEN": success, "hidden$": noSuchShare, "refused": noSuchShare, "absent": noSuchShare, "IPC$": noSuchShare} {
		var got srvs.ShareGetInfoResponse
		p.exchange(opShare, &srvs.ShareGetInfoRequest{NetName: name, Level: 1}, &got)
		if got.Return != want {
			t.Errorf("share %q: status %d, want %d", name, got.Return, want)
		}
		if sh, _ := got.Info.GetValue().(*srvs.ShareInfo1); want == success && (sh == nil || sh.NetworkName != "Open") || want != success && sh != nil {
			t.Errorf("share %q answered %s with status %d", name, show(sh), got.Return)
		}
	}

	// A share that starts refusing the caller is gone from both on the same pipe.
	s.Admit(t, ids[0], memory.Policy{Clients: []netip.Prefix{netip.MustParsePrefix("203.0.113.0/24")}})
	all = srvs.ShareEnumResponse{}
	p.exchange(opEnum, enumAt(1), &all)
	same(t, "an enumeration after the policy changed", listed(t, &all), []string(nil))
	var got srvs.ShareGetInfoResponse
	p.exchange(opShare, &srvs.ShareGetInfoRequest{NetName: "Open", Level: 1}, &got)
	if got.Return != noSuchShare {
		t.Errorf("a share that now refuses the caller: status %d, want %d", got.Return, noSuchShare)
	}
}

// Each of two shares the index tells apart answers for itself.
func TestSharesTheIndexTellsApart(t *testing.T) {
	names := []string{"sales", "\u017fales"} // a long s, which the index's fold keeps apart from s
	s, _ := serving(t, names...)
	p := dial(t, srvsvc.New(s), signedIn(s))
	for _, name := range names {
		var got srvs.ShareGetInfoResponse
		p.exchange(opShare, &srvs.ShareGetInfoRequest{NetName: name}, &got)
		same(t, name, got.Info.GetValue(), &srvs.ShareInfo0{NetworkName: name})
	}
}

// A caller that proved nothing is refused the levels that show more than a
// share's name, type and flags; a level no call serves is refused to all.
func TestLevelsByCaller(t *testing.T) {
	s, _ := serving(t, "share")
	for _, who := range []struct {
		name string
		call vfs.Call
		path uint32 // the status of what a keyless caller is refused
	}{
		{"signed in", signedIn(s), success},
		{"null or guest", keyless(s), accessDenied},
	} {
		t.Run(who.name, func(t *testing.T) {
			p, w := dial(t, srvsvc.New(s), who.call), dial(t, wkssvc.New(s), who.call)
			for level, want := range map[uint32]uint32{0: success, 1: success, 2: who.path, 501: who.path, 502: invalidLevel} {
				var got srvs.ShareEnumResponse
				p.exchange(opEnum, enumAt(level), &got)
				if got.Return != want {
					t.Errorf("an enumeration at %d: status %d, want %d", level, got.Return, want)
				}
				if level == 502 {
					continue
				}
				if names := listed(t, &got); want == success != slices.Equal(names, []string{"share"}) || want != success && names != nil {
					t.Errorf("an enumeration at %d lists %q with status %d", level, names, got.Return)
				}
			}
			for level, want := range map[uint32]uint32{0: success, 1: success, 2: who.path, 501: success, 1005: success, 3: invalidLevel, 502: invalidLevel} {
				var got srvs.ShareGetInfoResponse
				p.exchange(opShare, &srvs.ShareGetInfoRequest{NetName: "share", Level: level}, &got)
				if got.Return != want {
					t.Errorf("a share at %d: status %d, want %d", level, got.Return, want)
				}
				if v := reflect.ValueOf(got.Info.GetValue()); want != success && v.IsValid() && !v.IsNil() {
					t.Errorf("a share at %d answered %s with status %d", level, show(got.Info), got.Return)
				}
				got = srvs.ShareGetInfoResponse{}
				p.exchange(opShare, &srvs.ShareGetInfoRequest{Level: level}, &got)
				if got.Return != invalidParameter {
					t.Errorf("no name at %d: status %d, want %d", level, got.Return, invalidParameter)
				}
			}
			for level, want := range map[uint32]uint32{100: success, 101: success, 102: invalidLevel} {
				var server srvs.GetInfoResponse
				p.exchange(opServer, &srvs.GetInfoRequest{Level: level}, &server)
				var workstation wkst.GetInfoResponse
				w.exchange(opWorkstation, &wkst.GetInfoRequest{Level: level}, &workstation)
				if server.Return != want || workstation.Return != want {
					t.Errorf("the server and the workstation at %d: statuses %d and %d, want %d", level, server.Return, workstation.Return, want)
				}
			}
		})
	}
}

// A level the interface does not define has no arm in the reply, which a
// client reads as the level, twice where it is a value and a tag, and what
// follows the union.
func TestAnUndefinedLevelIsAnsweredWithoutAnArm(t *testing.T) {
	s, _ := serving(t)
	p, w := dial(t, srvsvc.New(s), signedIn(s)), dial(t, wkssvc.New(s), signedIn(s))
	word := func(vs ...uint32) (b []byte) {
		for _, v := range vs {
			b = le.AppendUint32(b, v)
		}
		return b
	}
	name := []byte{'a', 0, 0, 0}
	for _, c := range []struct {
		what  string
		p     client
		opnum uint16
		stub  []byte
		want  []byte
	}{
		{"an enumeration", p, opEnum, word(0, 3, 3, 0, unlimited, 0), word(3, 3, 0, 0, invalidLevel)},
		{"a share", p, opShare, append(append(word(0, 2, 0, 2), name...), word(3)...), word(3, invalidLevel)},
		{"the server", p, opServer, word(0, 3), word(3, invalidLevel)},
		{"the workstation", w, opWorkstation, word(0, 3), word(3, invalidLevel)},
	} {
		c.p.ask(c.opnum, c.stub)
		if got, fault := stub(t, c.p.drain()); fault != 0 || !slices.Equal(got, c.want) {
			t.Errorf("%s at level 3 is answered %x, fault %#x, want %x", c.what, got, fault, c.want)
		}
	}
}

// resumed reads a list to its end from q, checking each part, and returns the
// names in the order they came and how many calls it took.
func (p client) resumed(q *srvs.ShareEnumRequest, total int) (names []string, calls int) {
	p.t.Helper()
	for {
		var got srvs.ShareEnumResponse
		p.exchange(opEnum, q, &got)
		part := listed(p.t, &got)
		if int(got.TotalEntries) != total-len(names) {
			p.t.Fatalf("after %d of %d shares, %d are said to be left", len(names), total, got.TotalEntries)
		}
		names, calls = append(names, part...), calls+1
		if got.Return == success {
			if got.Resume != 0 {
				p.t.Errorf("a list at its end answers the resume handle %d, want 0", got.Resume)
			}
			return names, calls
		}
		if got.Return != moreData || len(part) == 0 || int(got.Resume) != len(names) {
			p.t.Fatalf("part %d: status %d, %d shares, resume handle %d after %d shares", calls, got.Return, len(part), got.Resume, len(names))
		}
		q.Resume = got.Resume
	}
}

func numbered(n int) []string {
	var names []string
	for i := range n {
		names = append(names, fmt.Sprintf("%03d-%s", i, strings.Repeat("s", 60)))
	}
	return names
}

// A list longer than the client's preferred length is cut to it and resumed,
// each share once; one share is listed however small the length.
func TestEnumerationKeepsToThePreferredLength(t *testing.T) {
	names := numbered(10)
	s, _ := serving(t, names...)
	p := dial(t, srvsvc.New(s), signedIn(s))
	// An entry at level 1: two pointers and the type, a name of 64 characters
	// with its null and an empty remark, each after its three counts, and
	// aligned to 4.
	const entry = 3*4 + (12 + 65*2 + 2) + (12 + 2 + 2)
	for _, c := range []struct{ preferred, calls int }{
		{0, 10}, {1, 10}, {2*entry - 1, 10}, {2 * entry, 5}, {3 * entry, 4}, {10*entry - 1, 2}, {10 * entry, 1}, {unlimited, 1},
	} {
		q := enumAt(1)
		q.PreferredMaximumLength = uint32(c.preferred)
		got, calls := p.resumed(q, len(names))
		if !slices.Equal(got, names) || calls != c.calls {
			t.Errorf("a preferred length of %d: %d shares in %d calls, want all %d in %d", c.preferred, len(got), calls, len(names), c.calls)
		}
	}
	past := enumAt(1)
	past.Resume = unlimited
	var got srvs.ShareEnumResponse
	p.exchange(opEnum, past, &got)
	if left := listed(t, &got); got.Return != success || left != nil || got.TotalEntries != 0 {
		t.Errorf("a resume handle past the list: status %d, %q, %d left; want an empty success", got.Return, left, got.TotalEntries)
	}
}

// A list with no preferred length is cut to the room the pipe's unread
// replies leave, and the client told so; with no room for one share, the call
// fails rather than answer an empty part to resume forever.
func TestEnumerationKeepsToThePipesRoom(t *testing.T) {
	names := numbered(100)
	s, _ := serving(t, names...)
	p := dial(t, srvsvc.New(s), signedIn(s))
	q := enumAt(2)
	ask, err := ndr.Marshal(q)
	if err != nil {
		t.Fatal(err)
	}
	const (
		maxReply = 1 << 20
		atLeast  = 200 // the fewest bytes one of these shares takes at level 2
		calls    = maxReply/(100*atLeast) + 2
	)
	for range calls {
		p.ask(opEnum, ask)
	}
	cut := 0
	for i, a := range answers(t, p.drain()) {
		if a.fault != 0 {
			if cut == 0 {
				t.Fatalf("call %d is answered the fault %#x before any list was cut", i, a.fault)
			}
			continue
		}
		if cut != 0 {
			t.Fatalf("call %d is answered a list after one was cut to %d shares, with less room", i, cut)
		}
		var got srvs.ShareEnumResponse
		decode(t, a.stub, &got)
		switch part := listed(t, &got); {
		case got.Return == success && len(part) == len(names):
		case got.Return == moreData && len(part) > 0 && len(part) < len(names) && int(got.Resume) == len(part):
			cut = len(part)
		default:
			t.Fatalf("call %d: status %d, %d shares of %d, resume handle %d", i, got.Return, len(part), len(names), got.Resume)
		}
	}
	if cut == 0 {
		t.Fatalf("%d lists of %d shares all fit %d bytes", calls, len(names), maxReply)
	}
	q.Resume = uint32(cut)
	var rest srvs.ShareEnumResponse
	p.exchange(opEnum, q, &rest)
	if got := listed(t, &rest); rest.Return != success || !slices.Equal(got, names[cut:]) {
		t.Errorf("once read, the list resumed at %d: status %d, %d shares, want %d", cut, rest.Return, len(got), len(names)-cut)
	}
}

// A list takes the room there is to the byte: with ever more of it, the calls
// fail until one share fits and none fails after.
func TestEnumerationNeverOverrunsTheRoom(t *testing.T) {
	s, _ := serving(t, numbered(100)...)
	p := dial(t, srvsvc.New(s), signedIn(s))
	ask, err := ndr.Marshal(enumAt(2))
	if err != nil {
		t.Fatal(err)
	}
	const (
		maxReply  = 1 << 20
		faultSize = 32
		most      = 520 // room for two shares, of some 230 bytes each
		step      = 4   // every width in a reply is a multiple of it
	)
	held := func() int { _, left := p.Read(nil); return left }
	for before := -1; held() != before+faultSize; {
		before = held()
		p.ask(opEnum, ask)
	}
	fits := 0
	for room := max(faultSize, maxReply-held()); room <= most; room += step {
		p.Read(make([]byte, held()-(maxReply-room)))
		p.ask(opEnum, ask)
		switch size := held() - (maxReply - room); {
		case size == faultSize && fits != 0:
			t.Fatalf("with %d bytes of room the call fails, and with %d it listed shares", room, fits)
		case size != faultSize && fits == 0:
			fits = room
		}
	}
	if fits == 0 {
		t.Fatalf("no share is listed in %d bytes", most)
	}
}

// The enumerations of one write are answered from one list of the service's, a
// refusal of it included, and the next write's from another. Nothing keeps the
// list once the write returns.
func TestAWritesEnumerationsShareOneList(t *testing.T) {
	s, ids := serving(t, "first", "second")
	faults := vfstest.Faults(s)
	i := srvsvc.New(faults)
	var kept any
	state := i.State
	i.State = func(c dcerpc.Client) any { kept = state(c); return kept }
	p := dial(t, i, signedIn(s))
	ask, err := ndr.Marshal(enumAt(1))
	if err != nil {
		t.Fatal(err)
	}
	three := bytes.Repeat(requestOf(opEnum, ask), 3)
	write := func(what string, status uint32, names ...string) {
		t.Helper()
		p.write(three)
		if !reflect.ValueOf(kept).Elem().IsZero() {
			t.Errorf("%s: once the write returned its pipe keeps %+v, want nothing", what, kept)
		}
		all := answers(t, p.drain())
		if len(all) != 3 {
			t.Fatalf("%s: %d answers to three calls", what, len(all))
		}
		for i, a := range all {
			var got srvs.ShareEnumResponse
			decode(t, a.stub, &got)
			if list := listed(t, &got); got.Return != status || !slices.Equal(list, names) {
				t.Errorf("%s: call %d is answered %d and %q, want %d and %q", what, i+1, got.Return, list, status, names)
			}
		}
	}
	unavailable := func() { faults.Fail(vfs.OpListShares, vfs.ErrUnavailable) }

	faults.Hold(vfs.OpListShares).Release() // the first call passes
	unavailable()                           // and a second would fail
	write("a write", success, "first", "second")
	if got := faults.Disarm(); len(got) != 1 {
		t.Error("the write's enumerations listed the shares more than once")
	}
	s.RemoveShare(t, ids[0])
	write("a write after a share went", success, "second")
	unavailable()
	write("a write whose list is refused", internalError)
	write("a write after it", success, "second")
}

// within is what c gives, or the test's end when it gives nothing for 10 seconds.
func within[T any](t testing.TB, what string, c <-chan T) (v T) {
	t.Helper()
	select {
	case v = <-c:
	case <-time.After(10 * time.Second):
		t.Fatalf("waited 10 s for %s", what)
	}
	return v
}

// A write that its context ends keeps no list either.
func TestAWriteThatEndsEarlyKeepsNoList(t *testing.T) {
	s, _ := serving(t, "share")
	faults := vfstest.Faults(s)
	i := srvsvc.New(faults)
	var kept any
	state := i.State
	i.State = func(c dcerpc.Client) any { kept = state(c); return kept }
	p := dial(t, i, signedIn(s))
	ask, err := ndr.Marshal(enumAt(1))
	if err != nil {
		t.Fatal(err)
	}
	two := bytes.Repeat(requestOf(opEnum, ask), 2)

	held := faults.Hold(vfs.OpListShares)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	wrote := make(chan error, 1)
	go func() { wrote <- p.Write(ctx, p.call, two) }()
	within(t, "the write to list the shares", held.Reached())
	cancel()
	if err := within(t, "the write to end", wrote); !errors.Is(err, context.Canceled) {
		t.Errorf("a write whose context ends returns %v, want context.Canceled", err)
	}
	if !reflect.ValueOf(kept).Elem().IsZero() {
		t.Errorf("once the write returned its pipe keeps %+v, want nothing", kept)
	}
}

// Two pipes of one interface each answer from a list of their own caller's,
// though the write of one is still running when the other's enumerates.
func TestPipesShareNoList(t *testing.T) {
	s, _ := serving(t, "open")
	s.AddShare(t, "closed", "/closed")
	faults := vfstest.Faults(s)
	i := srvsvc.New(faults)
	first, second := dial(t, i, signedIn(s)), dial(t, i, keyless(s))
	enum, err := ndr.Marshal(enumAt(1))
	if err != nil {
		t.Fatal(err)
	}
	info, err := ndr.Marshal(&srvs.GetInfoRequest{Level: 100})
	if err != nil {
		t.Fatal(err)
	}

	held := faults.Hold(vfs.OpServerNames)
	defer held.Release()
	wrote := make(chan error, 1)
	go func() {
		wrote <- first.Write(t.Context(), first.call, slices.Concat(requestOf(opEnum, enum), requestOf(opServer, info), requestOf(opEnum, enum)))
	}()
	within(t, "the first pipe's write to ask for the server's name", held.Reached())

	var got srvs.ShareEnumResponse
	second.exchange(opEnum, enumAt(1), &got)
	if list := listed(t, &got); !slices.Equal(list, []string{"open"}) {
		t.Errorf("the second pipe is answered %q, want its own caller's list, open alone", list)
	}
	held.Release()
	if err := within(t, "the first pipe's write to end", wrote); err != nil {
		t.Fatal(err)
	}
	all := answers(t, first.drain())
	if len(all) != 3 {
		t.Fatalf("%d answers to three calls", len(all))
	}
	for _, n := range []int{0, 2} {
		decode(t, all[n].stub, &got)
		list := listed(t, &got)
		slices.Sort(list)
		if !slices.Equal(list, []string{"closed", "open"}) {
			t.Errorf("call %d of the first pipe is answered %q, want closed and open", n+1, list)
		}
	}
}

// The server's name is the one it has at each call.
func TestTheServersNameIsReadAtEachCall(t *testing.T) {
	s, _ := serving(t)
	server, workstation := dial(t, srvsvc.New(s), signedIn(s)), dial(t, wkssvc.New(s), signedIn(s))
	for _, name := range []string{"REF", "NAS-2"} {
		s.RenameServer(t, name)
		var a srvs.GetInfoResponse
		server.exchange(opServer, &srvs.GetInfoRequest{Level: 100}, &a)
		same(t, "the server", a.Info.GetValue(), &dtyp.ServerInfo100{PlatformID: 500, Name: name})
		var b wkst.GetInfoResponse
		workstation.exchange(opWorkstation, &wkst.GetInfoRequest{Level: 100}, &b)
		same(t, "the workstation", b.WorkstationInfo.GetValue(), &wkst.WorkstationInfo100{PlatformID: 500, ComputerName: name, LANGroup: name, VerMajor: 6, VerMinor: 1})
	}
}

// A service that cannot answer is an error the client sees, not a server with
// no shares or a name made up.
func TestAFailingServiceIsAnError(t *testing.T) {
	s, _ := serving(t, "share")
	faults := vfstest.Faults(s)
	for range 2 { // each fails one call, and two make it
		faults.Fail(vfs.OpListShares, &vfs.Delay{Cause: vfs.DelayResources})
		faults.Fail(vfs.OpServerNames, vfs.ErrUnavailable)
	}
	p, w := dial(t, srvsvc.New(faults), signedIn(s)), dial(t, wkssvc.New(faults), signedIn(s))

	var enum srvs.ShareEnumResponse
	p.exchange(opEnum, enumAt(1), &enum)
	if got := listed(t, &enum); enum.Return != internalError || got != nil {
		t.Errorf("an enumeration: status %d, %q; want %d and none", enum.Return, got, internalError)
	}
	var share srvs.ShareGetInfoResponse
	p.exchange(opShare, &srvs.ShareGetInfoRequest{NetName: "share", Level: 1}, &share)
	var server srvs.GetInfoResponse
	p.exchange(opServer, &srvs.GetInfoRequest{Level: 101}, &server)
	var workstation wkst.GetInfoResponse
	w.exchange(opWorkstation, &wkst.GetInfoRequest{Level: 101}, &workstation)
	if share.Return != internalError || server.Return != internalError || workstation.Return != internalError {
		t.Errorf("a share, the server and the workstation: statuses %d, %d and %d, want %d", share.Return, server.Return, workstation.Return, internalError)
	}
}

// Arguments no client sends are a fault, as a call not served is.
func TestMalformedCallsAreFaults(t *testing.T) {
	const badStub, noSuchCall = 0x000006F7, 0x1C010002
	s, _ := serving(t)
	p := dial(t, srvsvc.New(s), signedIn(s))
	for _, c := range []struct {
		what  string
		opnum uint16
		words []uint32
		want  uint32
	}{
		{"a union's tag that is not its level", opEnum, []uint32{0, 1, 2, 0, unlimited, 0}, badStub},
		{"a list that counts an entry", opEnum, []uint32{0, 1, 1, 4, 1, 0, unlimited, 0}, badStub},
		{"a list that holds an entry", opEnum, []uint32{0, 1, 1, 4, 0, 8, 1, 12, 0, 16, unlimited, 0}, badStub},
		{"a request cut short", opEnum, []uint32{0, 1, 1, 0, unlimited}, badStub},
		{"no arguments", opShare, nil, badStub},
		{"NetShareSetInfo", 17, nil, noSuchCall},
	} {
		var b []byte
		for _, v := range c.words {
			b = le.AppendUint32(b, v)
		}
		p.ask(c.opnum, b)
		if got, fault := stub(t, p.drain()); fault != c.want {
			t.Errorf("%s is answered %x, fault %#x, want the fault %#x", c.what, got, fault, c.want)
		}
	}
}

// FuzzServices sends a stub to a call: it is answered one whole response or
// fault, and a response is one go-msrpc reads, at the level it read in the
// request.
func FuzzServices(f *testing.F) {
	for _, c := range []struct {
		call uint8
		name string
	}{{0, "enumshares"}, {0, "enumshares-rpc"}, {1, "shareinfo2"}, {1, "shareinfo1005"}, {2, "srvinfo"}, {3, "wkstainfo101"}} {
		f.Add(c.call, captured(f, c.name+"-request"))
	}
	s := memory.NewTB(f)
	f.Fuzz(func(t *testing.T, call uint8, ask []byte) {
		if len(ask) > 4000 { // one fragment's
			return
		}
		type asked interface {
			ndr.Marshaler
			ndr.Unmarshaler
		}
		c := []struct {
			service func(vfs.Service) dcerpc.Interface
			opnum   uint16
			request asked
			reply   ndr.Unmarshaler
			level   func(q asked) uint32
		}{
			{srvsvc.New, opEnum, &srvs.ShareEnumRequest{}, &srvs.ShareEnumResponse{}, func(q asked) uint32 { return q.(*srvs.ShareEnumRequest).Info.Level }},
			{srvsvc.New, opShare, &srvs.ShareGetInfoRequest{}, &srvs.ShareGetInfoResponse{}, func(q asked) uint32 { return q.(*srvs.ShareGetInfoRequest).Level }},
			{srvsvc.New, opServer, &srvs.GetInfoRequest{}, &srvs.GetInfoResponse{}, func(q asked) uint32 { return q.(*srvs.GetInfoRequest).Level }},
			{wkssvc.New, opWorkstation, &wkst.GetInfoRequest{}, &wkst.GetInfoResponse{}, func(q asked) uint32 { return q.(*wkst.GetInfoRequest).Level }},
		}[call%4]
		p := dial(t, c.service(s), signedIn(s))
		p.ask(c.opnum, ask)
		all := answers(t, p.drain())
		if len(all) != 1 {
			t.Fatalf("one call has %d answers", len(all))
		}
		if all[0].fault != 0 {
			return
		}
		got := all[0].stub
		if err := ndr.Unmarshal(ask, c.request); err != nil {
			return // an argument it reads more strictly, as an undefined level's
		}
		if level := le.Uint32(got); level != c.level(c.request) {
			t.Fatalf("asked at level %d, answered at %d", c.level(c.request), level)
		}
		if len(got) == 2*4 {
			return // a level and a status: go-msrpc refuses a union with no arm for its tag
		}
		decode(t, got, c.reply)
	})
}
