package v4

import (
	"bytes"
	"encoding/binary"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfsharness"
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// The operation codes, statuses and attribute numbers the SETATTR and ACCESS
// tests read, written from RFC 8881 sections 16.2, 15.1, 5.6 and 5.7 and RFC
// 7862 section 12.1 rather than taken from the package or from wire.
const (
	codeAccess  = 3
	codeSetAttr = 34

	statusIsDir       = 21
	statusFBig        = 27
	statusBadStateid  = 10025
	statusAttrNotSupp = 10032
	statusBadOwner    = 10039
	statusWrongType   = 10083

	bitType           = 1
	bitSize           = 4
	bitHidden         = 25
	bitMode           = 33
	bitOwner          = 36
	bitOwnerGroup     = 37
	bitTimeAccessSet  = 48
	bitTimeModifySet  = 54
	bitChangeAttrType = 79
	bitSecLabel       = 80
)

// setattrDue is a SETATTR due its one SetAttr, its Find calls outside the
// rule; setattrRefused is one due no call, its Find calls outside the rule.
var (
	setattrDue     = adaptertest.Expect{Call: vfs.OpSetAttr, NamesPrincipal: true}
	setattrRefused = adaptertest.Expect{NamesPrincipal: true}
)

// mask is a bitmap4 of the attribute numbers given, in as many words as the
// highest needs (RFC 8881 section 3.3.7).
func mask(bits ...int) []uint32 {
	var m []uint32
	for _, b := range bits {
		for len(m) <= b/32 {
			m = append(m, 0)
		}
		m[b/32] |= 1 << (b % 32)
	}
	return m
}

// fattrVals is a fattr4 by hand: bits' mask, then attrlist4 holding vals.
func fattrVals(vals []byte, bits ...int) []byte {
	m := mask(bits...)
	return append(append(words(uint32(len(m))), words(m...)...), opaque(vals)...)
}

// The special stateids, and the current stateid NFSv4.1 names (RFC 8881
// section 8.2.3), as stateid4's bytes.
var (
	anonymous = make([]byte, 16)
	bypass    = bytes.Repeat([]byte{0xff}, 16)
)

// stateid is a stateid4's bytes: seqid, then other filled with fill.
func stateid(seqid uint32, fill byte) []byte {
	return append(words(seqid), bytes.Repeat([]byte{fill}, 12)...)
}

// u64 is an XDR unsigned hyper.
func u64(v uint64) []byte { return words(uint32(v>>32), uint32(v)) }

// clientTime is a settime4 of SET_TO_CLIENT_TIME4 and t (RFC 8881 section
// 3.3.3); serverTime is SET_TO_SERVER_TIME4.
func clientTime(t time.Time) []byte {
	return append(append(words(1), u64(uint64(t.Unix()))...), words(uint32(t.Nanosecond()))...)
}

var serverTime = words(0)

// member runs the member code over args as c at minor version minor on the
// current filehandle fh, due e, and answers its result.
func member(t *testing.T, rn *adaptertest.Runner, c vfs.Call, minor core.Version, fh vfs.Handle, code uint32, args []byte, e adaptertest.Expect) []byte {
	t.Helper()
	cp := newCompound(t, rn, c, minor)
	cp.state().Cur.FH = fh
	return nfsharness.Member(t, rn, cp.members, code, cp.r, args, e)
}

// file is the file h names as the service holds it.
func file(t *testing.T, rn *adaptertest.Runner, h vfs.Handle) vfs.File {
	t.Helper()
	f, err := rn.Mem.GetAttr(t.Context(), rn.Mem.Admin(), h)
	if err != nil {
		t.Fatalf("GetAttr: %v", err)
	}
	return f
}

// newFile creates name in the share's root as the administrator.
func newFile(t *testing.T, rn *adaptertest.Runner, name string, a vfs.CreateArgs) vfs.Handle {
	t.Helper()
	made, err := rn.Mem.Create(t.Context(), rn.Mem.Admin(), rn.Mem.Store.Root, []byte(name), a)
	if err != nil {
		t.Fatalf("Create %s: %v", name, err)
	}
	return made.Handle
}

// setFile sets a on h as the administrator, through the service directly.
func setFile(t *testing.T, rn *adaptertest.Runner, h vfs.Handle, a vfs.Attrs) {
	t.Helper()
	if _, err := rn.Mem.SetAttr(t.Context(), rn.Mem.Admin(), vfs.Target{H: h}, vfs.AttrChange{Attrs: a}); err != nil {
		t.Fatalf("SetAttr: %v", err)
	}
}

// A SETATTR of size, mode, owner, owner_group, time_access_set to the
// server's time and time_modify_set to the client's reaches the file as one
// SetAttr, its owner and group found by Find: the size, mode, owner and group
// as sent, the modify time as given and the access time the service's, which
// it draws one microsecond past a stored time ahead of every clock, so a time
// the handler read from a clock of its own shows. The reply names every
// attribute as set (RFC 8881 section 18.30, RFC 21 section 11.3).
func TestSetattrSetsEveryAttributeAsOneChange(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	alice := adaptertest.OtherUser(t, rn.Mem)
	h := newFile(t, rn, "f", vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: vfs.Attrs{}.WithMode(0o644)})
	ahead := time.Unix(4_102_444_800, 0) // 2100
	past := time.Unix(315_532_800, 123_456_789)
	setFile(t, rn, h, vfs.Attrs{}.WithAccess(ahead))
	owner, err := rn.Mem.Spell(t.Context(), alice.Identity.Evidence.Principal, vfs.SchemeOwner)
	if err != nil {
		t.Fatalf("Spell alice: %v", err)
	}

	vals := append(u64(9), words(0o600)...)
	vals = append(vals, opaque([]byte(owner.Text))...)
	vals = append(vals, opaque([]byte("0"))...)
	vals = append(vals, serverTime...)
	vals = append(vals, clientTime(past)...)
	bits := []int{bitSize, bitMode, bitOwner, bitOwnerGroup, bitTimeAccessSet, bitTimeModifySet}
	got := member(t, rn, rn.Mem.Admin(), 0, h, codeSetAttr, append(anonymous, fattrVals(vals, bits...)...), setattrDue)

	m := mask(bits...)
	if want := append(opHead(codeSetAttr, statusOK), append(words(uint32(len(m))), words(m...)...)...); !bytes.Equal(got, want) {
		t.Errorf("SETATTR answered %x, want %x", got, want)
	}
	f := file(t, rn, h)
	if f.Size != 9 || f.Mode != 0o600 || f.Owner != alice.Identity.Evidence.Principal {
		t.Errorf("size %d, mode %o, owner %v; want 9, 600 and alice %v", f.Size, f.Mode, f.Owner, alice.Identity.Evidence.Principal)
	}
	if s, err := rn.Mem.Spell(t.Context(), f.Group, vfs.SchemeGID); err != nil || s.Num != 0 {
		t.Errorf("the group spells gid %d, %v; want 0", s.Num, err)
	}
	if want := ahead.Add(time.Microsecond); !f.Access.Equal(want) {
		t.Errorf("access time %v, want the server's %v", f.Access, want)
	}
	if !f.Modify.Equal(past) {
		t.Errorf("modify time %v, want the client's %v as given", f.Modify, past)
	}
}

