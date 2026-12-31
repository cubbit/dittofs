package ops

import (
	"bytes"
	"context"
	"encoding/binary"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/adaptertest/smbharness"
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/ops/ioctl"
	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// validating is a connection that negotiated what the captured
// VALIDATE_NEGOTIATE_INFO says of it, and that request.
func validating(t *testing.T) (*protocol.State, []byte) {
	t.Helper()
	conn := &protocol.Conn{}
	conn.Negotiated.Store(protocol.NewNegotiated(0x0302, protocol.Client{
		GUID: id16("46e797637902924495226fa136491bf4"), SecurityMode: 3, Capabilities: 0x7f, Dialects: []uint16{0x0300, 0x0302},
	}, nil, nil))
	return &protocol.State{Conn: conn, Tree: &protocol.Tree{}, Files: &protocol.FileIDs{}}, golden(t, "samba-ioctl-validatenegotiate-request")
}

// The captured VALIDATE_NEGOTIATE_INFO is answered the reference server's
// reply, byte for byte, but for what this server offers and the signature.
func TestACapturedValidateIsAnswered(t *testing.T) {
	state, msg := validating(t)
	h := node()
	h.Installation = id16("72656600000000000000000000000000") // the reference server's name, its GUID
	got := smbharness.Row(t, adaptertest.NewRunner(t), Table(h), smbharness.Request{Msg: msg, Version: 0x0302, State: state})
	const output = wire.HeaderLen + ioctlLen
	if diff := smbharness.Diff(got.Msg, golden(t, "samba-ioctl-validatenegotiate-reply"), smbharness.Signature(),
		smbharness.At("Capabilities", output, 4), smbharness.At("SecurityMode", output+20, 2)); diff != "" {
		t.Error(diff)
	}
}

// The offsets of an IOCTL's fields, from MS-SMB2 2.2.1.2 and 2.2.31.
const (
	creditCharge = 6
	ctlCode      = wire.HeaderLen + 4
	fileID       = wire.HeaderLen + 8
	inputOffset  = wire.HeaderLen + 24
	inputCount   = wire.HeaderLen + 28
	maxInput     = wire.HeaderLen + 32
	outputOffset = wire.HeaderLen + 36
	outputCount  = wire.HeaderLen + 40
	maxOutput    = wire.HeaderLen + 44
	flags        = wire.HeaderLen + 48
	inputAt      = wire.HeaderLen + 56 // where the input lies

	oneCredit = 65536 // the bytes a credit pays for (MS-SMB2 3.3.5.2.5)
)

// What every control code is held to before its own handler: each request is
// refused, one that breaks two rules as the first has it, and none closes the
// connection, which a request run here has none of (MS-SMB2 3.3.5.15,
// 3.3.5.2.5).
func TestAnIoctlIsCheckedBeforeItsControlCode(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	type field struct {
		at int
		v  uint32
	}
	for _, c := range []struct {
		name   string
		charge uint16
		fields []field
		want   core.Status
	}{
		{"flagged no FSCTL, naming a file", 1, []field{{flags, 0}, {fileID, 7}}, statusNotSupported},
		{"flagged no FSCTL, taking no answer", 1, []field{{flags, 0}, {maxOutput, 0}}, statusNotSupported},
		{"flagged FSCTL and more", 1, []field{{flags, 3}}, statusNotSupported},
		{"of a control code not served", 1, []field{{ctlCode, 0x001401FC}}, statusNotSupported},
		{"of a control code not served, asking 8 MiB and a byte of output", 1000, []field{{ctlCode, 0x001401FC}, {maxOutput, 8<<20 + 1}}, statusInvalidParameter},
		{"of a control code not served, asking 64 KiB and a byte for one credit", 1, []field{{ctlCode, 0x001401FC}, {maxOutput, 65537}}, statusInvalidParameter},
		{"naming a file", 1, []field{{fileID, 7}}, statusInvalidParameter},
		{"asking 8 MiB and a byte of output", 1000, []field{{maxOutput, 8<<20 + 1}}, statusInvalidParameter},
		{"asking 8 MiB and a byte of input", 1000, []field{{maxInput, 8<<20 + 1}}, statusInvalidParameter},
		{"asking 64 KiB and a byte for one credit", 1, []field{{maxOutput, 65537}}, statusInvalidParameter},
		{"asking 64 KiB and a byte, half of it input, for one credit", 1, []field{{maxInput, 32768}, {maxOutput, 32769}}, statusInvalidParameter},
		{"carrying 64 KiB and a byte for one credit", 1, []field{{outputCount, 65536 + 1 - 28}}, statusInvalidParameter},
		{"asking and carrying 64 KiB for one credit", 1, []field{{maxOutput, 65536}, {outputCount, 65536 - 28}}, 0},
		{"asking 128 KiB for two", 2, []field{{maxInput, 65536}, {maxOutput, 65536}}, 0},
		{"asking 128 KiB and a byte for two", 2, []field{{maxInput, 65536}, {maxOutput, 65537}}, statusInvalidParameter},
		{"asking 64 KiB for a charge of zero", 0, []field{{maxOutput, 65536}}, 0},
		{"asking 64 KiB and a byte for a charge of zero", 0, []field{{maxOutput, 65537}}, statusInvalidParameter},
		{"carrying the most a count says", 1, []field{{outputCount, 0xFFFFFFFF}}, statusInvalidParameter},
		{"asking 8 MiB of output", 128, []field{{maxOutput, 8 << 20}}, 0},
		{"asking 8 MiB of input", 128, []field{{maxInput, 8 << 20}, {maxOutput, 0}, {ctlCode, 0x001401FC}}, statusNotSupported},
		{"whose input starts in the header", 1, []field{{inputOffset, 64}}, statusInvalidParameter},
		{"whose input starts off a boundary", 1, []field{{inputOffset, inputAt + 4}, {inputCount, 24}}, statusInvalidParameter},
		{"whose input starts past the message", 1, []field{{inputOffset, 4096}}, statusInvalidParameter},
		{"whose input ends past the message", 1, []field{{inputOffset, inputAt + 8}}, statusInvalidParameter},
		{"whose output is said to start anywhere", 1, []field{{outputOffset, 0xFFFFFFF1}}, 0},
	} {
		state, msg := validating(t)
		binary.LittleEndian.PutUint16(msg[creditCharge:], c.charge)
		for _, f := range c.fields {
			binary.LittleEndian.PutUint32(msg[f.at:], f.v)
		}
		if got := smbharness.Row(t, rn, Table(node()), smbharness.Request{Msg: msg, Version: 0x0302, State: state}); got.Status != c.want {
			t.Errorf("an IOCTL %s is answered %#x, want %#x", c.name, uint32(got.Status), uint32(c.want))
		}
	}
}

// An IOCTL with no input decodes with the byte its StructureSize counts and
// without it, whatever its InputOffset says, as clients send both.
func TestAnIoctlWithNoInputDecodes(t *testing.T) {
	msg := golden(t, "samba-ioctl-networkinterfaces-request")[wire.HeaderLen:]
	if len(msg) != 57 {
		t.Fatalf("the captured request is %d bytes, want 57", len(msg))
	}
	for _, offset := range []uint32{0, 0x78, 0xFFFFFFFF} {
		b := bytes.Clone(msg)
		binary.LittleEndian.PutUint32(b[24:], offset) // InputOffset
		for _, n := range []int{56, 57} {
			var a ioctlRequest
			if _, err := a.DecodeWire(b[:n:n], 0x0302); err != nil || a.CtlCode != 0x001401FC || a.MaxOutputResponse != 65536 || len(a.Input) != 0 {
				t.Errorf("%d bytes with InputOffset %#x decode to %+v, %v", n, offset, a, err)
			}
		}
	}
}

const (
	cmdIoctl = 0x000B

	statusFsDriverRequired core.Status = 0xC000019C
)

// ioctlMessage is an IOCTL of code on id with input, that takes 64 KiB and is
// charged what it carries (MS-SMB2 2.2.31).
func ioctlMessage(code uint32, id wire.FileID, input []byte) []byte {
	b := binary.LittleEndian.AppendUint32(nil, 57) // StructureSize, Reserved
	b = binary.LittleEndian.AppendUint32(b, code)
	b = binary.LittleEndian.AppendUint64(b, id.Persistent)
	b = binary.LittleEndian.AppendUint64(b, id.Volatile)
	for _, v := range []uint32{inputAt, uint32(len(input)), 0, 0, 0, oneCredit, 1, 0} { // the input's offset and count to Flags and Reserved2
		b = binary.LittleEndian.AppendUint32(b, v)
	}
	msg := command(cmdIoctl, append(b, input...)...)
	binary.LittleEndian.PutUint16(msg[creditCharge:], uint16((len(input)+oneCredit-1)/oneCredit))
	return msg
}

// Every control code is answered by what its FileId names before what the code
// itself is: the five about no open take all ones and no other, and any other
// an open of the request's tree, one refused or unknown included (MS-SMB2
// 3.3.5.15).
func TestAControlCodesFileID(t *testing.T) {
	f := newOpened(t, 0)
	id := f.open(t, "file.txt", readData|writeData|writeAttributes, 0)
	f.state.Files.AddTree(f.state.Tree.ID + 1)
	other := enter(t, f.state, f.state.Tree.ID+1, 12)
	const none = 0 // what a code that takes an open is answered as below
	// What a code served answers on an open, with no input.
	served := map[uint32]core.Status{requestResumeKey: statusOK, copychunk: statusInvalidParameter, copychunkWrite: statusInvalidParameter, getReparsePoint: statusNotAReparsePoint,
		duplicateExtents: statusInvalidParameter, duplicateExtentsEx: statusInvalidParameter,
		setZeroData: statusInvalidParameter, queryAllocatedRanges: statusInvalidParameter, setSparse: statusOK,
		getObjectID: statusOK, createOrGetObjectID: statusOK, enumerateSnapshots: statusOK}
	for code, noOpen := range map[uint32]core.Status{
		0x00060194: statusFsDriverRequired,     // DFS_GET_REFERRALS
		0x000601B0: statusFsDriverRequired,     // DFS_GET_REFERRALS_EX
		0x001401FC: statusNotSupported,         // QUERY_NETWORK_INTERFACE_INFO
		0x00110018: statusInvalidDeviceRequest, // PIPE_WAIT, on a share of files

		setZeroData: none, queryAllocatedRanges: none,
		requestResumeKey: none, copychunk: none, copychunkWrite: none, // SRV_REQUEST_RESUME_KEY, SRV_COPYCHUNK, SRV_COPYCHUNK_WRITE
		duplicateExtents: none, duplicateExtentsEx: none, // DUPLICATE_EXTENTS_TO_FILE, _EX
		getReparsePoint: none, setReparsePoint: none, deleteReparsePoint: none,
		createOrGetObjectID: none, getObjectID: none,
		0x00090098: none, 0x000900BC: none, 0x000900A0: none, // SET_OBJECT_ID, SET_OBJECT_ID_EXTENDED, DELETE_OBJECT_ID
		setSparse: none, enumerateSnapshots: none,
		0x0011C017: none, 0x0011400C: none, // PIPE_TRANSCEIVE, PIPE_PEEK
		0x00094264: none, 0x00098268: none, // OFFLOAD_READ, OFFLOAD_WRITE
		0x001401D4: none, 0x0009C040: none, 0x00098208: none, // LMR_REQUEST_RESILIENCY, SET_COMPRESSION, FILE_LEVEL_TRIM
		0x0009027C: none, 0x0009C280: none, 0x00090380: none, // GET, SET_INTEGRITY_INFORMATION, _EX
		0x00090300: none, 0x00090304: none, 0x00090364: none, // QUERY_SHARED_VIRTUAL_DISK_SUPPORT, SVHDX_SYNC, _ASYNC_TUNNEL_REQUEST
		0x00149999: none, // no control code
	} {
		for _, c := range []struct {
			name          string
			id            wire.FileID
			open, nothing core.Status // of a code that takes an open, and of one that takes none
			pipe          bool        // the open is a named pipe's
		}{
			{"an open", id, statusNotSupported, statusInvalidParameter, false},
			{"a named pipe's open", id, statusNotSupported, statusInvalidParameter, true},
			{"another tree's open", other, statusFileClosed, statusInvalidParameter, false},
			{"no open", wire.FileID{Persistent: 1 << 40, Volatile: 1 << 40}, statusFileClosed, statusInvalidParameter, false},
			{"half all ones", wire.FileID{Persistent: relatedID.Persistent, Volatile: 1 << 40}, statusFileClosed, statusInvalidParameter, false},
			{"all ones", relatedID, statusFileClosed, noOpen, false},
		} {
			want := c.nothing
			if noOpen == none {
				want = c.open
			}
			onPipe := code == copychunk || code == copychunkWrite // the codes a pipe takes too
			if s, ok := served[code]; ok && c.id == id && (!c.pipe || onPipe) {
				want = s
			}
			f.state.Current, f.state.Tree.Pipe = nil, c.pipe
			var due adaptertest.Expect
			if code == setSparse && c.id == id && !c.pipe { // which takes no input for a set
				due.Call = vfs.OpSetAttr
			}
			rep := smbharness.Row(t, f.Runner, f.table, smbharness.Request{Msg: ioctlMessage(code, c.id, nil), Version: 0x0311, Call: f.call, State: f.state, Expect: due})
			if rep.Status != want {
				t.Errorf("control code %#x on %s is answered %#x, want %#x", code, c.name, uint32(rep.Status), uint32(want))
			}
		}
	}
}

// An IOCTL's input is 8 MiB at most, and it names its open before that is
// asked of what it takes.
func TestAnIoctlsInputIsBounded(t *testing.T) {
	f := newOpened(t, 0)
	id := f.open(t, "file.txt", readData, 0)
	for _, c := range []struct {
		n    int
		want core.Status
	}{{8 << 20, statusNotSupported}, {8<<20 + 1, statusInvalidParameter}} {
		rep := smbharness.Row(t, f.Runner, f.table, smbharness.Request{Msg: ioctlMessage(0x00149999, id, make([]byte, c.n)), Version: 0x0311, Call: f.call, State: f.state})
		if rep.Status != c.want {
			t.Errorf("an IOCTL with %d bytes of input is answered %#x, want %#x", c.n, uint32(rep.Status), uint32(c.want))
		}
	}
	msg := ioctlMessage(0x00149999, wire.FileID{Persistent: 1, Volatile: 1 << 40}, nil)
	binary.LittleEndian.PutUint32(msg[maxOutput:], 8<<20+1)
	if rep := smbharness.Row(t, f.Runner, f.table, smbharness.Request{Msg: msg, Version: 0x0311, Call: f.call, State: f.state}); rep.Status != statusFileClosed {
		t.Errorf("an IOCTL on no open that asks too much is answered %#x, want %#x", uint32(rep.Status), uint32(statusFileClosed))
	}
}

// A control code runs with the open its FileId names, one of a file never on a
// named pipe, and an open the service answers gone leaves the table.
func TestAControlCodeRunsOnItsOpen(t *testing.T) {
	const code = 0x00149999
	for _, c := range []struct {
		name  string
		names ioctl.Names
		pipe  bool
		err   error // what the code answers
		runs  bool
		want  core.Status
		stays bool
	}{
		{"a file's, on a file", ioctl.File, false, nil, true, statusOK, true},
		{"a file's, on a pipe", ioctl.File, true, nil, false, statusNotSupported, true},
		{"any open's, on a pipe", ioctl.Any, true, nil, true, statusOK, true},
		{"a file's that is gone", ioctl.File, false, &vfs.StateError{Kind: vfs.StateBadState}, true, statusFileClosed, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := newChain()
			s.Tree.Pipe = c.pipe
			id := enter(t, s, onTree, 10)
			var ran []vfs.OpenID
			codes := ioctls{code: {Names: c.names, Run: func(_ context.Context, _ *core.Request, call ioctl.Call) ([]byte, error) {
				ran = append(ran, call.Open.Ref.Open)
				return nil, c.err
			}}}
			_, err := codes.run(t.Context(), &core.Request{State: s}, ioctlRequest{CtlCode: code, Persistent: id.Persistent, Volatile: id.Volatile, Flags: 1})
			if got := statusOf(err); got != c.want {
				t.Errorf("answered %#x (%v), want %#x", uint32(got), err, uint32(c.want))
			}
			if (len(ran) == 1 && ran[0] == 10) != c.runs || len(ran) > 1 {
				t.Errorf("the code ran on opens %v, want it run on open 10: %t", ran, c.runs)
			}
			if _, ok := s.Files.Get(onTree, id); ok != c.stays {
				t.Errorf("the open is in the table: %t, want %t", ok, c.stays)
			}
		})
	}
}

