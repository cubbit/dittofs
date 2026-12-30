package dcerpc_test

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"unicode/utf16"

	"github.com/oiweiwei/go-msrpc/msrpc/dtyp"
	lsad "github.com/oiweiwei/go-msrpc/msrpc/lsad/lsarpc/v0"
	lsat "github.com/oiweiwei/go-msrpc/msrpc/lsat/lsarpc/v0"
	"github.com/oiweiwei/go-msrpc/ndr"

	"github.com/cubbit/dittofs/internal/adapter/smb/dcerpc"
	"github.com/cubbit/dittofs/internal/adapter/smb/dcerpc/lsarpc"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest/memory"
)

// The local security authority, called as the other services are.

// The opnums (MS-LSAT 3.1.4, MS-LSAD 3.1.4).
const (
	opClose, opOpen, opSids, opOpen2, opSids2, opNames3, opOpen3 = 0, 6, 15, 44, 57, 68, 130
)

// The statuses (MS-ERREF 2.3.1), and the faults (C706 appendix E).
const (
	someNotMapped    = 0x00000107
	ntInvalid        = 0xC000000D
	ntAccessDenied   = 0xC0000022
	noneMapped       = 0xC0000073
	ntNotSupported   = 0xC00000BB
	ntInternalError  = 0xC00000E5
	contextMismatch  = 0x1C00001A
	badStubData      = 0x000006F7
	operationUnknown = 0x1C010002
)

// The rights to a policy (MS-LSAD 2.2.1.1).
const (
	lookupRight  = 0x00000800
	viewRight    = 0x00000001
	createRight  = 0x00000010 // to create an account
	readRights   = 0x80000000
	runRights    = 0x20000000
	mostRights   = 0x02000000
	noSuchRight  = 0x00001000
	policyHandle = 20 // a context handle's bytes
)

// The types of an account (MS-LSAT 2.2.13).
const (
	aUser, aGroup, unknown = 1, 2, 8
	workstation            = 1 // LsapLookupWksta (MS-LSAT 2.2.16)
)

// unbounded runs every lookup, for a session that may ask any number.
func unbounded(find func() error) error { return find() }

// The sessions a pipe is opened by.
var (
	aSignedIn = dcerpc.Client{Lookup: unbounded}
	aGuest    = dcerpc.Client{Keyless: true, Lookup: unbounded}
	aNull     = dcerpc.Client{Keyless: true, Null: true, Lookup: unbounded}
)

// authority is a client's hold on a pipe of the local security authority, and
// the policy it opened there.
type authority struct {
	client
	policy *lsat.Handle
}

// policyOf opens a pipe of s as who, calling as c, and a policy on it with the
// right to look up names.
func policyOf(t testing.TB, s vfs.Service, c vfs.Call, who dcerpc.Client) authority {
	t.Helper()
	p := authority{client: dialAs(t, lsarpc.New(s), c, who)}
	h, status := p.open(lookupRight)
	if status != success {
		t.Fatalf("an open for the right to look up names is answered %#x", status)
	}
	p.policy = h
	return p
}

// open opens the policy for desired.
func (p client) open(desired uint32) (*lsat.Handle, uint32) {
	p.t.Helper()
	var got lsat.OpenPolicy2Response
	p.exchange(opOpen2, &lsat.OpenPolicy2Request{SystemName: `\\nas`, ObjectAttributes: &lsat.ObjectAttributes{}, DesiredAccess: desired}, &got)
	return got.Policy, uint32(got.Return)
}

func sidsOf(t testing.TB, sids ...string) *lsat.SIDEnumBuffer {
	t.Helper()
	b := &lsat.SIDEnumBuffer{Entries: uint32(len(sids))}
	for _, s := range sids {
		b.SIDInfo = append(b.SIDInfo, &lsat.SIDInformation{SID: parsed(t, s)})
	}
	return b
}

func parsed(t testing.TB, s string) *dtyp.SID {
	t.Helper()
	if s == "S-1-0-0" { // which Parse takes for none
		return &dtyp.SID{Revision: 1, SubAuthorityCount: 1, IDAuthority: &dtyp.SIDIDAuthority{Value: make([]byte, 6)}, SubAuthority: []uint32{0}}
	}
	var sid dtyp.SID
	if err := sid.Parse(s); err != nil {
		t.Fatalf("%s: %v", s, err)
	}
	return &sid
}

// found is an entry of a lookup's answer, as a test writes it: its type, its
// domain and that one's SID, empty for none, and its name or its SID.
type found struct {
	use               int
	domain, domainSID string
	text              string
}

// MarshalText is f as a failure shows it.
func (f found) MarshalText() ([]byte, error) {
	return fmt.Appendf(nil, "%q of %q %s, of type %d", f.text, f.domain, f.domainSID, f.use), nil
}

// in is the entry of use, text and the domain at index.
func in(t testing.TB, domains *lsat.ReferencedDomainList, use lsat.SIDNameUse, index int32, text string) found {
	t.Helper()
	f := found{use: int(use), text: text}
	if index == -1 {
		return f
	}
	if index < 0 || int(index) >= len(domains.Domains) {
		t.Fatalf("%q is of the domain %d of %d", text, index, len(domains.Domains))
	}
	d := domains.Domains[index]
	f.domain, f.domainSID = d.Name.Buffer, d.SID.String()
	return f
}

