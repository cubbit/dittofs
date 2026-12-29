package ops

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
	"github.com/cubbit/dittofs/pkg/resources"
)

// The data of the captures' contexts that no one struct decodes.
var (
	capturedEAs = unhex("14000000" + "00" + "05" + "0600" + "45414f4e45" + "00" + "56414c554531" + // EAONE, VALUE1
		"00000000" + "00" + "08" + "0800" + "5345434f4e444541" + "00" + "56616c756554776f" + "000000") // SECONDEA, ValueTwo and Samba's padding
	capturedDescriptor = unhex("0100048414000000300000000000000" + "04c000000" +
		"010500000000000515000000" + "3d2de280913ac9fcdff1540151040000" + "010500000000000515000000" + "3d2de280913ac9fcdff1540101020000" +
		"0200300002000000" + "00101400ff011f00010100000000000100000000" + "0000140000001f0001010000000000050b000000")
	capturedLease   = unhex("0df0dde0fe0fdcbaf20f221f01f02345" + "07000000" + "00000000" + "0000000000000000")
	capturedLeaseV2 = unhex("0df0dde0fe0fdcbaf20f221f01f02345" + "07000000" + "00000000" + "0000000000000000" + "00000000000000000000000000000000" + "1147" + "0000")
	leaseReplyV2    = unhex("4142434445464748494a4b4c4d4e4f50" + "51525354" + "55565758" + "0000000000000000" + "6162636465666768696a6b6c6d6e6f70" + "7172" + "0000")
	askedV2         = durableRequestV2{Timeout: 0x04030201, Flags: 0x08070605, CreateGUID: id16("1112131415161718191a1b1c1d1e1f20")}
)

// sambaCreated is the reference server's reply to a CREATE that made a file at
// at.
func sambaCreated(oplock uint8, at, allocated, persistent, volatile uint64, cs ...createReplyContext) *createResponse {
	return &createResponse{
		OplockLevel: oplock, CreateAction: 2, CreationTime: at, LastAccessTime: at, LastWriteTime: at, ChangeTime: at,
		AllocationSize: allocated, FileAttributes: 0x20, FileIDPersistent: persistent, FileIDVolatile: volatile, Contexts: cs,
	}
}

// decodeCreate is the arguments a row takes from a CREATE's body.
func decodeCreate(body []byte) (createRequest, error) {
	var r createRequest
	_, err := r.DecodeWire(slices.Clip(body), wire.Dialect311)
	return r, err
}

// Three captures hold bytes this codec does not write, so they are no vectors:
// padding after the last field, a DataOffset for no data, and bytes in reserved
// fields. All are ignored.
func TestCreateIgnoresWhatMeansNothing(t *testing.T) {
	const garbage = 0x12345678 // what the client puts in every field a reconnect ignores
	for _, c := range []struct {
		file string
		want createRequest
	}{
		{"samba-io-create-request", createRequest{createMessage: createMessage{
			ImpersonationLevel: 2, DesiredAccess: 0x0012019f, ShareAccess: 3, CreateDisposition: 5, CreateOptions: 0x40, Name: "io-file",
		}}},
		{"samba-io-create-contexts-request", createRequest{createMessage: createMessage{
			DesiredAccess: 0x02000000, FileAttributes: 0x80, ShareAccess: 7, CreateDisposition: 5, CreateOptions: 0x00200064, Name: "test_create.dat",
			Contexts: []createContext{
				{Name: []byte("MxAc")},
				{Name: []byte("AlSi"), AllocationSize: allocationSize{1 << 20}},
				{Name: []byte("DHnQ")},
			},
		}, Asked: createContexts{MaximalAccess: &maximalAccessRequest{}, Durable: true}}},
		{"samba-durable-reconnect2-request", createRequest{createMessage: createMessage{
			RequestedOplockLevel: 0x78, ImpersonationLevel: garbage, DesiredAccess: garbage, FileAttributes: garbage, ShareAccess: garbage,
			CreateDisposition: garbage, CreateOptions: garbage, Name: "durable_open_reopen2_tg8yrBy4.dat",
			Contexts: []createContext{
				{Name: []byte("DH2C"), ReconnectV2: durableReconnectV2{FileIDPersistent: 0xfaca98eb, FileIDVolatile: 0xe6e1816e}},
				{Name: []byte("RqLs"), Data: unhex("e91f0e0d0000000016e0f1f2ffffffff" + "00000000" + "00000000" + "0000000000000000")},
			},
		}, Asked: createContexts{
			ReconnectV2: &durableReconnectV2{FileIDPersistent: 0xfaca98eb, FileIDVolatile: 0xe6e1816e},
			Lease:       &leaseContext{LeaseKey: id16("e91f0e0d0000000016e0f1f2ffffffff")},
		}}},
	} {
		if got, err := decodeCreate(golden(t, c.file)[wire.HeaderLen:]); err != nil || !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s decodes (%v) to\n%+v\nwant\n%+v", c.file, err, got, c.want)
		}
	}
}

