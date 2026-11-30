package v4

import (
	"bytes"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest/memory"
)

// The secinfo4 of each flavour, written from RFC 8881 section 18.29.2:
// AUTH_NONE and AUTH_SYS by number, and RPCSEC_GSS with the Kerberos V5
// OID, 1.2.840.113554.1.2.2, its 9 bytes and their padding, the default
// quality of protection and the service.
var (
	secNoneFlavor = words(0)
	secSysFlavor  = words(1)
	secKrb5       = gssFlavor(1)
	secKrb5i      = gssFlavor(2)
	secKrb5p      = gssFlavor(3)
)

func gssFlavor(service uint32) []byte {
	b := append(words(6), opaque([]byte{0x2a, 0x86, 0x48, 0x86, 0xf7, 0x12, 0x01, 0x02, 0x02})...)
	return append(b, words(0, service)...)
}

// secinfoResult is a SECINFO or SECINFO_NO_NAME success's result: the head,
// the count and each flavour.
func secinfoResult(code uint32, flavors ...[]byte) []byte {
	b := append(opHead(code, statusOK), words(uint32(len(flavors)))...)
	return append(b, bytes.Join(flavors, nil)...)
}

// SECINFO at a share's mount answers the share's flavours in the order the
// service answers them, as the hand-written vector lays them out; a success
// keeps the current filehandle over NFSv4.0 and consumes it from NFSv4.1 on,
// NeedsFH lowered so core refuses a GETFH after it (RFC 21 section 7.4, RFC
// 7530 section 16.31.4, RFC 8881 section 2.6.3.1.1.8).
func TestSecInfoAnswersTheSharesFlavours(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	for minor := range core.Version(3) {
		c := newCompound(t, rn, rn.Mem.Admin(), minor)
		c.want("PUTROOTFH", codePutRootFH, nil, statusOK)
		root := c.state().Cur.FH
		if got, want := c.do(codeSecInfo, opaque([]byte("data"))), golden(t, "rfc-nfs4-secinfo-result"); !bytes.Equal(got, want) {
			t.Errorf("minor %d: SECINFO answered %x, want %x", minor, got, want)
		}
		kept := c.state().Cur.FH != nil && c.r.Level&core.NeedsFH != 0
		switch {
		case minor == 0 && (!kept || !bytes.Equal(c.state().Cur.FH, root)):
			t.Errorf("minor 0: SECINFO left the current filehandle %x, Level %#x, want the pseudo-root's %x kept", c.state().Cur.FH, c.r.Level, root)
		case minor > 0 && (c.state().Cur.FH != nil || c.r.Level&core.NeedsFH != 0):
			t.Errorf("minor %d: SECINFO left the current filehandle %x, Level %#x, want none and NeedsFH lowered", minor, c.state().Cur.FH, c.r.Level)
		}
	}
}

// SECINFO of a pseudo directory above a Kerberos-only share and a share
// admitting AUTH_SYS lists both shares' flavours, none added and none
// dropped; SECINFO of the Kerberos-only share over AUTH_SYS, whose LOOKUP
// into it is NFS4ERR_WRONGSEC, answers the share's flavours, never
// NFS4ERR_WRONGSEC, since SecInfo is admitted without the share's minimums
// (RFC 21 section 7.4, RFC 8881 section 2.6.3.1.1.5).
func TestSecInfoAnswersWhatTheCallerCanMeet(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	admin, alice := rn.Mem.Admin(), adaptertest.OtherUser(t, rn.Mem)
	krb, _ := rn.Mem.AddShare(t, "krb", "/sec/krb")
	rn.Mem.Admit(t, krb, memory.Policy{Flavors: []string{"kerberos"}, MinProof: "ticket"})
	rn.Mem.Grant(t, krb, alice.Identity.Evidence.Principal)
	sys, _ := rn.Mem.AddShare(t, "sys", "/sec/sys")
	rn.Mem.Admit(t, sys, memory.Policy{Flavors: []string{"sys"}})

	c := newCompound(t, rn, admin, 0)
	c.want("PUTROOTFH", codePutRootFH, nil, statusOK)
	got := c.do(codeSecInfo, opaque([]byte("sec")))
	// The shares below are listed in the service's order, which their IDs
	// set.
	krbFirst := secinfoResult(codeSecInfo, secKrb5p, secKrb5i, secKrb5, secSysFlavor)
	sysFirst := secinfoResult(codeSecInfo, secSysFlavor, secKrb5p, secKrb5i, secKrb5)
	if !bytes.Equal(got, krbFirst) && !bytes.Equal(got, sysFirst) {
		t.Errorf("SECINFO above both shares answered %x, want %x or %x", got, krbFirst, sysFirst)
	}

	// alice over AUTH_SYS: her uid claimed, proving nothing.
	uid, err := rn.Mem.Spell(t.Context(), alice.Identity.Evidence.Principal, vfs.SchemeUID)
	if err != nil {
		t.Fatalf("Spell: %v", err)
	}
	sysCall := vfs.Call{Identity: vfs.Identity{Proof: vfs.ProofClaimed, Claims: vfs.Claims{UID: uid.Num, GID: uid.Num}, Client: alice.Identity.Client}, Caps: vfs.NFSv4Caps}
	c = newCompound(t, rn, sysCall, 0)
	c.want("PUTROOTFH", codePutRootFH, nil, statusOK)
	c.want(`LOOKUP "sec"`, codeLookup, opaque([]byte("sec")), statusOK)
	c.want(`LOOKUP "krb" over AUTH_SYS`, codeLookup, opaque([]byte("krb")), statusWrongSec)
	if got, want := c.do(codeSecInfo, opaque([]byte("krb"))), secinfoResult(codeSecInfo, secKrb5p, secKrb5i, secKrb5); !bytes.Equal(got, want) {
		t.Errorf(`SECINFO of "krb" over AUTH_SYS answered %x, want %x`, got, want)
	}
}