// A SetAttr applied in part answers its error with the attributes it
// applied, and a failure applying nothing with none (RFC 8881 section
// 18.30.4): a size and a mode whose truncate failed once the mode was set are
// NFS4ERR_IO naming the mode alone.
func TestSetattrAppliedInPartAnswersWhatItSet(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	h := newFile(t, rn, "f", vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: vfs.Attrs{}.WithMode(0o644)})
	args := append(anonymous, fattrVals(append(u64(9), words(0o600)...), bitSize, bitMode)...)
	for _, c := range []struct {
		name string
		err  error
		set  []int
	}{
		{"the mode applied, the truncate failed", &vfs.PartialError{Applied: vfs.AttrMode, Err: vfs.ErrIO}, []int{bitMode}},
		{"nothing applied", vfs.ErrIO, nil},
	} {
		rn.Faults.Fail(vfs.OpSetAttr, c.err)
		m := mask(c.set...)
		want := append(opHead(codeSetAttr, statusIO), append(words(uint32(len(m))), words(m...)...)...)
		if got := member(t, rn, rn.Mem.Admin(), 1, h, codeSetAttr, args, setattrDue); !bytes.Equal(got, want) {
			t.Errorf("SETATTR of size and mode, %s: answered %x, want %x", c.name, got, want)
		}
	}
}