// sids2 looks sids up with LookupSids2, checking the count of those mapped.
func (p authority) sids2(sids ...string) ([]found, *lsat.ReferencedDomainList, uint32) {
	p.t.Helper()
	var got lsat.LookupSids2Response
	p.exchange(opSids2, &lsat.LookupSids2Request{Policy: p.policy, SIDEnumBuffer: sidsOf(p.t, sids...),
		TranslatedNames: &lsat.TranslatedNamesEx{}, LookupLevel: workstation, ClientRevision: 2}, &got)
	var all []found
	mapped := uint32(0)
	for _, n := range got.TranslatedNames.Names {
		if n.Flags != 0 {
			p.t.Errorf("%q has the flags %#x, want none", n.Name.Buffer, n.Flags)
		}
		if want := sizeOf(n.Name.Buffer); n.Name.Length != want {
			p.t.Errorf("%q is said to be %d bytes, want %d", n.Name.Buffer, n.Name.Length, want)
		}
		f := in(p.t, got.ReferencedDomains, n.Use, n.DomainIndex, n.Name.Buffer)
		if f.use != unknown {
			mapped++
		}
		all = append(all, f)
	}
	if got.MappedCount != mapped {
		p.t.Errorf("%d are said to be mapped, and %d are", got.MappedCount, mapped)
	}
	return all, got.ReferencedDomains, uint32(got.Return)
}

// sizeOf is the bytes an RPC_UNICODE_STRING states for s, of UTF-16 (MS-DTYP
// 2.3.10). go-msrpc reads a string by its array and compares neither.
func sizeOf(s string) uint16 { return uint16(2 * len(utf16.Encode([]rune(s)))) }

// asking is a LookupNames3 of names.
func (p authority) asking(names ...string) *lsat.LookupNames3Request {
	q := &lsat.LookupNames3Request{Policy: p.policy, Count: uint32(len(names)), TranslatedSIDs: &lsat.TranslatedSIDsEx2{},
		LookupLevel: workstation, ClientRevision: 2}
	for _, n := range names {
		size := sizeOf(n)
		q.Names = append(q.Names, &dtyp.UnicodeString{Length: size, MaximumLength: size, Buffer: n})
	}
	return q
}

// names3 is what q finds.
func (p authority) names3(q *lsat.LookupNames3Request) ([]found, uint32) {
	p.t.Helper()
	var got lsat.LookupNames3Response
	p.exchange(opNames3, q, &got)
	var all []found
	for _, n := range got.TranslatedSIDs.SIDs {
		text := ""
		if n.SID != nil && n.Use != unknown {
			text = n.SID.String()
		}
		all = append(all, in(p.t, got.ReferencedDomains, n.Use, n.DomainIndex, text))
	}
	return all, uint32(got.Return)
}

// nobody is the entry of a SID or of a name no principal has.
func nobody(text string) found { return found{use: unknown, text: text} }

const (
	testDomain = "S-1-5-21-1-2-3" // the domain of the SIDs memory gives its users
	noAccount  = testDomain + "-4040"
)

// The calls Samba's client was recorded making are answered as Samba answered
// them, but for the handle, which each server makes up, and for S-1-1-0, a
// well-known SID, which has no name here.
func TestCapturedPolicyCalls(t *testing.T) {
	s, _ := serving(t)
	p := dialAs(t, lsarpc.New(s), signedIn(s), aSignedIn)
	ask := func(name string, opnum uint16, h []byte) []byte {
		t.Helper()
		q := slices.Clone(captured(t, name+"-request"))
		copy(q, h)
		p.ask(opnum, q)
		got, fault := stub(t, p.drain())
		if fault != 0 {
			t.Fatalf("%s is answered the fault %#x", name, fault)
		}
		return got
	}
	opened := ask("openpolicy", opOpen, nil)
	want := slices.Clone(captured(t, "openpolicy-reply"))
	if len(opened) < policyHandle || bytes.Equal(opened[:policyHandle], make([]byte, policyHandle)) {
		t.Fatalf("an open is answered %x, want a handle", opened)
	}
	h := opened[:policyHandle]
	if copy(want, h); !bytes.Equal(opened, want) {
		t.Errorf("an open is answered\n  %x\nwant\n  %x", opened, want)
	}

	var got, samba lsat.LookupSIDsResponse
	decode(t, ask("lookupsids", opSids, h), &got)
	decode(t, captured(t, "lookupsids-reply"), &samba)
	names := func(r *lsat.LookupSIDsResponse) (all []found) {
		for _, n := range r.TranslatedNames.Names {
			all = append(all, in(t, r.ReferencedDomains, n.Use, n.DomainIndex, n.Name.Buffer))
		}
		return all
	}
	const wellKnown = 5
	same(t, "Samba's lookup", names(&samba), []found{{wellKnown, "", "S-1-1", "Everyone"}})
	same(t, "a lookup", names(&got), []found{nobody("S-1-1-0")})
	if got.MappedCount != 0 || uint32(got.Return) != noneMapped {
		t.Errorf("a lookup of a well-known SID maps %d with status %#x, want none and %#x", got.MappedCount, uint32(got.Return), noneMapped)
	}

	if closed := ask("closepolicy", opClose, h); !bytes.Equal(closed, captured(t, "closepolicy-reply")) {
		t.Errorf("a close is answered %x, want Samba's", closed)
	}
}

// words is an NDR message of 32-bit words, and of the bytes and strings among
// them, which are written as they lie.
func words(vs ...any) (b []byte) {
	for _, v := range vs {
		switch v := v.(type) {
		case int:
			b = le.AppendUint32(b, uint32(v))
		case []byte:
			b = append(b, v...)
		case string: // its characters after their three counts, aligned
			b = append(b, words(len(v), 0, len(v))...)
			for _, c := range []byte(v) {
				b = append(b, c, 0)
			}
			for len(b)%4 != 0 {
				b = append(b, 0)
			}
		}
	}
	return b
}