// Every CREATE the reference server's clients sent decodes, those inside a
// chain too.
func TestEveryCapturedCreateDecodes(t *testing.T) {
	const commandAt, nextAt, create = 12, 20, 5 // MS-SMB2 2.2.1.2
	files, err := filepath.Glob("../wire/testdata/golden/samba-*-request.hex")
	if err != nil {
		t.Fatal(err)
	}
	seen := 0
	for _, f := range files {
		name := strings.TrimSuffix(filepath.Base(f), ".hex")
		for msg := golden(t, name); ; {
			next := int(binary.LittleEndian.Uint32(msg[nextAt:]))
			one := msg
			if next != 0 {
				one = msg[:next]
			}
			if binary.LittleEndian.Uint16(msg[commandAt:]) == create {
				seen++
				if _, err := decodeCreate(one[wire.HeaderLen:]); err != nil {
					t.Errorf("%s: a captured CREATE is refused: %v", name, err)
				}
			}
			if next == 0 {
				break
			}
			msg = msg[next:]
		}
	}
	if seen == 0 {
		t.Error("no captured CREATE was found")
	}
}

// A CREATE's name begins at a multiple of 8 from its header, and an empty one,
// the root's, wherever its offset says, since nothing is there to read.
func TestCreateNameOffset(t *testing.T) {
	const offsetAt, lengthAt = 44, 46 // NameOffset and NameLength in the body
	body := golden(t, "samba-io-create-request")[wire.HeaderLen:]
	for _, c := range []struct {
		offset, length uint16
		want           string
		ok             bool
	}{
		{120, 14, "io-file", true},
		{128, 6, "ile", true},
		{121, 12, "", false},
		{122, 12, "", false},
		{124, 10, "", false},
		{0, 0, "", true},
		{1, 0, "", true},
		{120, 0, "", true},
		{0xFFFF, 0, "", true},
	} {
		b := slices.Clone(body)
		binary.LittleEndian.PutUint16(b[offsetAt:], c.offset)
		binary.LittleEndian.PutUint16(b[lengthAt:], c.length)
		if r, err := decodeCreate(b); (err == nil) != c.ok || r.Name != c.want {
			t.Errorf("a name of %d bytes at %d: %q (%v), want %q, accepted: %v", c.length, c.offset, r.Name, err, c.want, c.ok)
		}
	}
}