// An owner or owner_group string is answered as Find answers it under the
// owner schemes, the adapter parsing none of it: a string Find finds sets the
// file's owner or group to that principal, and one Find refuses
// ErrUnknownPrincipal is NFS4ERR_BADOWNER with no SetAttr and the file
// unchanged. The table holds numbers in and out of canonical decimal, held
// and not, a name with its domain in either case, and names no principal
// holds (RFC 21 section 11.5, RFC 18 section 4.5).
func TestSetattrOwnerStringsAreFindsAnswer(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	admin := rn.Mem.Admin()
	alice := adaptertest.OtherUser(t, rn.Mem)
	spelled, err := rn.Mem.Spell(t.Context(), alice.Identity.Evidence.Principal, vfs.SchemeOwner)
	if err != nil {
		t.Fatalf("Spell alice: %v", err)
	}
	_, domain, _ := strings.Cut(spelled.Text, "@")
	h := newFile(t, rn, "f", vfs.CreateArgs{Kind: vfs.CreateRegular})
	start := file(t, rn, h)
	for _, c := range []struct {
		s     string
		bit   int
		found bool // a test of the table: what Find is expected to answer
	}{
		{"1000", bitOwner, true}, // no record's: the number's own
		{"1001", bitOwner, true}, // alice's uid
		{"100", bitOwner, true},  // the administrator's
		{"007", bitOwner, false},
		{"0100", bitOwner, false},
		{"+5", bitOwner, false},
		{"4294967296", bitOwner, false},
		{"-1", bitOwner, false},
		{"alice@" + domain, bitOwner, true},
		{"alice@" + strings.ToUpper(domain), bitOwner, true},
		{"ALICE@" + domain, bitOwner, true},
		{"carol@" + domain, bitOwner, false},
		{"0", bitOwnerGroup, true},
		{"100", bitOwnerGroup, true}, // the administrator's uid, no gid: the number's own
		{"staff@" + domain, bitOwnerGroup, false},
	} {
		setFile(t, rn, h, vfs.Attrs{}.WithOwner(start.Owner).WithGroup(start.Group))
		scheme := vfs.SchemeOwner
		if c.bit == bitOwnerGroup {
			scheme = vfs.SchemeOwnerGroup
		}
		p, ferr := rn.Mem.Find(t.Context(), admin, vfs.Spelling{Scheme: scheme, Text: c.s})
		if (ferr == nil) != c.found {
			t.Fatalf("%q: Find answered %v, %v; the table expects found %v", c.s, p, ferr, c.found)
		}
		e, status := setattrDue, uint32(statusOK)
		if ferr != nil {
			if !errors.Is(ferr, vfs.ErrUnknownPrincipal) {
				t.Fatalf("%q: Find answered %v, want ErrUnknownPrincipal", c.s, ferr)
			}
			status = statusBadOwner // the service finds the owner once it admits the SetAttr
		}
		got := member(t, rn, admin, 0, h, codeSetAttr, append(anonymous, fattrVals(opaque([]byte(c.s)), c.bit)...), e)
		if s := statusOf(got); s != status {
			t.Errorf("%q: SETATTR answered %d, want %d", c.s, s, status)
		}
		f := file(t, rn, h)
		owner, group := start.Owner, start.Group
		switch {
		case ferr == nil && c.bit == bitOwner:
			owner = p
		case ferr == nil:
			group = p
		}
		if f.Owner != owner || f.Group != group {
			t.Errorf("%q: owner %v, group %v; want %v, %v", c.s, f.Owner, f.Group, owner, group)
		}
	}
}

// A SETATTR's special stateids are read before any call: all zeros sets
// anything, all ones sets anything but size, and every other stateid whose
// other is all zeros or all ones, the current stateid where none is set among
// them, is NFS4ERR_BAD_STATEID with no call. A stateid never issued reaches
// the service, which refuses it NFS4ERR_BAD_STATEID. Each refusal leaves the
// file unchanged and its attrsset empty (RFC 8881 sections 8.2.3 and 18.30,
// RFC 21 section 5.2).
func TestSetattrReadsTheSpecialStateids(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	h := newFile(t, rn, "f", vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: vfs.Attrs{}.WithMode(0o644)})
	size := fattrVals(u64(7), bitSize)
	mode := fattrVals(words(0o600), bitMode)
	for _, c := range []struct {
		name    string
		stateid []byte
		attrs   []byte
		want    uint32
		call    bool // the stateid reaches the service
	}{
		{"all zeros, size", anonymous, size, statusOK, true},
		{"all ones, size", bypass, size, statusBadStateid, false},
		{"all ones, mode", bypass, mode, statusOK, true},
		{"the current stateid, mode", stateid(1, 0), mode, statusBadStateid, false},
		{"other zero, seqid 2, mode", stateid(2, 0), mode, statusBadStateid, false},
		{"other all ones, seqid 0, mode", stateid(0, 0xff), mode, statusBadStateid, false},
		{"one never issued, size", stateid(1, 0x5a), size, statusBadStateid, true},
		{"one never issued, mode", stateid(1, 0x5a), mode, statusBadStateid, true},
	} {
		setFile(t, rn, h, vfs.Attrs{}.WithMode(0o644).WithSize(0))
		e := setattrRefused
		if c.call {
			e = setattrDue
		}
		got := member(t, rn, rn.Mem.Admin(), 1, h, codeSetAttr, append(c.stateid, c.attrs...), e)
		if c.want != statusOK {
			if want := append(opHead(codeSetAttr, c.want), words(0)...); !bytes.Equal(got, want) {
				t.Errorf("%s: SETATTR answered %x, want %x", c.name, got, want)
			}
			if f := file(t, rn, h); f.Size != 0 || f.Mode != 0o644 {
				t.Errorf("%s: size %d, mode %o after the refusal; want 0 and 644", c.name, f.Size, f.Mode)
			}
			continue
		}
		if s := statusOf(got); s != statusOK {
			t.Errorf("%s: SETATTR answered %d, want NFS4_OK", c.name, s)
		}
	}
}

