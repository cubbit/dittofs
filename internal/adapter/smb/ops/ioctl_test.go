package ops

import (
	"bytes"
	"encoding/binary"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/adaptertest/smbharness"
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
)

// validating is a connection that negotiated what the captured
// VALIDATE_NEGOTIATE_INFO says of it, and that request.
func validating(t *testing.T) (*protocol.State, []byte) {
	t.Helper()
	conn := &protocol.Conn{}
	conn.Negotiated.Store(protocol.NewNegotiated(0x0302, protocol.Client{
		GUID: id16("46e797637902924495226fa136491bf4"), SecurityMode: 3, Capabilities: 0x7f, Dialects: []uint16{0x0300, 0x0302},
	}, nil, nil))
	return &protocol.State{Conn: conn}, golden(t, "samba-ioctl-validatenegotiate-request")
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

// What every control code is held to before its own handler: each request is
// refused, one that breaks two rules as the first has it, and none closes the
// connection, which a request run here has none of (MS-SMB2 3.3.5.15,
// 3.3.5.2.5).
func TestAnIoctlIsCheckedBeforeItsControlCode(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	const ( // the fields' offsets, from MS-SMB2 2.2.1.2 and 2.2.31
		creditCharge = 6
		ctlCode      = wire.HeaderLen + 4
		fileID       = wire.HeaderLen + 8
		maxInput     = wire.HeaderLen + 32
		outputCount  = wire.HeaderLen + 40
		maxOutput    = wire.HeaderLen + 44
		flags        = wire.HeaderLen + 48
	)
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
