package translate

import (
	"encoding/binary"
	"errors"
	"math"
	"slices"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/pkg/vfs"
)

// These tests hand the translation no SIDNames, so each fails by noLookup if
// it looks a SID up: what they set is judged, or refused, without one.

// The parts of a descriptor, as a request names them.
var (
	ownerPart = DescriptorParts{Owner: true}
	groupPart = DescriptorParts{Group: true}
	daclPart  = DescriptorParts{ACL: vfs.ACLAccess}
	saclPart  = DescriptorParts{ACL: vfs.ACLAudit}
	bothLists = DescriptorParts{ACL: vfs.ACLAccess | vfs.ACLAudit}
)

// aceTo is an entry of kind naming sid.
func aceTo(kind uint8, sid string) descriptorACE {
	return descriptorACE{kind: kind, mask: 0x1, sid: sid}
}

// held is a list of es.
func held(es ...descriptorACE) descriptorList { return descriptorList{listHeld, aclRevision, es} }

// bytesOf is d laid out.
func bytesOf(t *testing.T, d descriptor) []byte {
	t.Helper()
	b, err := encodeDescriptor(d)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// setBytes is what sd sets of p with no SIDNames, failing the test on an
// error.
func setBytes(t *testing.T, sd []byte, p DescriptorParts) (vfs.ACLSet, Normalised) {
	t.Helper()
	s, n, err := ACLFromDescriptor(t.Context(), sd, p, nil)
	if err != nil {
		t.Fatalf("ACLFromDescriptor: %v", err)
	}
	if s.Owner != nil || s.Group != nil || s.ACL == nil {
		t.Fatalf("the set of a list is %+v, want an ACL set and no owner or group", s)
	}
	return *s.ACL, n
}

// A part the request names and the descriptor does not carry is refused as
// absent, the owner and the group told apart; one it carries and the request
// does not name is no refusal. Catches an absent DACL read as the null one,
// which grants everyone everything.
func TestAnAbsentPartIsRefused(t *testing.T) {
	defer noLookup(t)
	world := aceTo(aceKindAudit, worldSID)
	for _, c := range []struct {
		name string
		p    DescriptorParts
		sd   descriptor
		part string
	}{
		{"owner", ownerPart, descriptor{group: groupSID, dacl: held(), sacl: held()}, "owner"},
		{"group", groupPart, descriptor{owner: aliceSID, dacl: held(), sacl: held()}, "group"},
		{"DACL", daclPart, descriptor{owner: aliceSID, group: groupSID, sacl: held(world)}, ""},
		{"SACL", saclPart, descriptor{owner: aliceSID, group: groupSID, dacl: held()}, ""},
		{"SACL beside a DACL", bothLists, descriptor{dacl: held()}, ""},
	} {
		s, n, err := ACLFromDescriptor(t.Context(), bytesOf(t, c.sd), c.p, nil)
		if refusal(t, err) != "absent" {
			t.Errorf("%s: %v, want a refusal as absent", c.name, err)
		}
		if re := (*RefusedError)(nil); errors.As(err, &re) && re.Part != c.part {
			t.Errorf("%s: the refusal is of the part %q, want %q", c.name, re.Part, c.part)
		}
		if s != (DescriptorSet{}) || n != (Normalised{}) {
			t.Errorf("%s: the refused set is %+v, %+v; want nothing", c.name, s, n)
		}
	}
	if s, _, err := ACLFromDescriptor(t.Context(), bytesOf(t, descriptor{}), DescriptorParts{}, nil); err != nil || s != (DescriptorSet{}) {
		t.Errorf("a request naming no part sets %+v, %v; want nothing", s, err)
	}
}

// A null DACL is EVERYONE@ with every right and is counted, an empty one no
// entry, and a null SACL no entry and not counted. Catches the three read
// alike.
func TestNullAndEmptyLists(t *testing.T) {
	defer noLookup(t)
	null := descriptorList{state: listNull}
	const parts = vfs.ACLListFlags | vfs.ACLFoldOwner
	for _, c := range []struct {
		name  string
		p     DescriptorParts
		sd    descriptor
		want  []vfs.ACE
		parts vfs.ACLParts
		null  int
	}{
		{"null DACL", daclPart, descriptor{dacl: null}, []vfs.ACE{{Type: vfs.ACEAllow, Mask: vfs.EntryRights, Who: vfs.Everyone}}, vfs.ACLAccess, 1},
		{"empty DACL", daclPart, descriptor{dacl: held()}, nil, vfs.ACLAccess, 0},
		{"null SACL", saclPart, descriptor{sacl: null}, nil, vfs.ACLAudit, 0},
		{"empty SACL", saclPart, descriptor{sacl: held()}, nil, vfs.ACLAudit, 0},
	} {
		s, n := setBytes(t, bytesOf(t, c.sd), c.p)
		if !slices.Equal(entries(s.ACL), c.want) || s.Parts != c.parts|parts || n != (Normalised{NullDACL: c.null}) {
			t.Errorf("a %s sets %+v, %+v; want %+v, parts %#x and %d null", c.name, s, n, c.want, c.parts|parts, c.null)
		}
	}
}

// Each list keeps its own flags, and auto-inherited only beside its own
// request bit, which is never kept. Catches one list's bits read for the
// other's, and the request ignored.
func TestEachListsControlBits(t *testing.T) {
	defer noLookup(t)
	for control, want := range map[uint16]struct{ dacl, sacl vfs.ACLFlags }{
		0x0000: {},
		0x0008: {dacl: vfs.ACLDefaulted},
		0x0020: {sacl: vfs.ACLDefaulted},
		0x1000: {dacl: vfs.ACLProtected},
		0x2000: {sacl: vfs.ACLProtected},
		0x0100: {}, // the DACL's request alone
		0x0200: {}, // the SACL's
		0x0400: {}, // the DACL's flag without its request
		0x0800: {},
		0x0500: {dacl: vfs.ACLAutoInherited},
		0x0a00: {sacl: vfs.ACLAutoInherited},
		0x0600: {}, // each beside the other's request
		0x0900: {},
	} {
		s, n := setBytes(t, bytesOf(t, descriptor{control: control, dacl: held(), sacl: held()}), bothLists)
		if s.ACL.Flags != want.dacl || s.ACL.AuditFlags != want.sacl || n != (Normalised{}) {
			t.Errorf("control %#04x sets the flags %#x and %#x, %+v; want %#x and %#x, nothing normalised", control, s.ACL.Flags, s.ACL.AuditFlags, n, want.dacl, want.sacl)
		}
	}
}

// A set of the DACL alone judges nothing else the descriptor holds but its form:
// neither a kind of entry no list may set, nor an owner or an entry no
// principal holds, which are not looked up. Catches a set refused, or a list
// stored, for a part the client did not name, and the cut bytes of such a part
// taken.
func TestAPartNotNamedIsJudgedByItsFormAlone(t *testing.T) {
	defer noLookup(t)
	const callbackAudit, nobody = 0x0d, "S-1-5-21-9-9-9-1000"
	sacl := held(descriptorACE{kind: callbackAudit, body: make([]byte, aceAlign)}, aceTo(aceKindAudit, nobody))
	sd := bytesOf(t, descriptor{control: 0x3000, owner: nobody, dacl: held(), sacl: sacl})
	s, _ := setBytes(t, sd, daclPart)
	if s.Parts&vfs.ACLAudit != 0 || s.ACL.AuditFlags != 0 || s.ACL.Flags != vfs.ACLProtected {
		t.Errorf("a set of the DACL is %+v, want the DACL and its flags alone", s)
	}

	size := sd[binary.LittleEndian.Uint32(sd[sdSACLAt:])+aclSizeAt:]
	binary.LittleEndian.PutUint16(size, math.MaxUint16) // past the descriptor's end
	if _, _, err := ACLFromDescriptor(t.Context(), sd, daclPart, nil); !errors.Is(err, vfs.ErrInvalid) {
		t.Errorf("a set of the DACL beside a SACL cut short: %v, want ErrInvalid", err)
	}
}

// Every refusal judged before a lookup names its reason, and none quotes a
// SID, which no log line may carry.
func TestEveryDescriptorRefusalNamesItsReason(t *testing.T) {
	defer noLookup(t)
	allows := func(n int, sid string) []descriptorACE {
		return slices.Repeat([]descriptorACE{aceTo(aceKindAllow, sid)}, n)
	}
	other := func(kind uint8) descriptorList {
		return descriptorList{listHeld, aclRevisionDS, []descriptorACE{{kind: kind, body: make([]byte, aceAlign)}}}
	}
	pair := []descriptorACE{aceTo(aceKindAllow, aliceSID), {kind: aceKindAllow, flags: 0x0b, mask: 0x1, sid: "S-1-3-0"}}
	for _, c := range []struct {
		name   string
		p      DescriptorParts
		sd     descriptor
		reason string
	}{
		{"an object entry", daclPart, descriptor{dacl: other(0x05)}, "kind"},
		{"a conditional entry", daclPart, descriptor{dacl: other(0x09)}, "kind"},
		{"a mandatory label", saclPart, descriptor{sacl: other(0x11)}, "kind"},
		{"a kind nobody defines", daclPart, descriptor{dacl: other(0xff)}, "kind"},
		{"an audit entry in the DACL", daclPart, descriptor{dacl: held(aceTo(aceKindAudit, worldSID))}, "kind"},
		{"an alarm entry in the DACL", daclPart, descriptor{dacl: held(aceTo(aceKindAlarm, worldSID))}, "kind"},
		{"an allow in the SACL", saclPart, descriptor{sacl: held(aceTo(aceKindAllow, worldSID))}, "kind"},
		{"a deny in the SACL", saclPart, descriptor{sacl: held(aceTo(aceKindDeny, worldSID))}, "kind"},
		{"an audit entry in the DACL naming nobody", daclPart, descriptor{dacl: held(aceTo(aceKindAudit, nullSID))}, "kind"},
		{"129 entries", daclPart, descriptor{dacl: held(allows(129, aliceSID)...)}, "limit"},
		{"129 entries, the last two an owner's pair", daclPart, descriptor{dacl: held(append(allows(127, worldSID), pair...)...)}, "limit"},
		{"129 entries in the SACL", bothLists, descriptor{dacl: held(), sacl: held(slices.Repeat([]descriptorACE{aceTo(aceKindAudit, aliceSID)}, 129)...)}, "limit"},
	} {
		s, n, err := ACLFromDescriptor(t.Context(), bytesOf(t, c.sd), c.p, nil)
		if got := refusal(t, err); got != c.reason || s != (DescriptorSet{}) || n != (Normalised{}) {
			t.Errorf("%s: refused as %q with %+v, %+v; want %q and nothing", c.name, got, s, n, c.reason)
		}
		if strings.Contains(err.Error(), "S-1-") {
			t.Errorf("%s: the error quotes a SID: %v", c.name, err)
		}
	}
}

// Bytes that are no descriptor are ErrInvalid and no RefusedError, whatever
// part is named, so the client is told of its descriptor and not of its ACL.
func TestBytesThatAreNoDescriptor(t *testing.T) {
	defer noLookup(t)
	for _, b := range [][]byte{nil, make([]byte, sdHeaderLen), bytesOf(t, descriptor{dacl: held()})[:sdHeaderLen+1]} {
		_, _, err := ACLFromDescriptor(t.Context(), b, daclPart, nil)
		if re := (*RefusedError)(nil); !errors.Is(err, vfs.ErrInvalid) || errors.As(err, &re) {
			t.Errorf("%x: %v, want ErrInvalid and no RefusedError", b, err)
		}
	}
}

// A stored entry of a kind the model does not hold fails the read as
// corrupt. Catches it shown as an allow, the kind numbered 0.
func TestAStoredKindTheModelDoesNotHold(t *testing.T) {
	defer noLookup(t)
	b, err := DescriptorFromACL(t.Context(), vfs.ACL{Entries: []vfs.ACE{{Type: 0xff, Mask: vfs.ReadData, Who: vfs.Everyone}}}, vfs.Principal{}, vfs.Principal{}, daclPart, nil)
	if !errors.Is(err, vfs.ErrCorrupt) || b != nil {
		t.Errorf("a read of an unknown kind: %x, %v; want ErrCorrupt", b, err)
	}
}

// A read holds the lists its parts name, each present and empty where nothing
// is stored, with its own flags, and no other part. Catches an empty list
// read as the null one, and a SACL shown to a reader who did not ask it.
func TestAReadHoldsThePartsNamed(t *testing.T) {
	defer noLookup(t)
	a := vfs.ACL{Flags: vfs.ACLProtected | vfs.ACLAutoInherited, AuditFlags: vfs.ACLDefaulted}
	for _, c := range []struct {
		p    DescriptorParts
		want descriptor
	}{
		{DescriptorParts{}, descriptor{}},
		{daclPart, descriptor{control: 0x1400, dacl: held()}},
		{saclPart, descriptor{control: 0x0020, sacl: held()}},
		{bothLists, descriptor{control: 0x1420, dacl: held(), sacl: held()}},
	} {
		got, err := DescriptorFromACL(t.Context(), a, vfs.Principal{}, vfs.Principal{}, c.p, nil)
		if want := bytesOf(t, c.want); err != nil || !slices.Equal(got, want) {
			t.Errorf("the parts %+v read as %x, %v; want %x", c.p, got, err, want)
		}
	}
}