// Every field of a lease, in both versions, is at its place, read and written.
func TestLeaseContexts(t *testing.T) {
	v1 := &leaseContext{LeaseKey: id16("4142434445464748494a4b4c4d4e4f50"), LeaseState: 0x54535251, LeaseFlags: 0x58575655}
	v2 := &leaseContextV2{LeaseKey: v1.LeaseKey, LeaseState: v1.LeaseState, LeaseFlags: v1.LeaseFlags, ParentLeaseKey: id16("6162636465666768696a6b6c6d6e6f70"), Epoch: 0x7271}
	for _, c := range []struct {
		want codec
		b    []byte
	}{{v1, leaseReplyV2[:32]}, {v2, leaseReplyV2}} {
		got := fresh(c.want)
		if n, err := got.DecodeWire(c.b, 0); err != nil || n != len(c.b) || !reflect.DeepEqual(got, c.want) {
			t.Errorf("%T: %d of %d bytes decode to %+v (%v), want %+v", got, n, len(c.b), got, err, c.want)
		}
		var out resources.Buf
		if err := c.want.EncodeWire(0, &out); err != nil || !bytes.Equal(out.B, c.b) {
			t.Errorf("%T encodes to %x (%v), want %x", c.want, out.B, err, c.b)
		}
	}
}

// member is a create context's bytes, written from MS-SMB2 2.2.13.2: the last
// of a chain when step is 0.
func member(step uint32, name string, data []byte) []byte {
	const nameAt, align = 16, 8
	b := binary.LittleEndian.AppendUint32(nil, step)
	b = binary.LittleEndian.AppendUint16(b, nameAt)
	b = binary.LittleEndian.AppendUint16(b, uint16(len(name)))
	dataAt := (nameAt + len(name) + align - 1) / align * align
	b = append(b, 0, 0)
	b = binary.LittleEndian.AppendUint16(b, uint16(dataAt))
	b = binary.LittleEndian.AppendUint32(b, uint32(len(data)))
	b = append(b, name...)
	b = append(b, make([]byte, dataAt-len(b))...)
	return append(b, data...)
}

// withChain is the body of a CREATE of the root whose contexts are chain's
// bytes.
func withChain(chain []byte) []byte {
	const (
		fixedLen   = 56                        // the body before its name and contexts
		offsetAt   = 48                        // CreateContextsOffset in the body
		contextsAt = wire.HeaderLen + fixedLen // from the header
	)
	b := make([]byte, fixedLen)
	b[0] = 57 // StructureSize
	binary.LittleEndian.PutUint32(b[offsetAt:], contextsAt)
	binary.LittleEndian.PutUint32(b[offsetAt+4:], uint32(len(chain)))
	return append(b, chain...)
}

// A tag shorter than 4 bytes is refused, and any longer one the server does not
// know is kept with its bytes and asks nothing, however long it is or often it
// comes.
func TestCreateContextTags(t *testing.T) {
	const known = "TWrp"
	for _, n := range []int{0, 1, 2, 3, 4, 5, 16, 17, 300} {
		tag := strings.Repeat("x", n)
		m := member(0, tag, []byte("data"))
		m = append(m, make([]byte, -len(m)&7)...)
		binary.LittleEndian.PutUint32(m, uint32(len(m)))
		r, err := decodeCreate(withChain(slices.Concat(m, m, member(0, known, make([]byte, 8)))))
		if n < 4 {
			if err == nil {
				t.Errorf("a tag of %d bytes is read, want it refused as malformed", n)
			}
			continue
		}
		if want := (createContexts{TimeWarp: &timeWarp{}}); err != nil || !reflect.DeepEqual(r.Asked, want) {
			t.Errorf("a tag of %d bytes, twice, before a %s: %+v (%v), want the %s alone", n, known, r.Asked, err, known)
			continue
		}
		if c := r.Contexts[0]; string(c.Name) != tag || string(c.Data) != "data" {
			t.Errorf("a tag of %d bytes is kept as %q with data %q, want both as sent", n, c.Name, c.Data)
		}
	}
}

