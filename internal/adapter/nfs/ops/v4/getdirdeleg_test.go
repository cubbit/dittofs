package v4

import (
	"bytes"
	"slices"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest/memory"
)

const (
	codeGetDirDelegation = 46
	codeWantDelegation   = 56
)

// gddArgs is a GET_DIR_DELEGATION4args by hand: no signal asked, empty
// bitmaps and zero delays (RFC 8881 section 18.39.1).
var gddArgs = words(
	0,       // gdda_signal_deleg_avail: false
	0,       // gdda_notification_types: no word
	0, 0, 0, // gdda_child_attr_delay
	0, 0, 0, // gdda_dir_attr_delay
	0, // gdda_child_attributes: no word
	0, // gdda_dir_attributes: no word
)

// gddArgsAttr1000 is gddArgs asking attribute 1000, numbered past every
// attribute, of children and of the directory.
var gddArgsAttr1000 = slices.Concat(
	words(0, 0, 0, 0, 0, 0, 0, 0),
	bitmap(1000),
	bitmap(1000),
)

// GET_DIR_DELEGATION with a current filehandle, a directory's or a file's,
// answers the hand-written reply, NFS4_OK, GDD4_UNAVAIL and
// will_signal_deleg_avail false, at NFSv4.1 and NFSv4.2, with no mutating
// call, also when it asks attribute 1000. A GDD4_OK, a promise to signal or a mutating call fails here (RFC 21
// section 5.3).
func TestGetDirDelegationIsUnavailable(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	f := newFile(
		t,
		rn,
		"f",
		vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: vfs.Attrs{}.WithMode(0o644)},
	)
	want := golden(t, "codec-get-dir-delegation-unavail")

	for _, minor := range []core.Version{1, 2} {
		for _, c := range []struct {
			name string
			fh   vfs.Handle
		}{
			{"the root directory", rn.Mem.Store.Root},
			{"a file", f},
		} {
			got := member(
				t,
				rn,
				rn.Mem.Admin(),
				minor,
				c.fh,
				codeGetDirDelegation,
				gddArgs,
				adaptertest.Expect{},
			)
			if !bytes.Equal(got, want) {
				t.Errorf(
					"GET_DIR_DELEGATION on %s at NFSv4.%d answered %x, want %x",
					c.name,
					minor,
					got,
					want,
				)
			}
			got = member(
				t,
				rn,
				rn.Mem.Admin(),
				minor,
				c.fh,
				codeGetDirDelegation,
				gddArgsAttr1000,
				adaptertest.Expect{},
			)
			if !bytes.Equal(got, want) {
				t.Errorf(
					"GET_DIR_DELEGATION asking attribute 1000 on %s at NFSv4.%d answered %x, want %x",
					c.name,
					minor,
					got,
					want,
				)
			}
		}
	}
}

