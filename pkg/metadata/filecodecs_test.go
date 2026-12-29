package metadata

import (
	"encoding/hex"
	"errors"
	"github.com/cubbit/dittofs/pkg/metadata/kv/keys"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv/codec"
)

var fid = entity.FileID{0: 0xF1, 15: 0x01}

// oldACL is an ACL as version 1 of its record wrote it, one flags byte, the
// access list's, and oldACLHex its bytes, pinned from before the audit list
// had flags of its own.
var oldACL = entity.ACL{
	Flags:   entity.ACLProtected,
	Entries: []entity.ACE{{Type: entity.ACEAllow, Flags: entity.ACEFileInherit, Mask: entity.ReadData, Who: entity.Everyone}},
	Audit:   []entity.ACE{{Type: entity.ACEAudit, Flags: entity.ACEFailedAccess, Mask: entity.Delete, Who: group}},
}

const oldACLHex = "01" + "01" +
	"01" + "01" + "00000001" + "00000001" + "03" + "00000000000000000000000000000003" +
	"01" + "03" + "00000020" + "00010000" + "02" + "bb000000000000000000000000000002"

func fileCodecCases() []codecCase {
	t0 := time.Unix(1_800_000_000, 123).UTC()
	old := time.Date(1601, 1, 1, 0, 0, 0, 0, time.UTC) // SMB's FILETIME zero, before 1678
	f := entity.File{
		ID: fid, Share: sid, Type: entity.Symlink,
		Owner: entity.Principal{Kind: entity.PrincipalUser, ID: pid}, Group: group,
		Mode: 0o4755, Flags: entity.FlagHidden | entity.FlagImmutable,
		Birth: old, Modify: t0, Change: t0, // Access left zero
		Version: entity.VersionOf(9), Size: 2, Charged: 4096, Applied: entity.VersionOf(7), MaxSpan: 6, MaxOverwrite: 8, Nlink: 2, Subdirs: 3,
		Shard: 3, Project: 4, Number: 42,
		CreateVerifier: []byte("verifier"), Target: []byte("/a"),
	}
	acl := oldACL
	acl.AuditFlags = entity.ACLAutoInherited | entity.ACLDefaulted
	e := entity.Entry{Parent: fid, Name: []byte("README"), Child: entity.FileID{15: 2}, Type: entity.Regular, Number: 42}
	d := delta{Modify: t0, Change: t0, Version: entity.VersionOf(11), Cut: 1, Subdirs: -1}
	uq := entity.Quota{Share: sid, Principal: entity.Principal{Kind: entity.PrincipalUser, ID: pid},
		Hard: entity.Limit{Bytes: 10}, Soft: entity.Limit{Bytes: 8}, Advisory: entity.Limit{Files: 5000}, Grace: time.Hour, Version: 3}
	pq := entity.Quota{Share: sid, Project: 7, Hard: entity.Limit{Files: 1000}}
	uqHex := "01" + hexU64(10) + hexU64(0) + hexU64(8) + hexU64(0) + hexU64(0) + hexU64(5000) + hexU64(uint64(time.Hour)) + hexU64(3)
	mq := uq
	mq.Managed = mark
	fileV1Hex := "01" + "03" + "01aa000000000000000000000000000001" + "02bb000000000000000000000000000002" +
		"000009ed" + "00000011" +
		"fffffffd49ef6f00" + "00000000" + "8000000000000000" + "00000000" + // birth 1601, access zero
		"000000006b49d200" + "0000007b" + "000000006b49d200" + "0000007b" +
		"00000000000000000000000000000009" + "0000000000000002" + "0000000000001000" +
		"00000000000000000000000000000007" + "0000000000000006" + "0000000000000008" + "00000002" + "0000000000000003" +
		"00000000000000000000000000000000" + "0000000000000003" + "0000000000000004" + "000000000000002a" +
		"087665726966696572" + "022f61" + "00000000" + "00000000" + "00000000000000000000000000000000"
	fileV2Hex := "02" + fileV1Hex[2:] + "00000000000000000000000000000000" + "0000000000000000"
	fr := f
	fr.RemovedThrough, fr.RemovedFrom = entity.VersionOf(12), 3*mib
	fileV2RemovedHex := "02" + fileV1Hex[2:] + hexU64(0) + hexU64(12) + hexU64(3*mib)
	unsizedHex := strings.Replace(fileV2Hex, hexU64(2)+hexU64(4096), hexU64(0)+hexU64(4096), 1)
	// Every flag there was before the sparse marker reads back as itself, the
	// marker clear.
	flagged, marked := f, f
	flagged.Flags = entity.FlagHidden | entity.FlagSystem | entity.FlagArchive | entity.FlagReadOnly | entity.FlagImmutable | entity.FlagAppendOnly
	marked.Flags = entity.FlagSparse
	const modeHex = "000009ed"
	flaggedHex := strings.Replace(fileV2Hex, modeHex+"00000011", modeHex+"0000003f", 1)
	markedHex := strings.Replace(fileV2Hex, modeHex+"00000011", modeHex+"00000040", 1)
	return []codecCase{
		{"file with every flag before sparse", flagged, mustHex(flaggedHex), flaggedHex,
			func(b []byte) (any, error) { return decodeFile(sid, fid, b) }},
		{"file marked sparse", marked, encodeFile(marked), markedHex,
			func(b []byte) (any, error) { return decodeFile(sid, fid, b) }},
		{"symlink stored with no size", f, mustHex(unsizedHex), unsizedHex,
			func(b []byte) (any, error) { return decodeFile(sid, fid, b) }},
		{"file", f, encodeFile(f), fileV2Hex,
			func(b []byte) (any, error) { return decodeFile(sid, fid, b) }},
		{"file before removed-through", f, mustHex(fileV1Hex), fileV1Hex,
			func(b []byte) (any, error) { return decodeFile(sid, fid, b) }},
		{"file with removal bounds", fr, encodeFile(fr), fileV2RemovedHex,
			func(b []byte) (any, error) { return decodeFile(sid, fid, b) }},
		{"quota", uq, encodeQuota(uq), "02" + uqHex + "00",
			func(b []byte) (any, error) { return decodeQuota(sid, append([]byte{quotaPrincipal}, pid[:]...), b) }},
		{"quota managed", mq, encodeQuota(mq), "02" + uqHex + markHex,
			func(b []byte) (any, error) { return decodeQuota(sid, append([]byte{quotaPrincipal}, pid[:]...), b) }},
		{"quota before marks", uq, mustHex("01" + uqHex), "01" + uqHex,
			func(b []byte) (any, error) { return decodeQuota(sid, append([]byte{quotaPrincipal}, pid[:]...), b) }},
		{"project quota", pq, encodeQuota(pq),
			"02" + "00" + hexU64(0) + hexU64(1000) + strings.Repeat(hexU64(0), 4) + hexU64(0) + hexU64(0) + "00",
			func(b []byte) (any, error) { return decodeQuota(sid, keys.Uint64([]byte{quotaProject}, 7), b) }},
		{"soft exceeded since", t0, encodeSince(t0), "01" + "000000006b49d200" + "0000007b",
			func(b []byte) (any, error) { return decodeSince(b) }},
		{"entry", e, encodeEntry(e),
			"01" + "06524541444d45" + "00000000000000000000000000000002" + "01" + "000000000000002a",
			func(b []byte) (any, error) { return decodeEntry(fid, b) }},
		{"acl", acl, encodeACL(acl), "02" + "01" + "06" + oldACLHex[4:],
			func(b []byte) (any, error) { return decodeACL(b) }},
		{"acl before the audit list's flags", oldACL, mustHex(oldACLHex), oldACLHex,
			func(b []byte) (any, error) { return decodeACL(b) }},
		{"xattr", entity.Xattr{File: fid, Name: []byte("user.k"), Value: []byte("v")}, encodeXattr([]byte("v")), "01" + "0176",
			func(b []byte) (any, error) { return decodeXattr(fid, []byte("user.k"), b) }},
		{"delta", d, encodeDelta(d),
			"01" + "000000006b49d200" + "0000007b" + "000000006b49d200" + "0000007b" + "0000000000000000000000000000000b" + "0000000000000001" + "ffffffffffffffff",
			func(b []byte) (any, error) { return decodeDelta(b) }},
	}
}