// A SETATTR whose mask names an attribute not served at its minor version,
// sec_label, change_attr_type before NFSv4.2, or a bit in a fourth word,
// beside mode, is NFS4ERR_ATTRNOTSUPP, a read-only attribute or one this
// server does not set NFS4ERR_INVAL, a size past the largest file
// NFS4ERR_FBIG and a time of a billion nanoseconds NFS4ERR_INVAL, each with
// no call and its attrsset empty; the refusal is the handler's, so it is
// never the NFS4ERR_BADXDR a decode error would answer (RFC 8881 sections
// 5.5 and 18.30.4, RFC 21 section 11).
func TestSetattrRefusesWhatItDoesNotSet(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	h := newFile(t, rn, "f", vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: vfs.Attrs{}.WithMode(0o644)})
	mode := words(0o600)
	for _, c := range []struct {
		name  string
		minor core.Version
		attrs []byte
		want  uint32
	}{
		{"sec_label beside mode", 2, fattrVals(append(mode, opaque([]byte("label"))...), bitMode, bitSecLabel), statusAttrNotSupp},
		{"change_attr_type beside mode at 1", 1, fattrVals(append(mode, words(0)...), bitMode, bitChangeAttrType), statusAttrNotSupp},
		{"a fourth word's bit beside mode", 0, fattrVals(append(mode, words(0)...), bitMode, 96), statusAttrNotSupp},
		{"attribute 1000 beside mode", 0, fattrVals(append(mode, words(0)...), bitMode, 1000), statusAttrNotSupp},
		{"change_attr_type at 2", 2, fattrVals(words(4), bitChangeAttrType), statusInval},
		{"type", 0, fattrVals(words(1), bitType), statusInval},
		{"hidden", 0, fattrVals(words(1), bitHidden), statusInval},
		{"a size of 2^63", 0, fattrVals(u64(1<<63), bitSize), statusFBig},
		{"a time of a billion nanoseconds", 1, fattrVals(words(1, 0, 1, 1_000_000_000), bitTimeModifySet), statusInval},
	} {
		got := member(t, rn, rn.Mem.Admin(), c.minor, h, codeSetAttr, append(anonymous, c.attrs...), setattrRefused)
		if want := append(opHead(codeSetAttr, c.want), words(0)...); !bytes.Equal(got, want) {
			t.Errorf("%s: SETATTR answered %x, want %x", c.name, got, want)
		}
		if f := file(t, rn, h); f.Mode != 0o644 {
			t.Errorf("%s: mode %o after the refusal, want 644", c.name, f.Mode)
		}
	}
}

// A SETATTR of size on a file that holds no content, made through the
// service, is answered from the service's TypeError and the minor version:
// on a symbolic link or a FIFO NFS4ERR_INVAL at minor version 0 and on a
// directory NFS4ERR_ISDIR, each NFS4ERR_WRONG_TYPE from 1, never the
// NFS4ERR_SYMLINK SETATTR's valid errors lack; the call is made and refused,
// its attrsset empty (RFC 21 section 11.5, RFC 8881 section 15.2, RFC 7530
// section 13.2).
func TestSetattrSizeOfAFileWithNoContent(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	for _, c := range []struct {
		name string
		args vfs.CreateArgs
		want [2]uint32 // at minor versions 0 and 1
	}{
		{"a symbolic link", vfs.CreateArgs{Kind: vfs.CreateSymlink, Target: []byte("x")}, [2]uint32{statusInval, statusWrongType}},
		{"a FIFO", vfs.CreateArgs{Kind: vfs.CreateFifo}, [2]uint32{statusInval, statusWrongType}},
		{"a directory", vfs.CreateArgs{Kind: vfs.CreateDir}, [2]uint32{statusIsDir, statusWrongType}},
	} {
		h := newFile(t, rn, c.name, c.args)
		for minor, want := range c.want {
			got := member(t, rn, rn.Mem.Admin(), core.Version(minor), h, codeSetAttr, append(anonymous, fattrVals(u64(7), bitSize)...), setattrDue)
			if w := append(opHead(codeSetAttr, want), words(0)...); !bytes.Equal(got, w) {
				t.Errorf("minor %d: SETATTR of size on %s answered %x, want %x", minor, c.name, got, w)
			}
		}
	}
}