// The calls no recorded client made, their messages written by hand from the
// interfaces' definitions (MS-LSAT appendix A, MS-LSAD 3.1.4.4).
func TestLookupsByHandWrittenBytes(t *testing.T) {
	s, _ := serving(t)
	s.AddUser(t, "alice", 1000)
	p := dialAs(t, lsarpc.New(s), signedIn(s), aSignedIn)
	attributes := []any{24, 0, 0, 0, 0, 0} // their length, and null pointers
	alice := words(5, []byte{1, 5, 0, 0, 0, 0, 0, 5}, 21, 1, 2, 3, 1000)
	gone := words(5, []byte{1, 5, 0, 0, 0, 0, 0, 5}, 21, 1, 2, 3, 4040)
	parent := words(4, []byte{1, 4, 0, 0, 0, 0, 0, 5}, 21, 1, 2, 3)
	const ref = 0x00020000 // each pointer's, as unnumbered makes them
	lengths := func(s string) int { return len(s) * 2 * (1<<16 + 1) }
	const missing = noAccount

	ask := func(opnum uint16, q []byte) []byte {
		t.Helper()
		p.ask(opnum, q)
		got, fault := stub(t, p.drain())
		if fault != 0 {
			t.Fatalf("call %d is answered the fault %#x", opnum, fault)
		}
		return got
	}
	check := func(what string, got, want []byte) {
		t.Helper()
		if got = unnumbered(got); !bytes.Equal(got, want) {
			t.Errorf("%s is answered\n  %x\nwant\n  %x", what, got, want)
		}
	}
	opened := ask(opOpen2, words(append(append([]any{ref, `\\nas` + "\x00"}, attributes...), lookupRight)...))
	h := opened[:policyHandle]
	check("OpenPolicy2", opened, words(h, success))
	check("OpenPolicy3", ask(opOpen3, words(append(append([]any{0}, attributes...), lookupRight, 1, 1, 1, 0)...)),
		words(1, 1, 1, 0, h, success))
	check("LookupSids2", ask(opSids2, words(h, 2, ref, 2, ref, ref, alice, gone, 0, 0, workstation, 0, 0, 2)),
		words(ref, 1, ref, 1, 1, lengths("REF"), ref, ref, "REF", parent,
			2, ref, 2, aUser, lengths("alice"), ref, 0, 0, unknown, lengths(missing), ref, -1, 0, "alice", missing,
			1, someNotMapped))
	check("LookupSids", ask(opSids, words(h, 1, ref, 1, ref, alice, 0, 0, workstation, 0)),
		words(ref, 1, ref, 1, 1, lengths("REF"), ref, ref, "REF", parent,
			1, ref, 1, aUser, lengths("alice"), ref, 0, "alice",
			1, success))
	check("LookupNames3", ask(opNames3, words(h, 2, 2, lengths(`REF\alice`), ref, lengths(`REF\gone`), ref, `REF\alice`, `REF\gone`, 0, 0, workstation, 0, 0, 2)),
		words(ref, 1, ref, 1, 1, lengths("REF"), ref, ref, "REF", parent,
			2, ref, 2, aUser, ref, 0, 0, unknown, 0, -1, 0, alice,
			1, someNotMapped))
}

// A handle has the rights its open asked and the session may be granted, and a
// lookup on it is refused without the right to look up names. A null session is
// never granted that one, and asks the service nothing.
func TestLookupsNeedTheRight(t *testing.T) {
	s, _ := serving(t)
	s.AddUser(t, "alice", 1000)
	for _, who := range []struct {
		name string
		by   dcerpc.Client
		call vfs.Call
		null bool
	}{
		{"signed in", aSignedIn, signedIn(s), false},
		{"guest", aGuest, keyless(s), false},
		{"null", aNull, keyless(s), true},
	} {
		for _, c := range []struct {
			name          string
			desired       uint32
			opened, looks uint32
			forNull       uint32 // how a null session's open is answered
		}{
			{"nothing", 0, ntInvalid, 0, ntInvalid},
			{"the lookup right", lookupRight, success, success, ntAccessDenied},
			{"another right", viewRight, success, ntAccessDenied, success},
			{"the generic right to read", readRights, success, ntAccessDenied, success},
			{"the generic right to execute", runRights, success, success, ntAccessDenied},
			{"the most allowed", mostRights, success, success, success},
			{"a right to change the policy", createRight, ntAccessDenied, 0, ntAccessDenied},
			{"the most allowed and such a right", mostRights | createRight, ntAccessDenied, 0, ntAccessDenied},
			{"a right no policy has", noSuchRight, ntAccessDenied, 0, ntAccessDenied},
		} {
			if who.null {
				c.opened, c.looks = c.forNull, ntAccessDenied
			}
			t.Run(who.name+"/"+c.name, func(t *testing.T) {
				faults := vfstest.Faults(s)
				if who.null {
					for _, op := range []vfs.Op{vfs.OpFind, vfs.OpSpell, vfs.OpServerNames} {
						faults.Fail(op, errors.New("a call a null session may not make"))
					}
				}
				p := authority{client: dialAs(t, lsarpc.New(faults), who.call, who.by)}
				h, status := p.open(c.desired)
				if status != c.opened {
					t.Fatalf("the open is answered %#x, want %#x", status, c.opened)
				}
				if status != success {
					return
				}
				p.policy = h
				var v1 lsat.LookupSIDsResponse
				p.exchange(opSids, &lsat.LookupSIDsRequest{Policy: h, SIDEnumBuffer: sidsOf(t, testDomain+"-1000"),
					TranslatedNames: &lsat.TranslatedNames{}, LookupLevel: workstation}, &v1)
				_, _, v2 := p.sids2(testDomain + "-1000")
				_, names := p.names3(p.asking("alice"))
				if got := []uint32{uint32(v1.Return), v2, names}; !slices.Equal(got, []uint32{c.looks, c.looks, c.looks}) {
					t.Errorf("LookupSids, LookupSids2 and LookupNames3 are answered %#x, want %#x", got, c.looks)
				}
				if who.null {
					if left := faults.Disarm(); len(left) != 3 {
						t.Errorf("a null session's lookups asked the service: of its three calls only %v were left", left)
					}
				}
			})
		}
	}
}