// SECINFO_NO_NAME of the current filehandle answers a share's flavours as
// knfsd answered one admitting AUTH_SYS alone, and of the parent, from a
// pseudo directory, the pseudo-root's, every flavour of the shares below it;
// each success consumes the current filehandle; a style that is neither is
// NFS4ERR_INVAL (RFC 8881 sections 18.45 and 2.6.3.1.1.8).
func TestSecInfoNoNameStyles(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	admin := rn.Mem.Admin()
	share, root := rn.Mem.AddShare(t, "s", "/only/s")
	rn.Mem.Admit(t, share, memory.Policy{Flavors: []string{"sys"}})
	captured := golden(t, "knfsd-nfs4-nfs41-secinfononame-reply")

	c := newCompound(t, rn, admin, 1)
	c.want("PUTFH of the share's root", codePutFH, opaque(root), statusOK)
	if got, want := c.do(codeSecInfoNoName, words(0)), captured[len(captured)-16:]; !bytes.Equal(got, want) {
		t.Errorf("SECINFO_NO_NAME of the current filehandle answered %x, knfsd %x", got, want)
	}
	if c.state().Cur.FH != nil || c.r.Level&core.NeedsFH != 0 {
		t.Errorf("SECINFO_NO_NAME left the current filehandle %x, Level %#x, want none", c.state().Cur.FH, c.r.Level)
	}

	// Above /only/s and /data, the pseudo-root lists AUTH_SYS first from
	// either share, then the rest of /data's.
	c = newCompound(t, rn, admin, 1)
	c.want("PUTROOTFH", codePutRootFH, nil, statusOK)
	c.want(`LOOKUP "only"`, codeLookup, opaque([]byte("only")), statusOK)
	if got, want := c.do(codeSecInfoNoName, words(1)), golden(t, "rfc-nfs4-secinfo-result"); !bytes.Equal(got[8:], want[8:]) || statusOf(got) != statusOK {
		t.Errorf("SECINFO_NO_NAME of the parent answered %x, want %x past the head", got, want)
	}
	c.want("SECINFO_NO_NAME of a style that is none", codeSecInfoNoName, words(2), statusInval)
}

// Every flavour the service answers is a secinfo4 or a named refusal: the
// five NFS spells in order, NTLM left out, a flavour no constant names and a
// list past the five refused, never encoded as something else (RFC 21
// sections 7.4 and 12, N26).
func TestSecinfoOfIsTotal(t *testing.T) {
	encode := func(t *testing.T, fs []secinfo4) []byte {
		t.Helper()
		out := &resources.Buf{}
		if err := (&secinfoResOk{Flavors: fs}).EncodeWire(1, out); err != nil {
			t.Fatalf("encode: %v", err)
		}
		return out.B
	}
	for _, c := range []struct {
		name string
		in   []vfs.AuthFlavor
		want [][]byte
	}{
		{"every NFS flavour", []vfs.AuthFlavor{vfs.FlavorNone, vfs.FlavorSys, vfs.FlavorKrb5, vfs.FlavorKrb5i, vfs.FlavorKrb5p},
			[][]byte{secNoneFlavor, secSysFlavor, secKrb5, secKrb5i, secKrb5p}},
		{"in the service's order", []vfs.AuthFlavor{vfs.FlavorKrb5p, vfs.FlavorSys}, [][]byte{secKrb5p, secSysFlavor}},
		{"NTLM left out", []vfs.AuthFlavor{vfs.FlavorNTLM, vfs.FlavorSys, vfs.FlavorNTLM}, [][]byte{secSysFlavor}},
		{"NTLM alone", []vfs.AuthFlavor{vfs.FlavorNTLM}, nil},
		{"none", nil, nil},
	} {
		fs, err := secinfoOf(c.in)
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		if got, want := encode(t, fs), append(words(uint32(len(c.want))), bytes.Join(c.want, nil)...); !bytes.Equal(got, want) {
			t.Errorf("%s: %v encodes as %x, want %x", c.name, c.in, got, want)
		}
	}
	for _, c := range []struct {
		name string
		in   []vfs.AuthFlavor
	}{
		{"the zero flavour", []vfs.AuthFlavor{0}},
		{"a flavour past NTLM", []vfs.AuthFlavor{vfs.FlavorNTLM + 1}},
		{"six flavours", []vfs.AuthFlavor{vfs.FlavorSys, vfs.FlavorSys, vfs.FlavorSys, vfs.FlavorSys, vfs.FlavorSys, vfs.FlavorSys}},
	} {
		if fs, err := secinfoOf(c.in); err == nil {
			t.Errorf("%s: %v maps to %+v, want a refusal", c.name, c.in, fs)
		}
	}
}