// A CREATE carries as many contexts as mostCreateContexts, and one more is
// refused before any is decoded, so what a request makes the server hold is
// bounded by their count and not by its bytes.
func TestCreateContextCount(t *testing.T) {
	const name = "none" // no context the server knows
	step := uint32(len(member(0, name, nil)))
	chain := func(n int) []byte {
		return withChain(append(bytes.Repeat(member(step, name, nil), n-1), member(0, name, nil)...))
	}
	if r, err := decodeCreate(chain(mostCreateContexts)); err != nil || len(r.Contexts) != mostCreateContexts {
		t.Errorf("%d contexts read as %d (%v), want all", mostCreateContexts, len(r.Contexts), err)
	}
	for _, n := range []int{mostCreateContexts + 1, maxCreateContexts / int(step)} {
		if r, err := decodeCreate(chain(n)); err == nil || r.Contexts != nil {
			t.Errorf("%d contexts: %v with %d of them made, want the request refused and none", n, err, len(r.Contexts))
		}
	}
}

// Each context's data is its structure's length and no other, a byte short or
// over refused, and a listed context comes once.
func TestCreateContextData(t *testing.T) {
	ea := capturedEAs[:len(capturedEAs)-3]
	for _, c := range []struct {
		name, tag string
		data      []byte // as it is accepted, and refused with its last byte gone
		over      bool   // a byte more is accepted
	}{
		{"DHnQ", contextDurable, make([]byte, 16), false},
		{"DHnC", contextReconnect, make([]byte, 16), false},
		{"DH2Q", contextDurableV2, make([]byte, 32), false},
		{"DH2C", contextReconnectV2, make([]byte, 36), false},
		{"AlSi", contextAllocationSize, make([]byte, 8), false},
		{"TWrp", contextTimeWarp, make([]byte, 8), false},
		{"QFid", contextDiskID, nil, false},
		{"AppInstanceId", contextAppInstance, append([]byte{20}, make([]byte, 19)...), false},
		{"AppInstanceVersion", contextAppInstanceVersion, append([]byte{24}, make([]byte, 23)...), false},
		{"MxAc", contextMaximalAccess, make([]byte, 8), false},
		{"MxAc without its time", contextMaximalAccess, nil, false},
		{"RqLs", contextLease, make([]byte, 32), false},
		{"RqLs v2", contextLease, make([]byte, 52), false},
		{"SecD of a byte, unread here", contextSecurityDescriptor, []byte{1}, true},
		{"ExtA, padded", contextEAs, ea, true},
	} {
		read := func(data []byte) error {
			_, err := decodeCreate(withChain(member(0, c.tag, data)))
			return err
		}
		if err := read(c.data); err != nil {
			t.Errorf("%s of %d bytes: %v, want it accepted", c.name, len(c.data), err)
		}
		if err := read(append(slices.Clone(c.data), 0)); (err == nil) != c.over {
			t.Errorf("%s of %d bytes, one over: %v, want it accepted: %v", c.name, len(c.data)+1, err, c.over)
		}
		if n := len(c.data); n > 0 && read(c.data[:n-1]) == nil {
			t.Errorf("%s of %d bytes, one short, is accepted", c.name, n-1)
		}
		m := member(0, c.tag, c.data)
		m = append(m, make([]byte, -len(m)&7)...)
		first := slices.Clone(m)
		binary.LittleEndian.PutUint32(first, uint32(len(first)))
		if _, err := decodeCreate(withChain(append(first, m...))); err == nil {
			t.Errorf("%s sent twice is read, want it refused as malformed", c.name)
		}
	}
}