// A control code's error has its reply's body written by the IOCTL's encoder
// only where there is one to write, and otherwise by the header stage. Catches
// a reply of no body, and one of two.
func TestWhoWritesAFailedControlCodesBody(t *testing.T) {
	const code = 0x00149999
	for name, c := range map[string]struct {
		out []byte
		err error
		own bool
	}{
		"cut data":            {[]byte{1}, ioctl.ErrPipeCut, true},
		"cut data of no byte": {nil, ioctl.ErrPipeCut, false},
		"the room it needs":   {nil, ioctl.TooSmall(8), true},
		"no room, unsaid":     {nil, ioctl.ErrBufferTooSmall, false},
		"a plain refusal":     {nil, core.ErrNotSupported, false},
	} {
		s := newChain()
		id := enter(t, s, onTree, 10)
		codes := ioctls{code: {Names: ioctl.File, Run: func(context.Context, *core.Request, ioctl.Call) ([]byte, error) { return c.out, c.err }}}
		rep, err := codes.run(t.Context(), &core.Request{State: s}, ioctlRequest{CtlCode: code, Persistent: id.Persistent, Volatile: id.Volatile, Flags: 1})
		if err == nil || s.OwnBody != c.own || rep.IsZero() == c.own {
			t.Errorf("%s: %v, a reply of none %t, its body its encoder's %t; want %t and %t", name, err, rep.IsZero(), s.OwnBody, !c.own, c.own)
		}
	}
}