func TestFileCodecs(t *testing.T) {
	for _, c := range fileCodecCases() {
		t.Run(c.name, func(t *testing.T) {
			if got := hex.EncodeToString(c.enc); got != c.golden {
				t.Errorf("encoding\n got %s\nwant %s", got, c.golden)
			}
			got, err := c.dec(c.enc)
			if err != nil || !reflect.DeepEqual(got, c.value) {
				t.Fatalf("round trip:\n got %+v, %v\nwant %+v", got, err, c.value)
			}
			if _, err := c.dec(append([]byte{0xff}, c.enc[1:]...)); !errors.Is(err, codec.ErrVersion) {
				t.Errorf("unknown version: %v", err)
			}
			if _, err := c.dec(append(c.enc, 0)); !errors.Is(err, codec.ErrTrailing) {
				t.Errorf("trailing byte: %v", err)
			}
			for n := range len(c.enc) {
				if _, err := c.dec(c.enc[:n]); err == nil {
					t.Errorf("truncated to %d bytes: decoded", n)
				}
			}
		})
	}
}

// A file whose ACL record was written at version 1 reads through the store
// as it did, the audit list's flags none, and a set of one part rewrites the
// record keeping every other part.
func TestAVersion1ACLRecordReadsAndIsSetByParts(t *testing.T) {
	f := newContentFix(t, nil)
	ctx := t.Context()
	file := f.file(0)
	rows(t, f.s, aclKey(f.share, file), mustHex(oldACLHex))
	files, h := f.s.Files(), entity.NewHandle(f.share, file)
	id := entity.Identity{Privileged: true, Admin: true, Access: entity.AccessAdmin}
	const whole = entity.ACLAccess | entity.ACLAudit | entity.ACLListFlags
	got, err := files.ACL(ctx, id, h, whole, nil)
	if err != nil || !reflect.DeepEqual(got.ACL, oldACL) {
		t.Fatalf("a version 1 ACL record read %+v, %v; want %+v", got.ACL, err, oldACL)
	}
	set := &entity.ACLSet{ACL: entity.ACL{Audit: oldACL.Audit, AuditFlags: entity.ACLDefaulted}, Parts: entity.ACLAudit | entity.ACLListFlags}
	if _, err := files.SetAttrs(ctx, id, h, entity.Attrs{}, nil, set, nil); err != nil {
		t.Fatal(err)
	}
	want := oldACL
	want.AuditFlags = entity.ACLDefaulted
	if got, err := files.ACL(ctx, id, h, whole, nil); err != nil || !reflect.DeepEqual(got.ACL, want) {
		t.Errorf("the record after a set of its audit list's flags: %+v, %v; want %+v", got.ACL, err, want)
	}
}

// FuzzACLRecord decodes any bytes as an ACL record, either version. Nothing
// panics, and a record it accepts encodes to one that decodes to it again,
// a version 1 record's flags and lists included.
func FuzzACLRecord(f *testing.F) {
	both := oldACL
	both.AuditFlags = entity.ACLAutoInherited | entity.ACLDefaulted
	for _, b := range [][]byte{mustHex(oldACLHex), encodeACL(both), encodeACL(entity.ACL{AuditFlags: entity.ACLDefaulted})} {
		f.Add(b)
		f.Add(b[:len(b)/2])
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		a, err := decodeACL(b)
		if err != nil {
			return
		}
		if got, err := decodeACL(encodeACL(a)); err != nil || !reflect.DeepEqual(got, a) {
			t.Fatalf("%x decoded to %+v, which re-decoded to %+v, %v", b, a, got, err)
		}
	})
}