// The SETATTR of knfsd's NFSv4.2 capture, both times set to the server's under
// the anonymous stateid, answers knfsd's result, its attrsset the two bits
// set (RFC 20 section 5.4).
func TestSetattrAnswersAsKnfsd(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	h := newFile(t, rn, "f", vfs.CreateArgs{Kind: vfs.CreateRegular})
	// The captured compound: SEQUENCE, PUTFH, SETATTR and GETATTR. SETATTR's
	// operation code is at 152 and its arguments run to GETATTR's code at
	// 196; its result in the reply runs from 88 to GETATTR's code at 108.
	call, reply := golden(t, "knfsd-nfs4-nfs42-setattr-call"), golden(t, "knfsd-nfs4-nfs42-setattr-reply")
	if op, next := binary.BigEndian.Uint32(call[152:]), binary.BigEndian.Uint32(call[196:]); op != codeSetAttr || next != 9 {
		t.Fatalf("the capture's codes read %d and %d, want SETATTR 34 then GETATTR 9", op, next)
	}
	got := member(t, rn, rn.Mem.Admin(), 2, h, codeSetAttr, call[156:196], setattrDue)
	if want := reply[88:108]; !bytes.Equal(got, want) {
		t.Errorf("SETATTR answered %x, knfsd %x", got, want)
	}
}

// A SETATTR of size on a file an SMB client marked read-only reaches SetAttr,
// which refuses it, and is answered NFS4ERR_ACCESS with attrsset empty and
// the size unchanged, for the administrator and for alice, whom the file's
// mode lets write (RFC 21 section 11.3, RFC 7 section 7.9).
func TestSetattrSizeOfAReadOnlyFileIsAccess(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	alice := grantedUser(t, rn)
	h := newFile(t, rn, "f", vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: vfs.Attrs{}.WithMode(0o666)})
	setFile(t, rn, h, vfs.Attrs{}.WithFlags(vfs.FlagReadOnly))
	for _, cl := range []struct {
		name string
		c    vfs.Call
	}{{"the administrator", rn.Mem.Admin()}, {"alice", alice}} {
		for minor := range core.Version(2) {
			got := member(t, rn, cl.c, minor, h, codeSetAttr, append(anonymous, fattrVals(u64(7), bitSize)...), setattrDue)
			if want := append(opHead(codeSetAttr, statusAccess), words(0)...); !bytes.Equal(got, want) {
				t.Errorf("minor %d: SETATTR of size on a read-only file by %s answered %x, want %x", minor, cl.name, got, want)
			}
			if size := file(t, rn, h).Size; size != 0 {
				t.Errorf("minor %d: after %s's refused SETATTR the file's size is %d, want 0", minor, cl.name, size)
			}
		}
	}
}

// A SETATTR of owner and owner_group "4242", a number no record holds, sets
// the bare number, and GETATTR answers "4242" for both, as NFSv3's
// attributes carry it (RFC 18 section 4.3).
func TestSetattrOwnerToAnIDNoRecordHolds(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	admin := rn.Mem.Admin()
	h := newFile(t, rn, "f", vfs.CreateArgs{Kind: vfs.CreateRegular})
	args := append(anonymous, fattrVals(append(opaque([]byte("4242")), opaque([]byte("4242"))...), bitOwner, bitOwnerGroup)...)
	if got := member(t, rn, admin, 1, h, codeSetAttr, args, setattrDue); statusOf(got) != statusOK {
		t.Fatalf("SETATTR of owner and owner_group 4242 answered %x, want NFS4_OK", got)
	}
	want := attrsResult([]int{bitOwner, bitOwnerGroup}, opaque([]byte("4242")), opaque([]byte("4242")))
	if got := getattr(t, rn, admin, 1, h, bitOwner, bitOwnerGroup); !bytes.Equal(got, want) {
		t.Errorf("GETATTR of the owners after SETATTR of 4242 answered %x, want %x", got, want)
	}
}