// WANT_DELEGATION answers the hand-written reply, NFS4ERR_NOTSUPP alone, at
// NFSv4.1 and NFSv4.2, whatever its arguments, with no mutating call (RFC 21
// section 5.3). Its row and GET_DIR_DELEGATION's serve minor versions 1 and 2
// alone, so NFSv4.0 meets NFS4ERR_OP_ILLEGAL; GET_DIR_DELEGATION needs a
// current filehandle, so the pipeline answers NFS4ERR_NOFILEHANDLE without
// one, and neither is a release, a flush or cacheable.
func TestWantDelegationIsNotSupported(t *testing.T) {
	rn := adaptertest.NewRunner(t)

	want := golden(t, "codec-want-delegation-notsupp")
	for _, minor := range []core.Version{1, 2} {
		got := member(
			t,
			rn,
			rn.Mem.Admin(),
			minor,
			rn.Mem.Store.Root,
			codeWantDelegation,
			words(1, 2, 3),
			adaptertest.Expect{},
		)
		if !bytes.Equal(got, want) {
			t.Errorf("WANT_DELEGATION at NFSv4.%d answered %x, want %x", minor, got, want)
		}
	}

	members := Table(&Handlers{}).Ops[wire.ProcCompound].Members
	for _, c := range []struct {
		code  uint32
		name  string
		needs core.Needs
	}{
		{codeGetDirDelegation, "GET_DIR_DELEGATION", core.NeedsFH},
		{codeWantDelegation, "WANT_DELEGATION", core.NeedsNothing},
	} {
		op := members.Ops[c.code]
		if op == nil {
			t.Errorf("no row serves %s, code %d", c.name, c.code)
			continue
		}

		if op.Name != c.name {
			t.Errorf("code %d's row is named %s, want %s", c.code, op.Name, c.name)
		}

		if want := (core.Range{First: 1, Last: 2}); op.Versions != want {
			t.Errorf("%s serves minor versions %+v, want %+v", c.name, op.Versions, want)
		}

		s, _, _, _ := members.Errors.Map(core.ErrVersion, op, 0)
		if s != core.Status(wire.NFS4ErrOpIllegal) {
			t.Errorf("%s at NFSv4.0 answers %d, want NFS4ERR_OP_ILLEGAL", c.name, s)
		}

		if op.Needs != c.needs {
			t.Errorf("%s needs %#x, want %#x", c.name, op.Needs, c.needs)
		}

		if op.Role != core.RoleNone || op.Cacheable {
			t.Errorf(
				"%s's role while draining is %d and cacheable %v, want %d and false",
				c.name,
				op.Role,
				op.Cacheable,
				core.RoleNone,
			)
		}
	}
}

// GET_DIR_DELEGATION is admitted at its own call, as every operation naming
// a handle is: over AUTH_SYS on a share requiring Kerberos it is
// NFS4ERR_WRONGSEC alone, and on a quiesced share and on one being removed,
// which stands in for a disabled share, it is the status GETATTR of the same
// handle meets, never GDD4_UNAVAIL. A handler answering without its call
// fails here (RFC 20 section 4.10, RFC 21 section 11.5).
func TestGetDirDelegationIsAdmitted(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	krb, krbRoot := rn.Mem.AddShare(t, "krb", "/krb")
	rn.Mem.Admit(t, krb, memory.Policy{Flavors: []string{"kerberos"}, MinProof: "ticket"})

	got := member(
		t,
		rn,
		claiming(rn, 0),
		1,
		krbRoot,
		codeGetDirDelegation,
		gddArgs,
		adaptertest.Expect{},
	)
	if want := opHead(codeGetDirDelegation, statusWrongSec); !bytes.Equal(got, want) {
		t.Errorf(
			"GET_DIR_DELEGATION over AUTH_SYS on a Kerberos share answered %x, want %x",
			got,
			want,
		)
	}

	for _, c := range []struct {
		name   string
		refuse func(vfs.ShareID)
		want   uint32
	}{
		{"quiesced", func(s vfs.ShareID) { rn.Mem.Quiesce(t, s) }, statusDelay},
		{"being removed", func(s vfs.ShareID) { rn.Mem.RemoveShare(t, s) }, statusStale},
	} {
		share, root := rn.Mem.AddShare(t, c.name, "/"+c.name)
		c.refuse(share)

		getattr := member(
			t,
			rn,
			rn.Mem.Admin(),
			1,
			root,
			codeGetAttr,
			words(0),
			adaptertest.Expect{},
		)
		if want := opHead(codeGetAttr, c.want); !bytes.Equal(getattr, want) {
			t.Fatalf("%s: GETATTR answered %x, want %x", c.name, getattr, want)
		}

		got := member(
			t,
			rn,
			rn.Mem.Admin(),
			1,
			root,
			codeGetDirDelegation,
			gddArgs,
			adaptertest.Expect{},
		)
		if want := opHead(codeGetDirDelegation, c.want); !bytes.Equal(got, want) {
			t.Errorf(
				"%s: GET_DIR_DELEGATION answered %x, want %x, GETATTR's status",
				c.name,
				got,
				want,
			)
		}
	}
}