// OpenPolicy3 is answered at version 1 alone, with no feature, and an open that
// names a root directory is refused by each of the three.
func TestOpensOfThePolicy(t *testing.T) {
	s, _ := serving(t)
	p := dialAs(t, lsarpc.New(s), signedIn(s), aSignedIn)
	open3 := func(version uint32, a *lsad.ObjectAttributes) lsad.OpenPolicy3Response {
		t.Helper()
		b, err := ndr.Marshal(&lsad.OpenPolicy3Request{SystemName: `\\nas`, ObjectAttributes: a, DesiredAccess: lookupRight, InVersion: 1,
			InRevisionInfo: &lsad.RevisionInfo{Value: &lsad.RevisionInfo_V1{V1: &lsad.RevisionInfoV1{Revision: 1}}}})
		if err != nil {
			t.Fatal(err)
		}
		const versionAt = 16 // from the end: the version, the tag, the revision and the features
		le.PutUint32(b[len(b)-versionAt:], version)
		p.ask(opOpen3, b)
		var got lsad.OpenPolicy3Response
		p.receive(&got)
		if v, _ := got.OutRevisionInfo.GetValue().(*lsad.RevisionInfoV1); got.OutVersion != 1 || v == nil || v.Revision != 1 || v.SupportedFeatures != 0 {
			t.Errorf("version %d is answered the version %d and %s, want 1 and no feature", version, got.OutVersion, show(v))
		}
		return got
	}
	for version, want := range map[uint32]uint32{0: ntNotSupported, 1: success, 2: ntNotSupported} {
		got := open3(version, &lsad.ObjectAttributes{})
		if uint32(got.Return) != want {
			t.Errorf("OpenPolicy3 at version %d is answered %#x, want %#x", version, uint32(got.Return), want)
		}
		if given := got.Policy.UUID != nil && got.Policy.UUID.Data1 != 0; given != (want == success) {
			t.Errorf("OpenPolicy3 at version %d is answered the handle %s with %#x", version, show(got.Policy), uint32(got.Return))
		}
	}

	rooted := open3(1, &lsad.ObjectAttributes{RootDirectory: []byte{'r'}})
	var v1, v2 lsat.OpenPolicyResponse
	p.ask(opOpen, words(1, int('\\'), 24, 1, 0, 0, 0, 0, int('r'), lookupRight)) // by hand, its system name being one character
	p.receive(&v1)
	p.exchange(opOpen2, &lsat.OpenPolicy2Request{ObjectAttributes: &lsat.ObjectAttributes{RootDirectory: []byte{'r'}}, DesiredAccess: lookupRight}, &v2)
	if got := []uint32{uint32(v1.Return), uint32(v2.Return), uint32(rooted.Return)}; !slices.Equal(got, []uint32{ntInvalid, ntInvalid, ntInvalid}) {
		t.Errorf("OpenPolicy, OpenPolicy2 and OpenPolicy3 of a root directory are answered %#x, want %#x", got, uint32(ntInvalid))
	}
}

// A handle is good on the pipe that gave it, for as long as an open of it is not
// closed, whose rights are those of its opens together.
func TestAPolicyHandleIsItsPipes(t *testing.T) {
	s, _ := serving(t)
	s.AddUser(t, "alice", 1000)
	first, other := policyOf(t, s, signedIn(s), aSignedIn), policyOf(t, s, signedIn(s), aSignedIn)
	mismatched := func(what string, p authority) {
		t.Helper()
		for name, c := range map[string]struct {
			opnum uint16
			q     ndr.Marshaler
		}{
			"Close": {opClose, &lsat.CloseRequest{Object: p.policy}},
			"LookupSids": {opSids, &lsat.LookupSIDsRequest{Policy: p.policy, SIDEnumBuffer: sidsOf(t, noAccount),
				TranslatedNames: &lsat.TranslatedNames{}, LookupLevel: workstation}},
			"LookupSids2": {opSids2, &lsat.LookupSids2Request{Policy: p.policy, SIDEnumBuffer: sidsOf(t, noAccount),
				TranslatedNames: &lsat.TranslatedNamesEx{}, LookupLevel: workstation}},
			"LookupNames3": {opNames3, p.asking("alice")},
		} {
			b, err := ndr.Marshal(c.q)
			if err != nil {
				t.Fatal(err)
			}
			p.ask(c.opnum, b)
			if got, fault := stub(t, p.drain()); fault != contextMismatch {
				t.Errorf("%s with %s is answered %x, fault %#x, want the fault %#x", name, what, got, fault, contextMismatch)
			}
		}
	}
	mismatched("another pipe's handle", authority{first.client, other.policy})
	mismatched("the null handle", authority{first.client, &lsat.Handle{}})

	again, status := first.open(viewRight)
	if status != success {
		t.Fatalf("a second open is answered %#x", status)
	}
	closing := func() {
		t.Helper()
		var got lsat.CloseResponse
		first.exchange(opClose, &lsat.CloseRequest{Object: first.policy}, &got)
		if uint32(got.Return) != success {
			t.Fatalf("a close is answered %#x", uint32(got.Return))
		}
	}
	closing()
	if _, status := (authority{first.client, again}).names3(first.asking("alice")); status != success {
		t.Errorf("a lookup on an open that is left is answered %#x, want success", status)
	}
	closing()
	mismatched("a closed handle", first)

	// The rights of the opens that are closed are gone with them.
	reopened, _ := first.open(viewRight)
	if _, status := (authority{first.client, reopened}).names3((authority{first.client, reopened}).asking("alice")); status != ntAccessDenied {
		t.Errorf("a lookup on an open without the right, after one that had it, is answered %#x, want %#x", status, uint32(ntAccessDenied))
	}
}