// A chain whose step, name or data leaves its bytes, or does not advance, is
// refused.
func TestCreateChainRefusals(t *testing.T) {
	const next, nameOffset, nameLength, dataOffset, dataLength = 0, 4, 6, 10, 12 // MS-SMB2 2.2.13.2's fields
	whole := append(member(32, "TWrp", make([]byte, 8)), member(0, "AlSi", make([]byte, 8))...)
	if _, err := decodeCreate(withChain(whole)); err != nil {
		t.Fatalf("the chain unchanged: %v", err)
	}
	for _, c := range []struct {
		name string
		at   int
		put  uint32
		wide bool // a uint32 field, not a uint16
	}{
		{"a step to the chain's end", next, uint32(len(whole)), true},
		{"a step past the chain", next, 1 << 20, true},
		{"a step that wraps", next, 0xFFFFFFF8, true},
		{"a step off 8 bytes", next, 28, true},
		{"a step into the context itself", next, 8, true},
		{"a name before the fixed fields' end", nameOffset, 8, false},
		{"a name off 8 bytes", nameOffset, 20, false},
		{"a name past its context", nameLength, 17, false},
		{"data over the name", dataOffset, 16, false},
		{"data past its context", dataOffset, 32, false},
		{"a data length past its context", dataLength, 1 << 31, true},
	} {
		b := slices.Clone(whole)
		if c.wide {
			binary.LittleEndian.PutUint32(b[c.at:], c.put)
		} else {
			binary.LittleEndian.PutUint16(b[c.at:], uint16(c.put))
		}
		if _, err := decodeCreate(withChain(b)); err == nil {
			t.Errorf("%s is accepted", c.name)
		}
	}
	for n := 1; n < len(whole); n++ {
		if _, err := decodeCreate(withChain(whole[:n])); err == nil && n != 32 {
			t.Errorf("the chain's first %d of %d bytes are accepted", n, len(whole))
		}
	}
}

// eaList is n entries of one name with empty values, each 4-byte aligned after
// the one before (MS-FSCC 2.4.16).
func eaList(n int) []byte {
	entry := unhex("0c000000" + "00" + "01" + "0000" + "61" + "00" + "0000") // "a", its null and two bytes of padding
	b := bytes.Repeat(entry, n)
	binary.LittleEndian.PutUint32(b[len(b)-len(entry):], 0)
	return b
}

// A list of as many attributes as a file may hold is read, and one more is
// refused, though its one name would leave the file a single attribute. So is
// a list of no byte, which holds no entry to end it.
func TestCreateEACount(t *testing.T) {
	r, err := decodeCreate(withChain(member(0, contextEAs, eaList(1024))))
	if err != nil || len(r.Asked.EAs) != 1024 {
		t.Errorf("1024 attributes read as %d (%v), want all", len(r.Asked.EAs), err)
	}
	if _, err := decodeCreate(withChain(member(0, contextEAs, eaList(1025)))); err == nil {
		t.Error("1025 attributes are read, want them refused as too many")
	}
	if _, err := decodeCreate(withChain(member(0, contextEAs, nil))); err == nil {
		t.Error("an ExtA of no byte is read, want it refused as malformed")
	}
}

// The maxima the structs' tags spell out are their constants, and a reply with
// every context it may carry encodes within its own.
func TestCreateMaxima(t *testing.T) {
	for _, c := range []struct {
		of    reflect.Type
		field string
		max   int
	}{
		{reflect.TypeFor[createMessage](), "Contexts", maxCreateContexts},
		{reflect.TypeFor[createContext](), "Data", maxCreateContexts},
		{reflect.TypeFor[createEAs](), "EAs", maxCreateContexts},
		{reflect.TypeFor[createResponse](), "Contexts", maxReplyContexts},
		{reflect.TypeFor[createReplyContext](), "Data", leaseContextV2Len},
	} {
		f, ok := c.of.FieldByName(c.field)
		if want := fmt.Sprintf("max=%d", c.max); !ok || !slices.Contains(strings.Split(f.Tag.Get("smb2"), ","), want) {
			t.Errorf("%s.%s tag = %q, want %s", c.of.Name(), c.field, f.Tag.Get("smb2"), want)
		}
	}
	for _, c := range []struct {
		of    reflect.Type
		field string
		most  int
	}{
		{reflect.TypeFor[createMessage](), "Contexts", mostCreateContexts},
		{reflect.TypeFor[createEAs](), "EAs", maxCreateEAs},
		{reflect.TypeFor[wire.FileGetEaInformation](), "Names", maxCreateEAs},
	} {
		f, ok := c.of.FieldByName(c.field)
		if want := fmt.Sprintf("most=%d", c.most); !ok || !slices.Contains(strings.Split(f.Tag.Get("smb2"), ","), want) {
			t.Errorf("%s.%s tag = %q, want %s", c.of.Name(), c.field, f.Tag.Get("smb2"), want)
		}
	}
	lease := createReplyContext{Name: []byte("RqLs"), Data: leaseReplyV2}
	full := createResponse{Contexts: []createReplyContext{lease, {Name: []byte("QFid")}, {Name: []byte("DH2Q")}, {Name: []byte("MxAc")}}}
	var out resources.Buf
	if err := full.EncodeWire(wire.Dialect311, &out); err != nil {
		t.Errorf("a reply with every context does not encode: %v", err)
	}
}

// FuzzCreateContexts reads the contexts of any CREATE body: no value holds more
// than the bytes sent, a list never more than 1024 attributes, a field is set
// exactly when its context was sent, and each value decoded from bytes encodes
// to bytes that decode to it again. FuzzCodec holds
// the chain itself.
func FuzzCreateContexts(f *testing.F) {
	for _, v := range vectors {
		if _, ok := v.want.(*createRequest); ok {
			f.Add(golden(f, v.file)[wire.HeaderLen:])
		}
	}
	f.Add(golden(f, "samba-durable-reconnect2-request")[wire.HeaderLen:])
	f.Add(withChain(member(0, contextEAs, eaList(3))))
	f.Fuzz(func(t *testing.T, body []byte) {
		r, err := decodeCreate(body)
		if err != nil {
			return
		}
		got := r.Asked
		if len(got.EAs) > 1024 {
			t.Fatalf("a list of %d attributes is accepted", len(got.EAs))
		}
		sent := map[string]bool{}
		for _, c := range r.Contexts {
			sent[string(c.Name)] = true
		}
		for name, set := range map[string]bool{
			contextDurable: got.Durable, contextReconnect: got.Reconnect != nil,
			contextDurableV2: got.DurableV2 != nil, contextReconnectV2: got.ReconnectV2 != nil,
			contextTimeWarp: got.TimeWarp != nil, contextAppInstance: got.Instance != nil,
			contextAppInstanceVersion: got.InstanceVersion != nil, contextDiskID: got.DiskID,
			contextSharedDisk: got.SharedDisk, contextMaximalAccess: got.MaximalAccess != nil,
			contextLease:              (got.Lease != nil) != (got.LeaseV2 != nil),
			contextSecurityDescriptor: got.SecurityDescriptor != nil, contextEAs: got.EAs != nil,
		} {
			if set != sent[name] {
				t.Fatalf("a %q context sent: %t, and its field set: %t", name, sent[name], set)
			}
		}
		size := len(got.SecurityDescriptor)
		for _, ea := range got.EAs {
			size += len(ea.Name) + len(ea.Value)
		}
		if size > len(body) {
			t.Fatalf("%d bytes sent hold values of %d", len(body), size)
		}
		var values []codec
		if got.MaximalAccess != nil {
			values = append(values, got.MaximalAccess)
		}
		if got.Lease != nil {
			values = append(values, got.Lease)
		}
		if got.LeaseV2 != nil {
			values = append(values, got.LeaseV2)
		}
		if got.EAs != nil {
			values = append(values, &createEAs{EAs: got.EAs})
		}
		for _, v := range values {
			var out resources.Buf
			if err := v.EncodeWire(0, &out); err != nil {
				t.Fatalf("%T: a decoded value does not encode: %v", v, err)
			}
			again := fresh(v)
			if n, err := again.DecodeWire(out.B, 0); err != nil || n != len(out.B) || !reflect.DeepEqual(again, v) {
				t.Fatalf("%+v encodes to %x, which reads back as %+v (%d of %d bytes, %v)", v, out.B, again, n, len(out.B), err)
			}
		}
	})
}