// A user, a group and a SID nobody has, in one call: each in its place, with its
// type and its domain, which the table has once for each name and SID.
func TestSidsAreAnsweredInTheirPlaces(t *testing.T) {
	s, _ := serving(t)
	s.AddUser(t, "alice", 1000)
	s.AddUser(t, "bob", 1001)
	staff, err := s.Spell(t.Context(), s.AddGroup(t, "staff", 2000), vfs.SchemeSID)
	if err != nil {
		t.Fatal(err)
	}
	subs := staff.SID.SubAuthorities
	domain := "S-1-5"
	for _, sub := range subs[:len(subs)-1] {
		domain += fmt.Sprintf("-%d", sub)
	}
	group := fmt.Sprintf("%s-%d", domain, subs[len(subs)-1])

	p := policyOf(t, s, signedIn(s), aSignedIn)
	alice, bob := found{aUser, "REF", testDomain, "alice"}, found{aUser, "REF", testDomain, "bob"}
	for _, c := range []struct {
		name    string
		sids    []string
		want    []found
		domains uint32
		status  uint32
	}{
		{"some", []string{testDomain + "-1000", noAccount, group, testDomain + "-1001"},
			[]found{alice, nobody(noAccount), {aGroup, "REF", domain, "staff"}, bob}, 2, someNotMapped},
		{"all", []string{testDomain + "-1001", testDomain + "-1000"}, []found{bob, alice}, 1, success},
		{"none", []string{noAccount, "S-1-0-0", "S-1-22-2-65534"},
			[]found{nobody(noAccount), nobody("S-1-0-0"), nobody("S-1-22-2-65534")}, 0, noneMapped},
		{"no SID", nil, nil, 0, success},
	} {
		t.Run(c.name, func(t *testing.T) {
			p.t = t
			got, domains, status := p.sids2(c.sids...)
			if status != c.status || domains == nil || domains.Entries != c.domains {
				t.Fatalf("a lookup of %s: status %#x and the domains %s, want %#x and %d", c.name, status, show(domains), c.status, c.domains)
			}
			same(t, "a lookup of "+c.name, got, c.want)
		})
	}
}

// A name's SID is spelled as the name again, and a name with an empty part or
// no part is one nobody has, which fails no other.
func TestNamesAreFound(t *testing.T) {
	s, _ := serving(t)
	s.AddUser(t, "alice", 1000)
	s.AddGroup(t, "staff", 2000)
	p := policyOf(t, s, signedIn(s), aSignedIn)
	names, _, _ := p.sids2(testDomain + "-1000")
	if len(names) != 1 {
		t.Fatalf("one SID has %d answers", len(names))
	}
	alice := found{aUser, "REF", testDomain, testDomain + "-1000"}
	got, status := p.names3(p.asking(names[0].domain+`\`+names[0].text, "", "ALICE", `\alice`, `REF\`, `ref\Alice`, "gone", "alice@ref"))
	same(t, "names", got, []found{alice, nobody(""), alice, nobody(""), nobody(""), alice, nobody(""), nobody("")})
	if status != someNotMapped {
		t.Errorf("a lookup of some names is answered %#x, want %#x", status, uint32(someNotMapped))
	}
	s.AddUser(t, "Zoë", 1001) // more bytes in UTF-8 than characters
	zoe := testDomain + "-1001"
	if got, status := p.names3(p.asking("Zoë")); status != success || !slices.Equal(got, []found{{aUser, "REF", testDomain, zoe}}) {
		t.Errorf("a name past ASCII is answered %s with %#x, want its SID", show(got), status)
	}
	if got, _, status := p.sids2(zoe); status != success || !slices.Equal(got, []found{{aUser, "REF", testDomain, "Zoë"}}) {
		t.Errorf("its SID is answered %s with %#x, want its name", show(got), status)
	}
	if got, _ := p.names3(p.asking("staff")); len(got) != 1 || got[0].use != aGroup {
		t.Errorf("a group's name is answered %s, want a group", show(got))
	}
	if got, status := p.names3(p.asking("gone")); status != noneMapped || !slices.Equal(got, []found{nobody("")}) {
		t.Errorf("a name nobody has is answered %s with %#x, want %#x", show(got), status, uint32(noneMapped))
	}
}

// Of a local and a directory user of one name the bare name is the local one's,
// each qualified name its own, and a bare name only the directory has is found
// there, unless the client asks for the installation's alone. The names follow
// the server's.
func TestTheInstallationsNamesComeFirst(t *testing.T) {
	s, d := memory.WithDirectory(t)
	s.RenameServer(t, "REF")
	s.AddUser(t, "alice", 1000)
	d.AddUser(t, "alice", nil)
	d.AddUser(t, "carol", nil)
	d.AddUser(t, "dave", nil)
	p := policyOf(t, s, signedIn(s), aSignedIn)

	got, status := p.names3(p.asking("alice", `REF\alice`, `CORP\alice`, "carol", `REF\dave`))
	if status != someNotMapped || len(got) != 5 {
		t.Fatalf("five names are answered %s with %#x", show(got), status)
	}
	local := found{aUser, "REF", testDomain, testDomain + "-1000"}
	corp := got[2].domainSID
	if corp == "" || corp == testDomain || !strings.HasPrefix(got[2].text, corp+"-") {
		t.Errorf("the directory's alice is answered %s, want a SID of its domain", show(got[2]))
	}
	same(t, "the names", got, []found{local, local, {aUser, "CORP", corp, got[2].text}, {aUser, "CORP", corp, got[3].text}, nobody("")})
	// The directory's alice has no name of her own while the local one holds it.
	if back, _, _ := p.sids2(got[2].text, got[3].text); !slices.Equal(back, []found{nobody(got[2].text), {aUser, "CORP", corp, "carol"}}) {
		t.Errorf("the directory's SIDs are answered %s", show(back))
	}

	q := p.asking("alice", "dave", `CORP\carol`)
	q.LookupOptions = 1 << 31
	alone, _ := p.names3(q)
	same(t, "the installation's names alone", alone, []found{local, nobody(""), got[3]})

	s.RenameServer(t, "NAS-2")
	renamed, _ := p.names3(p.asking("alice", `REF\alice`))
	local.domain = "NAS-2"
	same(t, "the names once the server has another", renamed, []found{local, nobody("")})
}

// A guest's lookup of a directory's SID that no principal has asks the directory
// nothing and makes none, though a signed-in session's then finds who it is.
func TestAGuestsLookupMakesNobody(t *testing.T) {
	s, d := memory.WithDirectory(t)
	d.AddUser(t, "carol", nil)
	d.AddUser(t, "dave", nil)
	user := policyOf(t, s, signedIn(s), aSignedIn)
	carol, _ := user.names3(user.asking(`CORP\carol`))
	if len(carol) != 1 || carol[0].domainSID == "" {
		t.Fatalf("the directory's carol is answered %s", show(carol))
	}
	// The directory numbers its accounts in the order they are added.
	var rid uint32
	if _, err := fmt.Sscanf(strings.TrimPrefix(carol[0].text, carol[0].domainSID), "-%d", &rid); err != nil {
		t.Fatal(err)
	}
	dave := fmt.Sprintf("%s-%d", carol[0].domainSID, rid+1)

	guest := policyOf(t, s, keyless(s), aGuest)
	asked := d.Asked()
	for range 2 {
		if got, _, status := guest.sids2(dave); status != noneMapped || !slices.Equal(got, []found{nobody(dave)}) {
			t.Errorf("a guest's lookup of a SID with no principal is answered %s with %#x", show(got), status)
		}
	}
	if now := d.Asked(); now != asked {
		t.Errorf("a guest's lookups of a SID asked the directory %d times", now-asked)
	}
	if got, _, _ := user.sids2(dave); len(got) != 1 || got[0].text != "dave" {
		t.Errorf("a signed-in session's lookup of it is answered %s, want dave", show(got))
	}
}

// A lookup that fails, or that the session may not make, fails the whole call,
// with none of the entries answered before it: a client keeps an account it is
// told is unknown.
func TestAFailedLookupIsNoUnknownAccount(t *testing.T) {
	s, _ := serving(t)
	s.AddUser(t, "alice", 1000)
	past := errors.New("past what the session may ask")
	for name, c := range map[string]struct {
		op    vfs.Op
		by    dcerpc.Client
		names bool // only a name's lookup makes the call
	}{
		"Find":        {op: vfs.OpFind, by: aSignedIn},
		"Spell":       {op: vfs.OpSpell, by: aSignedIn},
		"ServerNames": {op: vfs.OpServerNames, by: aSignedIn, names: true},
		"the bound":   {by: dcerpc.Client{Lookup: func(func() error) error { return past }}},
	} {
		t.Run(name, func(t *testing.T) {
			faults := vfstest.Faults(s)
			p := policyOf(t, faults, signedIn(s), c.by)
			fail := func() {
				if c.op != 0 {
					faults.Fail(c.op, vfs.ErrUnavailable)
				}
			}
			if !c.names {
				fail()
				if got, domains, status := p.sids2(testDomain+"-1000", noAccount); status != ntInternalError || got != nil || domains != nil && domains.Entries != 0 {
					t.Errorf("SIDs are answered %s of %s with %#x, want none and %#x", show(got), show(domains), status, uint32(ntInternalError))
				}
			}
			fail()
			if got, status := p.names3(p.asking("alice", "gone")); status != ntInternalError || got != nil {
				t.Errorf("names are answered %s with %#x, want none and %#x", show(got), status, uint32(ntInternalError))
			}
		})
	}
}

// A name with no domain whose first try fails is not answered by the second: who
// the installation has of that name is not known (RFC 18 §4.1).
func TestAFailedFirstTryFailsTheName(t *testing.T) {
	s, d := memory.WithDirectory(t)
	d.AddUser(t, "carol", nil)
	faults := vfstest.Faults(s)
	p := policyOf(t, faults, signedIn(s), aSignedIn)
	for _, name := range []string{"gone", "carol"} {
		faults.Fail(vfs.OpFind, vfs.ErrUnavailable)
		if got, status := p.names3(p.asking(name)); status != ntInternalError || got != nil {
			t.Errorf("%s is answered %s with %#x, want none and %#x", name, show(got), status, uint32(ntInternalError))
		}
	}
}

// The null SID, which this server shows for an owner with none, is nobody's, and
// no lookup of the session's.
func TestTheNullSidIsNotLookedUp(t *testing.T) {
	s, _ := serving(t)
	p := policyOf(t, s, signedIn(s), dcerpc.Client{Lookup: func(func() error) error { return errors.New("a lookup") }})
	if got, _, status := p.sids2("S-1-0-0"); status != noneMapped || !slices.Equal(got, []found{nobody("S-1-0-0")}) {
		t.Errorf("the null SID is answered %s with %#x, want unknown and %#x", show(got), status, uint32(noneMapped))
	}
}

// A name with no domain is one lookup of the session's, whatever it is tried as:
// here the installation's name and then the directory's.
func TestABareNameIsOneLookup(t *testing.T) {
	s, d := memory.WithDirectory(t)
	d.AddUser(t, "carol", nil)
	for name, want := range map[string]uint32{"carol": success, "gone": noneMapped} {
		left := 1
		once := func(find func() error) error {
			if left == 0 {
				return errors.New("a second lookup")
			}
			left--
			return find()
		}
		p := policyOf(t, s, signedIn(s), dcerpc.Client{Lookup: once})
		if got, status := p.names3(p.asking(name)); status != want || left != 0 {
			t.Errorf("%s is answered %s with %#x and %d lookups left, want %#x after one", name, show(got), status, left, want)
		}
	}
}

// The most names a lookup takes, and one more; as many SIDs as that, which the
// limit is not on; and the most SIDs, and one more.
func TestLookupsAreBounded(t *testing.T) {
	const mostNames, mostSIDs = 1000, 20480
	s, _ := serving(t)
	s.AddUser(t, "alice", 1000)
	p := policyOf(t, s, signedIn(s), aSignedIn)
	names := slices.Repeat([]string{"alice"}, mostNames+1)
	if got, status := p.names3(p.asking(names[:mostNames]...)); status != success || len(got) != mostNames {
		t.Errorf("%d names are answered %d entries with %#x, want each and success", mostNames, len(got), status)
	}
	if got, _, status := p.sids2(slices.Repeat([]string{testDomain + "-1000"}, mostNames+1)...); status != success || len(got) != mostNames+1 {
		t.Errorf("%d SIDs are answered %d entries with %#x, want each and success", mostNames+1, len(got), status)
	}

	// By hand, as go-msrpc writes no list past its limit. So many whole SIDs do
	// not fit a request, but as many null ones do.
	h, err := ndr.Marshal(p.policy)
	if err != nil {
		t.Fatal(err)
	}
	for n, want := range map[int]uint32{mostNames: 0, mostNames + 1: badStubData} {
		p.askWhole(opNames3, slices.Concat(h, words(n, n), make([]byte, 8*n), words(0, 0, workstation, 0, 0, 2)))
		if got, fault := stub(t, p.drain()); fault != want || want == 0 && le.Uint32(got[len(got)-4:]) != noneMapped {
			t.Errorf("%d empty names are answered %x, fault %#x, want the fault %#x", n, got, fault, want)
		}
	}
	for n, want := range map[int]uint32{mostSIDs: 0, mostSIDs + 1: badStubData} {
		q := slices.Concat(h, words(n, 1, n), make([]byte, 4*n), words(0, 0, workstation, 0))
		p.askWhole(opSids, q)
		if got, fault := stub(t, p.drain()); fault != want || want == 0 && le.Uint32(got[len(got)-4:]) != ntInvalid {
			t.Errorf("%d null SIDs are answered %x, fault %#x, want the fault %#x", n, got, fault, want)
		}
	}
}

// askWhole is ask in as many fragments as stub needs.
func (p client) askWhole(opnum uint16, stub []byte) {
	p.t.Helper()
	const (
		firstFrag, lastFrag = 1, 2
		most                = 4000
	)
	for at := 0; at < len(stub); at += most {
		part := stub[at:min(at+most, len(stub))]
		b := append(le.AppendUint32(nil, uint32(len(stub)-at)), 0, 0)
		pdu := pduOf(typeRequest, append(le.AppendUint16(b, opnum), part...))
		pdu[flagsAt] = 0
		if at == 0 {
			pdu[flagsAt] |= firstFrag
		}
		if at+most >= len(stub) {
			pdu[flagsAt] |= lastFrag
		}
		p.write(pdu)
	}
}

// What a lookup may not hold is refused with a status where the specification
// has one, and is a fault where the message is no request.
func TestMalformedLookups(t *testing.T) {
	s, _ := serving(t)
	p := policyOf(t, s, signedIn(s), aSignedIn)
	h, err := ndr.Marshal(p.policy)
	if err != nil {
		t.Fatal(err)
	}
	ok := words(1, []byte{1, 1, 0, 0, 0, 0, 0, 1}, 0)
	tail := words(0, 0, workstation, 0)
	attributes := []any{0, 24, 0, 0, 0, 0, 0, lookupRight}
	attribute := func(at int) []byte {
		q := slices.Clone(attributes)
		q[at] = 1
		return words(q...)
	}
	const aName, aDescriptor = 3, 5 // where the attributes' pointers lie
	for _, c := range []struct {
		what   string
		opnum  uint16
		q      []byte
		status uint32
		fault  uint32
	}{
		{"a SID", opSids, words(h, 1, 1, 1, 1, ok, tail), noneMapped, 0},
		{"a null SID", opSids, words(h, 1, 1, 1, 0, tail), ntInvalid, 0},
		{"SIDs with no array", opSids, words(h, 1, 0, tail), ntInvalid, 0},
		{"a SID of another revision", opSids, words(h, 1, 1, 1, 1, 1, []byte{2, 1, 0, 0, 0, 0, 0, 1}, 0, tail), ntInvalid, 0},
		{"a SID whose count is another", opSids, words(h, 1, 1, 1, 1, 1, []byte{1, 2, 0, 0, 0, 0, 0, 1}, 0, tail), ntInvalid, 0},
		{"a SID of 16 parts", opSids, words(h, 1, 1, 1, 1, 16, []byte{1, 16, 0, 0, 0, 0, 0, 1}, make([]byte, 16*4), tail), ntInvalid, 0},
		{"SIDs at the domain's level", opSids, words(h, 1, 1, 1, 1, ok, 0, 0, 2, 0), ntInvalid, 0},
		{"SIDs at no level", opSids, words(h, 1, 1, 1, 1, ok, 0, 0, 0, 0), ntInvalid, 0},
		{"an array of another length", opSids, words(h, 1, 1, 2, 1, 1, ok, ok, tail), 0, badStubData},
		{"SIDs with answers", opSids, words(h, 1, 1, 1, 1, ok, 1, 1, workstation, 0), 0, badStubData},
		{"SIDs cut short", opSids, words(h, 1, 1, 1, 1, ok, 0, 0, workstation), 0, badStubData},
		{"a name", opNames3, words(h, 1, 1, 4<<16|4, 1, "ab", tail, 0, 0), noneMapped, 0},
		{"a name longer than its most", opNames3, words(h, 1, 1, 2<<16|4, 1, "ab", tail, 0, 0), ntInvalid, 0},
		{"a name of another length", opNames3, words(h, 1, 1, 6<<16|6, 1, "ab", tail, 0, 0), ntInvalid, 0},
		{"a null name with a length", opNames3, words(h, 1, 1, 4<<16|4, 0, tail, 0, 0), ntInvalid, 0},
		{"names at the domain's level", opNames3, words(h, 1, 1, 4<<16|4, 1, "ab", 0, 0, 2, 0, 0, 0), ntInvalid, 0},
		{"names in an array of another length", opNames3, words(h, 1, 2, 4<<16|4, 0, 4<<16|4, 0, tail, 0, 0), 0, badStubData},
		{"an open with an object's name", opOpen, attribute(aName), 0, badStubData},
		{"an open with a security descriptor", opOpen, attribute(aDescriptor), 0, badStubData},
		{"no handle", opClose, nil, 0, badStubData},
		{"LookupNames", 14, nil, 0, operationUnknown},
		{"LookupSids3", 76, nil, 0, operationUnknown},
		{"LookupNames4", 77, nil, 0, operationUnknown},
	} {
		p.ask(c.opnum, c.q)
		got, fault := stub(t, p.drain())
		if fault != c.fault {
			t.Errorf("%s is answered the fault %#x, want %#x", c.what, fault, c.fault)
			continue
		}
		if fault != 0 {
			continue
		}
		if status := le.Uint32(got[len(got)-4:]); status != c.status {
			t.Errorf("%s is answered %#x, want %#x", c.what, status, c.status)
		}
	}
}

// FuzzLSARPC sends a stub to a call, with the pipe's own handle where the call
// takes one: it is answered one whole response or fault, and a response is one
// go-msrpc reads.
func FuzzLSARPC(f *testing.F) {
	alice := words(5, []byte{1, 5, 0, 0, 0, 0, 0, 5}, 21, 1, 2, 3, 1000)
	h := make([]byte, policyHandle)
	for _, c := range []struct {
		call uint8
		stub []byte
	}{
		{0, captured(f, "closepolicy-request")},
		{1, captured(f, "openpolicy-request")},
		{2, captured(f, "lookupsids-request")},
		{2, words(h, 2, 1, 2, 1, 0, alice, 0, 0, workstation, 0)},
		{3, words(1, "\\\\nas\x00", 24, 0, 0, 0, 0, 0, lookupRight)},
		{4, words(h, 2, 1, 2, 1, 1, alice, alice, 0, 0, workstation, 0, 0, 2)},
		{5, words(h, 2, 2, 10<<16|10, 1, 18<<16|18, 1, "alice", `REF\nobody`[:9], 0, 0, workstation, 0, 0, 2)},
		{6, words(0, 24, 0, 0, 0, 0, 0, mostRights, 1, 1, 1, 0)},
	} {
		f.Add(c.call, c.stub)
	}
	s := memory.NewTB(f)
	s.RenameServer(f, "REF")
	s.AddUser(f, "alice", 1000)
	f.Fuzz(func(t *testing.T, call uint8, ask []byte) {
		if len(ask) > 4000 { // one fragment's
			return
		}
		c := []struct {
			opnum uint16
			reply ndr.Unmarshaler
			takes bool // a handle
		}{
			{opClose, &lsat.CloseResponse{}, true},
			{opOpen, &lsat.OpenPolicyResponse{}, false},
			{opSids, &lsat.LookupSIDsResponse{}, true},
			{opOpen2, &lsat.OpenPolicy2Response{}, false},
			{opSids2, &lsat.LookupSids2Response{}, true},
			{opNames3, &lsat.LookupNames3Response{}, true},
			{opOpen3, &lsad.OpenPolicy3Response{}, false},
		}[call%7]
		p := policyOf(t, s, signedIn(s), aSignedIn)
		if c.takes {
			h, err := ndr.Marshal(p.policy)
			if err != nil {
				t.Fatal(err)
			}
			ask = slices.Clone(ask)
			copy(ask, h)
		}
		p.ask(c.opnum, ask)
		if got, fault := stub(t, p.drain()); fault == 0 {
			decode(t, got, c.reply)
		}
	})
}
