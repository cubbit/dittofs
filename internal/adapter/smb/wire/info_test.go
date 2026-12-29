package wire_test

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"go/ast"
	"go/parser"
	"go/token"
	"reflect"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/resources"
)

// infoVector is one information class's bytes and the struct they are.
type infoVector struct {
	from string // the MS-FSCC section its layout was written from, or its golden file
	want codec
	b    []byte
}

// unhex is s's bytes, one group a field.
func unhex(s string) []byte {
	b, err := hex.DecodeString(strings.ReplaceAll(s, " ", ""))
	if err != nil {
		panic(err)
	}
	return b
}

// infoLayouts are every class's bytes, written from its field table in MS-FSCC,
// which gives no example of one: each byte of a number is another, so a field
// read at another's place or of another's width differs, and a list holds two
// entries, the first padded and the last not. They are no server's bytes:
// infoCaptures has those.
func infoLayouts() []infoVector {
	return []infoVector{
		{"MS-FSCC 2.4.7", &wire.FileBasicInformation{CreationTime: 0x807060504030201, LastAccessTime: 0x100f0e0d0c0b0a09, LastWriteTime: 0x1817161514131211, ChangeTime: 0x201f1e1d1c1b1a19, FileAttributes: 0x24232221},
			unhex("0102030405060708 090a0b0c0d0e0f10 1112131415161718 191a1b1c1d1e1f20 21222324 00000000")},
		{"MS-FSCC 2.4.47", &wire.FileStandardInformation{AllocationSize: 0x807060504030201, EndOfFile: 0x100f0e0d0c0b0a09, NumberOfLinks: 0x14131211, DeletePending: 0x15, Directory: 0x16},
			unhex("0102030405060708 090a0b0c0d0e0f10 11121314 15 16 0000")},
		{"MS-FSCC 2.4.27", &wire.FileInternalInformation{IndexNumber: 0x807060504030201},
			unhex("0102030405060708")},
		{"MS-FSCC 2.4.13", &wire.FileEaInformation{EaSize: 0x4030201},
			unhex("01020304")},
		{"MS-FSCC 2.4.1", &wire.FileAccessInformation{AccessFlags: 0x4030201},
			unhex("01020304")},
		{"MS-FSCC 2.4.42.2", &wire.FileRenameInformation{ReplaceIfExists: 1, RootDirectory: 0x908070605040302, FileName: "\\d\\é"},
			unhex("01 00000000000000 0203040506070809 08000000 5c0064005c00e900")},
		{"MS-FSCC 2.4.28.2", &wire.FileLinkInformation{ReplaceIfExists: 1, RootDirectory: 0x908070605040302, FileName: "\\d\\é"},
			unhex("01 00000000000000 0203040506070809 08000000 5c0064005c00e900")},
		{"MS-FSCC 2.4.11", &wire.FileDispositionInformation{DeletePending: 1},
			unhex("01")},
		{"MS-FSCC 2.4.40", &wire.FilePositionInformation{CurrentByteOffset: 0x807060504030201},
			unhex("0102030405060708")},
		{"MS-FSCC 2.4.31", &wire.FileModeInformation{Mode: 0x4030201},
			unhex("01020304")},
		{"MS-FSCC 2.4.3", &wire.FileAlignmentInformation{AlignmentRequirement: 0x4030201},
			unhex("01020304")},
		{"MS-FSCC 2.4.2", &wire.FileAllInformation{CreationTime: 0x807060504030201, LastAccessTime: 0x100f0e0d0c0b0a09, LastWriteTime: 0x1817161514131211, ChangeTime: 0x201f1e1d1c1b1a19, FileAttributes: 0x24232221, AllocationSize: 0x2c2b2a2928272625, EndOfFile: 0x34333231302f2e2d, NumberOfLinks: 0x38373635, DeletePending: 0x39, Directory: 0x3a, IndexNumber: 0x4241403f3e3d3c3b, EaSize: 0x46454443, AccessFlags: 0x4a494847, CurrentByteOffset: 0x5251504f4e4d4c4b, Mode: 0x56555453, AlignmentRequirement: 0x5a595857, FileName: "\\d\\é"},
			unhex("0102030405060708 090a0b0c0d0e0f10 1112131415161718 191a1b1c1d1e1f20 21222324 00000000 25262728292a2b2c 2d2e2f3031323334 35363738 39 3a 0000 3b3c3d3e3f404142 43444546 4748494a 4b4c4d4e4f505152 53545556 5758595a 08000000 5c0064005c00e900")},
		{"MS-FSCC 2.4.4", &wire.FileAllocationInformation{AllocationSize: 0x807060504030201},
			unhex("0102030405060708")},
		{"MS-FSCC 2.4.14", &wire.FileEndOfFileInformation{EndOfFile: 0x807060504030201},
			unhex("0102030405060708")},
		{"MS-FSCC 2.4.9", &wire.FileCompressionInformation{CompressedFileSize: 0x807060504030201, CompressionFormat: 0xa09, CompressionUnitShift: 0xb, ChunkShift: 0xc, ClusterShift: 0xd},
			unhex("0102030405060708 090a 0b 0c 0d 000000")},
		{"MS-FSCC 2.4.34", &wire.FileNetworkOpenInformation{CreationTime: 0x807060504030201, LastAccessTime: 0x100f0e0d0c0b0a09, LastWriteTime: 0x1817161514131211, ChangeTime: 0x201f1e1d1c1b1a19, AllocationSize: 0x2827262524232221, EndOfFile: 0x302f2e2d2c2b2a29, FileAttributes: 0x34333231},
			unhex("0102030405060708 090a0b0c0d0e0f10 1112131415161718 191a1b1c1d1e1f20 2122232425262728 292a2b2c2d2e2f30 31323334 00000000")},
		{"MS-FSCC 2.4.6", &wire.FileAttributeTagInformation{FileAttributes: 0x4030201, ReparseTag: 0x8070605},
			unhex("01020304 05060708")},
		{"MS-FSCC 2.4.35", &wire.FileNormalizedNameInformation{FileName: "\\d\\é"},
			unhex("08000000 5c0064005c00e900")},
		{"MS-FSCC 2.4.26", &wire.FileIDInformation{VolumeSerialNumber: 0x807060504030201, FileID: [16]byte{0x09, 0x0a, 0x0b, 0x0c, 0x0d, 0x0e, 0x0f, 0x10, 0x11, 0x12, 0x13, 0x14, 0x15, 0x16, 0x17, 0x18}},
			unhex("0102030405060708 090a0b0c0d0e0f101112131415161718")},
		{"MS-FSCC 2.4.12", &wire.FileDispositionInformationEx{Flags: 0x4030201},
			unhex("01020304")},
		{"MS-FSCC 2.5.9", &wire.FileFsVolumeInformation{VolumeCreationTime: 0x807060504030201, VolumeSerialNumber: 0xc0b0a09, SupportsObjects: 0xd, VolumeLabel: "\\d\\é"},
			unhex("0102030405060708 090a0b0c 08000000 0d 00 5c0064005c00e900")},
		{"MS-FSCC 2.5.8", &wire.FileFsSizeInformation{TotalAllocationUnits: 0x807060504030201, AvailableAllocationUnits: 0x100f0e0d0c0b0a09, SectorsPerAllocationUnit: 0x14131211, BytesPerSector: 0x18171615},
			unhex("0102030405060708 090a0b0c0d0e0f10 11121314 15161718")},
		{"MS-FSCC 2.5.10", &wire.FileFsDeviceInformation{DeviceType: 0x4030201, Characteristics: 0x8070605},
			unhex("01020304 05060708")},
		{"MS-FSCC 2.5.1", &wire.FileFsAttributeInformation{FileSystemAttributes: 0x4030201, MaximumComponentNameLength: 0x8070605, FileSystemName: "\\d\\é"},
			unhex("01020304 05060708 08000000 5c0064005c00e900")},
		{"MS-FSCC 2.5.2", &wire.FileFsControlInformation{DefaultQuotaThreshold: 0x807060504030201, DefaultQuotaLimit: 0x100f0e0d0c0b0a09, FileSystemControlFlags: 0x14131211},
			unhex("0000000000000000 0000000000000000 0000000000000000 0102030405060708 090a0b0c0d0e0f10 11121314 00000000")},
		{"MS-FSCC 2.5.4", &wire.FileFsFullSizeInformation{TotalAllocationUnits: 0x807060504030201, CallerAvailableAllocationUnits: 0x100f0e0d0c0b0a09, ActualAvailableAllocationUnits: 0x1817161514131211, SectorsPerAllocationUnit: 0x1c1b1a19, BytesPerSector: 0x201f1e1d},
			unhex("0102030405060708 090a0b0c0d0e0f10 1112131415161718 191a1b1c 1d1e1f20")},
		{"MS-FSCC 2.5.6", &wire.FileFsObjectIDInformation{ObjectID: [16]byte{0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08, 0x09, 0x0a, 0x0b, 0x0c, 0x0d, 0x0e, 0x0f, 0x10}},
			unhex("0102030405060708090a0b0c0d0e0f10 000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000")},
		{"MS-FSCC 2.5.7", &wire.FileFsSectorSizeInformation{LogicalBytesPerSector: 0x4030201, PhysicalBytesPerSectorForAtomicity: 0x8070605, PhysicalBytesPerSectorForPerformance: 0xc0b0a09, FileSystemEffectivePhysicalBytesPerSectorForAtomicity: 0x100f0e0d, Flags: 0x14131211, ByteOffsetForSectorAlignment: 0x18171615, ByteOffsetForPartitionAlignment: 0x1c1b1a19},
			unhex("01020304 05060708 090a0b0c 0d0e0f10 11121314 15161718 191a1b1c")},
		{"MS-FSCC 2.4.16", &wire.FileFullEaInformation{EAs: []wire.FullEa{
			{Flags: 1, Name: []byte("A"), Value: []byte("one")},
			{Flags: 2, Name: []byte("EA")},
		}},
			unhex("10000000 01 01 0300 4100 6f6e65 000000" +
				"00000000 02 02 0000 454100")},
		{"MS-FSCC 2.4.16.1", &wire.FileGetEaInformation{Names: []wire.GetEa{
			{Name: []byte("A")},
			{Name: []byte("EA")},
		}},
			unhex("08000000 01 4100 00" +
				"00000000 02 454100")},
		{"MS-FSCC 2.4.49", &wire.FileStreamInformation{Streams: []wire.FileStream{
			{StreamSize: 0x807060504030201, StreamAllocationSize: 0x100f0e0d0c0b0a09, StreamName: ":s:$DATA"},
			{StreamSize: 0x1817161514131211, StreamAllocationSize: 0x201f1e1d1c1b1a19, StreamName: "::$DATA"},
		}},
			unhex("28000000 10000000 0102030405060708 090a0b0c0d0e0f10 3a0073003a0024004400410054004100" +
				"00000000 0e000000 1112131415161718 191a1b1c1d1e1f20 3a003a0024004400410054004100")},
		{"MS-FSCC 2.4.10", &wire.FileDirectoryInformation{Entries: []wire.DirectoryEntry{
			{CreationTime: 0x807060504030201, LastAccessTime: 0x100f0e0d0c0b0a09, LastWriteTime: 0x1817161514131211, ChangeTime: 0x201f1e1d1c1b1a19, EndOfFile: 0x2827262524232221, AllocationSize: 0x302f2e2d2c2b2a29, FileAttributes: 0x34333231, FileName: "a"},
			{CreationTime: 0x3c3b3a3938373635, LastAccessTime: 0x44434241403f3e3d, LastWriteTime: 0x4c4b4a4948474645, ChangeTime: 0x54535251504f4e4d, EndOfFile: 0x5c5b5a5958575655, AllocationSize: 0x64636261605f5e5d, FileAttributes: 0x68676665, FileName: "éb"},
		}},
			unhex("48000000 00000000 0102030405060708 090a0b0c0d0e0f10 1112131415161718 191a1b1c1d1e1f20 2122232425262728 292a2b2c2d2e2f30 31323334 02000000 6100 000000000000" +
				"00000000 00000000 35363738393a3b3c 3d3e3f4041424344 45464748494a4b4c 4d4e4f5051525354 55565758595a5b5c 5d5e5f6061626364 65666768 04000000 e9006200")},
		{"MS-FSCC 2.4.15", &wire.FileFullDirectoryInformation{Entries: []wire.FullDirectoryEntry{
			{CreationTime: 0x807060504030201, LastAccessTime: 0x100f0e0d0c0b0a09, LastWriteTime: 0x1817161514131211, ChangeTime: 0x201f1e1d1c1b1a19, EndOfFile: 0x2827262524232221, AllocationSize: 0x302f2e2d2c2b2a29, FileAttributes: 0x34333231, EaSize: 0x38373635, FileName: "a"},
			{CreationTime: 0x403f3e3d3c3b3a39, LastAccessTime: 0x4847464544434241, LastWriteTime: 0x504f4e4d4c4b4a49, ChangeTime: 0x5857565554535251, EndOfFile: 0x605f5e5d5c5b5a59, AllocationSize: 0x6867666564636261, FileAttributes: 0x6c6b6a69, EaSize: 0x706f6e6d, FileName: "éb"},
		}},
			unhex("48000000 00000000 0102030405060708 090a0b0c0d0e0f10 1112131415161718 191a1b1c1d1e1f20 2122232425262728 292a2b2c2d2e2f30 31323334 02000000 35363738 6100 0000" +
				"00000000 00000000 393a3b3c3d3e3f40 4142434445464748 494a4b4c4d4e4f50 5152535455565758 595a5b5c5d5e5f60 6162636465666768 696a6b6c 04000000 6d6e6f70 e9006200")},
		{"MS-FSCC 2.4.8", &wire.FileBothDirectoryInformation{Entries: []wire.BothDirectoryEntry{
			{CreationTime: 0x807060504030201, LastAccessTime: 0x100f0e0d0c0b0a09, LastWriteTime: 0x1817161514131211, ChangeTime: 0x201f1e1d1c1b1a19, EndOfFile: 0x2827262524232221, AllocationSize: 0x302f2e2d2c2b2a29, FileAttributes: 0x34333231, EaSize: 0x38373635, FileName: "a"},
			{CreationTime: 0x403f3e3d3c3b3a39, LastAccessTime: 0x4847464544434241, LastWriteTime: 0x504f4e4d4c4b4a49, ChangeTime: 0x5857565554535251, EndOfFile: 0x605f5e5d5c5b5a59, AllocationSize: 0x6867666564636261, FileAttributes: 0x6c6b6a69, EaSize: 0x706f6e6d, FileName: "éb"},
		}},
			unhex("60000000 00000000 0102030405060708 090a0b0c0d0e0f10 1112131415161718 191a1b1c1d1e1f20 2122232425262728 292a2b2c2d2e2f30 31323334 02000000 35363738 00 00 000000000000000000000000000000000000000000000000 6100" +
				"00000000 00000000 393a3b3c3d3e3f40 4142434445464748 494a4b4c4d4e4f50 5152535455565758 595a5b5c5d5e5f60 6162636465666768 696a6b6c 04000000 6d6e6f70 00 00 000000000000000000000000000000000000000000000000 e9006200")},
		{"MS-FSCC 2.4.33", &wire.FileNamesInformation{Entries: []wire.NamesEntry{
			{FileName: "a"},
			{FileName: "éb"},
		}},
			unhex("10000000 00000000 02000000 6100 0000" +
				"00000000 00000000 04000000 e9006200")},
		{"MS-FSCC 2.4.22", &wire.FileIDBothDirectoryInformation{Entries: []wire.IDBothDirectoryEntry{
			{CreationTime: 0x807060504030201, LastAccessTime: 0x100f0e0d0c0b0a09, LastWriteTime: 0x1817161514131211, ChangeTime: 0x201f1e1d1c1b1a19, EndOfFile: 0x2827262524232221, AllocationSize: 0x302f2e2d2c2b2a29, FileAttributes: 0x34333231, EaSize: 0x38373635, FileID: 0x403f3e3d3c3b3a39, FileName: "a"},
			{CreationTime: 0x4847464544434241, LastAccessTime: 0x504f4e4d4c4b4a49, LastWriteTime: 0x5857565554535251, ChangeTime: 0x605f5e5d5c5b5a59, EndOfFile: 0x6867666564636261, AllocationSize: 0x706f6e6d6c6b6a69, FileAttributes: 0x74737271, EaSize: 0x78777675, FileID: 0x807f7e7d7c7b7a79, FileName: "éb"},
		}},
			unhex("70000000 00000000 0102030405060708 090a0b0c0d0e0f10 1112131415161718 191a1b1c1d1e1f20 2122232425262728 292a2b2c2d2e2f30 31323334 02000000 35363738 00 00 000000000000000000000000000000000000000000000000 0000 393a3b3c3d3e3f40 6100 000000000000" +
				"00000000 00000000 4142434445464748 494a4b4c4d4e4f50 5152535455565758 595a5b5c5d5e5f60 6162636465666768 696a6b6c6d6e6f70 71727374 04000000 75767778 00 00 000000000000000000000000000000000000000000000000 0000 797a7b7c7d7e7f80 e9006200")},
		{"MS-FSCC 2.4.24", &wire.FileIDFullDirectoryInformation{Entries: []wire.IDFullDirectoryEntry{
			{CreationTime: 0x807060504030201, LastAccessTime: 0x100f0e0d0c0b0a09, LastWriteTime: 0x1817161514131211, ChangeTime: 0x201f1e1d1c1b1a19, EndOfFile: 0x2827262524232221, AllocationSize: 0x302f2e2d2c2b2a29, FileAttributes: 0x34333231, EaSize: 0x38373635, FileID: 0x403f3e3d3c3b3a39, FileName: "a"},
			{CreationTime: 0x4847464544434241, LastAccessTime: 0x504f4e4d4c4b4a49, LastWriteTime: 0x5857565554535251, ChangeTime: 0x605f5e5d5c5b5a59, EndOfFile: 0x6867666564636261, AllocationSize: 0x706f6e6d6c6b6a69, FileAttributes: 0x74737271, EaSize: 0x78777675, FileID: 0x807f7e7d7c7b7a79, FileName: "éb"},
		}},
			unhex("58000000 00000000 0102030405060708 090a0b0c0d0e0f10 1112131415161718 191a1b1c1d1e1f20 2122232425262728 292a2b2c2d2e2f30 31323334 02000000 35363738 00000000 393a3b3c3d3e3f40 6100 000000000000" +
				"00000000 00000000 4142434445464748 494a4b4c4d4e4f50 5152535455565758 595a5b5c5d5e5f60 6162636465666768 696a6b6c6d6e6f70 71727374 04000000 75767778 00000000 797a7b7c7d7e7f80 e9006200")},
		{"MS-FSCC 2.4.23", &wire.FileIDExtdDirectoryInformation{Entries: []wire.IDExtdDirectoryEntry{
			{CreationTime: 0x807060504030201, LastAccessTime: 0x100f0e0d0c0b0a09, LastWriteTime: 0x1817161514131211, ChangeTime: 0x201f1e1d1c1b1a19, EndOfFile: 0x2827262524232221, AllocationSize: 0x302f2e2d2c2b2a29, FileAttributes: 0x34333231, EaSize: 0x38373635, ReparsePointTag: 0x3c3b3a39, FileID: [16]byte{0x3d, 0x3e, 0x3f, 0x40, 0x41, 0x42, 0x43, 0x44, 0x45, 0x46, 0x47, 0x48, 0x49, 0x4a, 0x4b, 0x4c}, FileName: "a"},
			{CreationTime: 0x54535251504f4e4d, LastAccessTime: 0x5c5b5a5958575655, LastWriteTime: 0x64636261605f5e5d, ChangeTime: 0x6c6b6a6968676665, EndOfFile: 0x74737271706f6e6d, AllocationSize: 0x7c7b7a7978777675, FileAttributes: 0x807f7e7d, EaSize: 0x84838281, ReparsePointTag: 0x88878685, FileID: [16]byte{0x89, 0x8a, 0x8b, 0x8c, 0x8d, 0x8e, 0x8f, 0x90, 0x91, 0x92, 0x93, 0x94, 0x95, 0x96, 0x97, 0x98}, FileName: "éb"},
		}},
			unhex("60000000 00000000 0102030405060708 090a0b0c0d0e0f10 1112131415161718 191a1b1c1d1e1f20 2122232425262728 292a2b2c2d2e2f30 31323334 02000000 35363738 393a3b3c 3d3e3f404142434445464748494a4b4c 6100 000000000000" +
				"00000000 00000000 4d4e4f5051525354 55565758595a5b5c 5d5e5f6061626364 65666768696a6b6c 6d6e6f7071727374 75767778797a7b7c 7d7e7f80 04000000 81828384 85868788 898a8b8c8d8e8f909192939495969798 e9006200")},
		{"MS-SMB2 2.2.37.1", &wire.QueryQuotaInfo{ReturnSingle: 1, SIDs: []byte{2, 3}},
			unhex("01 00 0000 02000000 00000000 00000000 0203")},
		{"MS-FSCC 2.4.41.1", &wire.FileGetQuotaInformation{SIDs: []wire.GetQuota{{SID: []byte{1, 2}}, {SID: []byte{3}}}},
			unhex("0c000000 02000000 0102 0000 00000000 01000000 03")},
		{"MS-FSCC 2.4.41", &wire.FileQuotaInformation{Quotas: []wire.QuotaEntry{
			{QuotaUsed: 0x807060504030201, QuotaThreshold: 0x100f0e0d0c0b0a09, QuotaLimit: 0x1817161514131211, SID: []byte{0x19, 0x1a, 0x1b}},
			{QuotaUsed: 0x201f1e1d1c1b1a19, SID: []byte{0x21}},
		}},
			unhex("30000000 03000000 0000000000000000 0102030405060708 090a0b0c0d0e0f10 1112131415161718 191a1b 0000000000" +
				"00000000 01000000 0000000000000000 191a1b1c1d1e1f20 0000000000000000 0000000000000000 21")},
	}
}

// infoCaptures are the information the reference server answered or its client
// sent, in a golden message's buffer: every class its captures hold. They hold
// none of classes 19, 20, 48, 59 and 64, of a FileFullEaInformation query's
// name list, of file system classes 7, 8 and 11, nor of directory classes 1,
// 2, 3, 38 and 60, which infoLayouts alone checks.
func infoCaptures(t testing.TB) []infoVector {
	cs := []struct {
		file string
		want codec
	}{
		{"io-setinfo-times-request", &wire.FileBasicInformation{CreationTime: 0x1de6755074c1000, LastAccessTime: 0x1de209c1e1e9000, LastWriteTime: 0x1ddd9e334f11000, ChangeTime: 0x1ddaabd44281000, FileAttributes: 0x80}},
		{"info-setinfo-basic-request", &wire.FileBasicInformation{CreationTime: 0xffffffffffffffff, LastAccessTime: 0xffffffffffffffff, ChangeTime: 0xffffffffffffffff, FileAttributes: 0x21}},
		{"info-queryinfo-standard-reply", &wire.FileStandardInformation{AllocationSize: 0x1000, NumberOfLinks: 1}},
		{"info-queryinfo-internal-reply", &wire.FileInternalInformation{IndexNumber: 0xd}},
		{"info-queryinfo-ea-reply", &wire.FileEaInformation{EaSize: 0x2d}},
		{"info-queryinfo-access-reply", &wire.FileAccessInformation{AccessFlags: 0x1f01ff}},
		{"info-setinfo-rename-request", &wire.FileRenameInformation{FileName: "info-renamed"}},
		{"info-setinfo-link-request", &wire.FileLinkInformation{FileName: "\\info-link"}},
		{"info-setinfo-disposition-request", &wire.FileDispositionInformation{DeletePending: 1}},
		{"durable-setinfo-position-request", &wire.FilePositionInformation{CurrentByteOffset: 0x1000}},
		{"io-create-ea-request", &wire.FileFullEaInformation{EAs: []wire.FullEa{
			{Name: []byte("EAONE"), Value: []byte("VALUE1")},
			{Name: []byte("SECONDEA"), Value: []byte("ValueTwo")},
		}}},
		{"info-queryinfo-mode-reply", &wire.FileModeInformation{Mode: 0x20}},
		{"info-queryinfo-alignment-reply", &wire.FileAlignmentInformation{}},
		{"info-queryinfo-file-reply", &wire.FileAllInformation{CreationTime: 0x1dd932a50c8c348, LastAccessTime: 0x1dd932a50c8c348, LastWriteTime: 0x1dd932a50c8da61, ChangeTime: 0x1dd932a50c8da61, FileAttributes: 0x20, AllocationSize: 0x2000, EndOfFile: 0xcd, NumberOfLinks: 1, IndexNumber: 0xd, AccessFlags: 0x80, Mode: 0x20, FileName: "\\info-file"}},
		{"info-queryinfo-all-reply", &wire.FileAllInformation{CreationTime: 0x1dd932a50e54b74, LastAccessTime: 0x1dd932a50e54b74, LastWriteTime: 0x1dd932a50e54b74, ChangeTime: 0x1dd932a50e54b74, FileAttributes: 0x20, AllocationSize: 0x1000, NumberOfLinks: 1, IndexNumber: 0xd, EaSize: 0x2d, AccessFlags: 0x1f01ff, Mode: 0x20, FileName: "\\bufsize.txt"}},
		{"info-queryinfo-streams-reply", &wire.FileStreamInformation{Streams: []wire.FileStream{
			{StreamSize: 0xcd, StreamAllocationSize: 0x2000, StreamName: "::$DATA"},
		}}},
		{"info-queryinfo-compression-reply", &wire.FileCompressionInformation{}},
		{"info-queryinfo-networkopen-reply", &wire.FileNetworkOpenInformation{CreationTime: 0x1dd932a50e54b74, LastAccessTime: 0x1dd932a50e54b74, LastWriteTime: 0x1dd932a50e54b74, ChangeTime: 0x1dd932a50e54b74, AllocationSize: 0x1000, FileAttributes: 0x20}},
		{"info-queryinfo-attributetag-reply", &wire.FileAttributeTagInformation{FileAttributes: 0x20}},
		{"info-queryinfo-fsvolume-reply", &wire.FileFsVolumeInformation{VolumeCreationTime: 0x1dd932a4f3a46b7, VolumeSerialNumber: 0x71dc0eb6, VolumeLabel: "profiles"}},
		{"info-queryinfo-fssize-reply", &wire.FileFsSizeInformation{TotalAllocationUnits: 0x7c6ddc, AvailableAllocationUnits: 0x75c700, SectorsPerAllocationUnit: 2, BytesPerSector: 0x200}},
		{"info-queryinfo-fsdevice-reply", &wire.FileFsDeviceInformation{DeviceType: 7, Characteristics: 0x20}},
		{"info-queryinfo-filesystem-reply", &wire.FileFsAttributeInformation{FileSystemAttributes: 0x1006f, MaximumComponentNameLength: 0xff, FileSystemName: "NTFS"}},
		{"info-querydirectory-names-reply", &wire.FileNamesInformation{Entries: []wire.NamesEntry{
			{FileName: "."},
			{FileName: ".."},
			{FileName: "file1.txt"},
			{FileName: "tmp1.txt"},
		}}},
		{"info-querydirectory-reply", &wire.FileIDBothDirectoryInformation{Entries: []wire.IDBothDirectoryEntry{
			{CreationTime: 0x1dd932a4f3a46b7, LastAccessTime: 0x1dd932a4f3a46b7, LastWriteTime: 0x1dd932a50c8c348, ChangeTime: 0x1dd932a50c8c348, FileAttributes: 0x10, FileID: 2, FileName: "."},
			{CreationTime: 0x1dd9121a97255ec, LastAccessTime: 0x1dd9121a97255ec, LastWriteTime: 0x1dd932a486af6a6, ChangeTime: 0x1dd932a486af6a6, FileAttributes: 0x10, FileID: 0x4000928c74, FileName: ".."},
			{CreationTime: 0x1dd932a4cea89e9, LastAccessTime: 0x1dd932a4cea89e9, LastWriteTime: 0x1dd932a4ceac347, ChangeTime: 0x1dd932a4ceac347, EndOfFile: 0x10000, AllocationSize: 0x11000, FileAttributes: 0x20, FileID: 0xc, FileName: "smb2_readtest.dat"},
			{CreationTime: 0x1dd932a4cf86d8e, LastAccessTime: 0x1dd932a4cf86d8e, LastWriteTime: 0x1dd932a4cf86d8e, ChangeTime: 0x1dd932a4cf86d8e, FileAttributes: 0x10, FileID: 0x60001, FileName: "smb2_readtest.dir"},
			{CreationTime: 0x1dd932a50c8c348, LastAccessTime: 0x1dd932a50c8c348, LastWriteTime: 0x1dd932a50c8da61, ChangeTime: 0x1dd932a50c8da61, EndOfFile: 0xcd, AllocationSize: 0x2000, FileAttributes: 0x20, FileID: 0xd, FileName: "info-file"},
			{CreationTime: 0x1dd932a46fedc00, LastAccessTime: 0x1dd932a46fedc00, LastWriteTime: 0x1dd932a46fedc00, ChangeTime: 0x1dd932a46fedc00, FileAttributes: 0x10, FileID: 0xb, FileName: "lost+found"},
			{CreationTime: 0x1dd932a4cbefc64, LastAccessTime: 0x1dd932a4cc00cba, LastWriteTime: 0x1dd932a4cc00cba, ChangeTime: 0x1dd932a4cc00cba, FileAttributes: 0x10, FileID: 0x20001, FileName: "smb2_open"},
		}}},
	}
	vs := make([]infoVector, len(cs))
	for i, c := range cs {
		vs[i] = infoVector{c.file, c.want, infoBuffer(t, "samba-"+c.file)}
	}
	return vs
}

// extAPadding is what Samba's client pads samba-io-create-ea-request's last
// entry of 25 bytes with.
const extAPadding = 3

// infoBuffer is the information in the golden message name: a QUERY_INFO or
// QUERY_DIRECTORY reply's buffer (MS-SMB2 2.2.38, 2.2.34), a SET_INFO request's
// (2.2.39), or the data of a CREATE request's one context, an ExtA (2.2.13.2),
// less the padding Samba's client ends its list with, which MS-FSCC 2.4.16 does
// not ask and TestInfoPaddingIsIgnored reads.
func infoBuffer(t testing.TB, name string) []byte {
	const (
		commandCreate  = 0x05
		commandSetInfo = 0x11
	)
	msg := wire.ReadGolden(t, name)
	u16 := func(at int) int { return int(binary.LittleEndian.Uint16(msg[at:])) }
	u32 := func(at int) int { return int(binary.LittleEndian.Uint32(msg[at:])) }
	var off, n int
	switch command, reply := u16(12), u32(16)&wire.FlagServerToRedir != 0; {
	case reply:
		off, n = u16(66), u32(68)
	case command == commandSetInfo:
		n, off = u32(68), u16(72)
	case command == commandCreate:
		ctx := u32(112)
		off, n = ctx+u16(ctx+10), u32(ctx+12)-extAPadding
	default:
		t.Fatalf("%s: a message of command %#x holds no information", name, command)
	}
	return msg[off : off+n]
}

// Each class's bytes decode, whole, to its fields, its fields encode to those
// bytes after whatever the reply holds, and they are refused a byte short.
func TestInfoGoldenVectors(t *testing.T) {
	before := bytes.Repeat([]byte{0xee}, wire.HeaderLen+8) // a reply's header and QUERY_INFO's fixed part
	for _, c := range append(infoLayouts(), infoCaptures(t)...) {
		t.Run(strings.TrimPrefix(reflect.TypeOf(c.want).String(), "*wire.")+"/"+c.from, func(t *testing.T) {
			got := fresh(c.want)
			if n, err := got.DecodeWire(c.b, 0x311); err != nil || n != len(c.b) || !reflect.DeepEqual(got, c.want) {
				t.Errorf("decoded %d of %d bytes (%v) to\n  %+v\nwant\n  %+v", n, len(c.b), err, got, c.want)
			}
			out := resources.Buf{B: bytes.Clone(before)}
			if err := c.want.EncodeWire(0x311, &out); err != nil || !bytes.Equal(out.B, append(bytes.Clone(before), c.b...)) {
				t.Errorf("encoded (%v)\n  %x\nwant\n  %x", err, out.B[len(before):], c.b)
			}
			if n, err := fresh(c.want).DecodeWire(c.b[:len(c.b)-1:len(c.b)-1], 0x311); err == nil {
				t.Errorf("a byte short, %d bytes decode", n)
			}
		})
	}
}

// Every class info.go, dirinfo.go and quota.go declare has a layout vector, so
// one added without a vector fails here. An entry of a list is held by the
// list's.
func TestEveryInfoStructHasAVector(t *testing.T) {
	have := map[string]bool{}
	for _, c := range infoLayouts() {
		have[reflect.TypeOf(c.want).Elem().Name()] = true
	}
	declared := 0
	for _, name := range []string{"info.go", "dirinfo.go", "quota.go"} {
		f, err := parser.ParseFile(token.NewFileSet(), name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range f.Decls {
			gd, ok := decl.(*ast.GenDecl)
			if !ok || gd.Tok != token.TYPE {
				continue
			}
			for _, spec := range gd.Specs {
				name := spec.(*ast.TypeSpec).Name.Name
				if name != "QueryQuotaInfo" && !strings.HasPrefix(name, "File") || name == "FileStream" {
					continue
				}
				declared++
				if !have[name] {
					t.Errorf("%s has no vector in infoLayouts", name)
				}
			}
		}
	}
	if declared != len(have) {
		t.Errorf("%d classes declared, %d with a vector", declared, len(have))
	}
}

// The bounds info.go, dirinfo.go and quota.go spell in their tags, which can name
// no constant.
const (
	units255  = 2 * 255                              // a file name, in UTF-16LE
	streamMax = 2 * (len(":") + 255 + len(":$DATA")) // a stream's name, as it is listed
	pathMax   = 2 * 32767                            // the longest path Windows spells
	eaNameMax = 1<<8 - 1                             // what EaNameLength counts
	eaValMax  = 1<<16 - 1                            // what EaValueLength counts
	sidMax    = 8 + 15*4                             // a SID of the most sub-authorities (MS-DTYP 2.4.2.2)
	listMax   = 8 << 20                              // RFC 22 section 3.3's MaxTransactSize
)

// infoSizes are the most each struct encodes to, its fixed part from MS-FSCC's
// field table and its variable fields' bounds.
func infoSizes() []struct {
	of  shape
	max int
} {
	const list4, list8 = 3 + listMax, 7 + listMax // with the padding an alignment may ask
	return []struct {
		of  shape
		max int
	}{
		{&wire.FileBasicInformation{}, 40},
		{&wire.FileStandardInformation{}, 24},
		{&wire.FileInternalInformation{}, 8},
		{&wire.FileEaInformation{}, 4},
		{&wire.FileAccessInformation{}, 4},
		{&wire.FileRenameInformation{}, 20 + pathMax},
		{&wire.FileLinkInformation{}, 20 + pathMax},
		{&wire.FileDispositionInformation{}, 1},
		{&wire.FilePositionInformation{}, 8},
		{&wire.FileFullEaInformation{}, list4},
		{&wire.FullEa{}, 8 + eaNameMax + 1 + eaValMax},
		{&wire.FileGetEaInformation{}, list4},
		{&wire.GetEa{}, 5 + eaNameMax + 1},
		{&wire.FileModeInformation{}, 4},
		{&wire.FileAlignmentInformation{}, 4},
		{&wire.FileAllInformation{}, 100 + pathMax},
		{&wire.FileAllocationInformation{}, 8},
		{&wire.FileEndOfFileInformation{}, 8},
		{&wire.FileStreamInformation{}, list8},
		{&wire.FileStream{}, 24 + streamMax},
		{&wire.FileCompressionInformation{}, 16},
		{&wire.FileNetworkOpenInformation{}, 56},
		{&wire.FileAttributeTagInformation{}, 8},
		{&wire.FileNormalizedNameInformation{}, 4 + pathMax},
		{&wire.FileIDInformation{}, 24},
		{&wire.FileDispositionInformationEx{}, 4},
		{&wire.FileFsVolumeInformation{}, 18 + units255},
		{&wire.FileFsSizeInformation{}, 24},
		{&wire.FileFsDeviceInformation{}, 8},
		{&wire.FileFsAttributeInformation{}, 12 + units255},
		{&wire.FileFsControlInformation{}, 48},
		{&wire.FileFsFullSizeInformation{}, 32},
		{&wire.FileFsObjectIDInformation{}, 64},
		{&wire.FileFsSectorSizeInformation{}, 28},
		{&wire.FileDirectoryInformation{}, list8},
		{&wire.DirectoryEntry{}, 64 + units255},
		{&wire.FileFullDirectoryInformation{}, list8},
		{&wire.FullDirectoryEntry{}, 68 + units255},
		{&wire.FileBothDirectoryInformation{}, list8},
		{&wire.BothDirectoryEntry{}, 94 + units255},
		{&wire.FileNamesInformation{}, list8},
		{&wire.NamesEntry{}, 12 + units255},
		{&wire.FileIDBothDirectoryInformation{}, list8},
		{&wire.IDBothDirectoryEntry{}, 104 + units255},
		{&wire.FileIDFullDirectoryInformation{}, list8},
		{&wire.IDFullDirectoryEntry{}, 80 + units255},
		{&wire.FileIDExtdDirectoryInformation{}, list8},
		{&wire.IDExtdDirectoryEntry{}, 88 + units255},
		{&wire.QueryQuotaInfo{}, 16 + listMax},
		{&wire.FileGetQuotaInformation{}, list4},
		{&wire.GetQuota{}, 8 + sidMax},
		{&wire.FileQuotaInformation{}, list8},
		{&wire.QuotaEntry{}, 40 + sidMax},
	}
}

func TestInfoMaxWire(t *testing.T) {
	for _, c := range infoSizes() {
		if n := c.of.MaxWire(0x311); n != c.max {
			t.Errorf("%T: %d, want %d", c.of, n, c.max)
		}
	}
}

// A list's entry that cannot be one is refused: a step inside the entry or
// past the list, a length past the entry's bytes, and an extended attribute's name whose terminating null is another
// byte. Each input is its layout vector whole but for the one fault.
func TestInfoRefusals(t *testing.T) {
	layout := map[string][]byte{}
	for _, c := range infoLayouts() {
		layout[reflect.TypeOf(c.want).Elem().Name()] = c.b
	}
	for _, c := range []struct {
		name string
		into codec
		at   int
		put  byte
	}{
		{"an attribute's step inside its fixed part", &wire.FileFullEaInformation{}, 0, 4},
		{"an attribute's step past the list", &wire.FileFullEaInformation{}, 0, 28},
		{"an attribute's name past its entry", &wire.FileFullEaInformation{}, 5, 9},
		{"an attribute's name not ended by a null", &wire.FileFullEaInformation{}, 9, 'B'},
		{"an attribute's value past its entry", &wire.FileFullEaInformation{}, 6, 7},
		{"a queried name past its entry", &wire.FileGetEaInformation{}, 4, 3},
		{"a queried name not ended by a null", &wire.FileGetEaInformation{}, 6, 'B'},
		{"a new name past the request", &wire.FileRenameInformation{}, 16, 10},
		{"a new name of an odd length", &wire.FileRenameInformation{}, 16, 7},
		{"a link's name past the request", &wire.FileLinkInformation{}, 16, 10},
		{"a query's principals past its bytes", &wire.QueryQuotaInfo{}, 4, 3},
		{"a principal's step inside its fixed part", &wire.FileGetQuotaInformation{}, 0, 4},
		{"a principal's step past the list", &wire.FileGetQuotaInformation{}, 0, 24},
		{"a principal's SID past its entry", &wire.FileGetQuotaInformation{}, 4, 5},
	} {
		t.Run(c.name, func(t *testing.T) {
			b := bytes.Clone(layout[reflect.TypeOf(c.into).Elem().Name()])
			b[c.at] = c.put
			if n, err := c.into.DecodeWire(b, 0x311); err == nil {
				t.Errorf("accepted, %d bytes read:\n  %+v", n, c.into)
			}
		})
	}
}

// A list whose entries lie end to end, so that each reads whole but the second
// begins off its class's alignment, is refused; at an aligned step the same
// two are taken.
func TestInfoStepsAreAligned(t *testing.T) {
	for _, c := range []struct {
		name string
		into codec
		b    string
		ok   bool
	}{
		{"an attribute at 14", &wire.FileFullEaInformation{}, "0e000000 00 01 0400 4100 01020304 00000000 00 01 0000 4200", false},
		{"an attribute at 12", &wire.FileFullEaInformation{}, "0c000000 00 01 0200 4100 0102 00000000 00 01 0000 4200", true},
		{"a queried name at 7", &wire.FileGetEaInformation{}, "07000000 01 4100 00000000 01 4200", false},
		{"a queried name at 8", &wire.FileGetEaInformation{}, "08000000 02 414100 00000000 01 4200", true},
		{"a principal at 10", &wire.FileGetQuotaInformation{}, "0a000000 02000000 0102 00000000 02000000 0304", false},
		{"a principal at 12", &wire.FileGetQuotaInformation{}, "0c000000 02000000 0102 0000 00000000 02000000 0304", true},
		{"a stream at 28", &wire.FileStreamInformation{}, "1c000000 04000000 0000000000000000 0000000000000000 3a003a00 00000000 02000000 0000000000000000 0000000000000000 3a00", false},
		{"a directory entry at 20", &wire.FileNamesInformation{}, "14000000 00000000 08000000 6100610061006100 00000000 00000000 02000000 6200", false},
		{"a directory entry at 16", &wire.FileNamesInformation{}, "10000000 00000000 04000000 61006100 00000000 00000000 02000000 6200", true},
	} {
		if n, err := c.into.DecodeWire(unhex(c.b), 0x311); (err == nil) != c.ok {
			t.Errorf("%s: %d bytes read (%v), want it accepted: %v", c.name, n, err, c.ok)
		}
	}
}

// Bytes past a structure's last field are ignored: the padding a client ends
// an extended attribute list with, and what takes a FileRenameInformation to
// 24 bytes (MS-FSCC 2.4.16, 2.4.42.2).
func TestInfoPaddingIsIgnored(t *testing.T) {
	for _, c := range append(infoLayouts(), infoCaptures(t)...) {
		switch c.want.(type) {
		case *wire.FileFullEaInformation, *wire.FileGetEaInformation, *wire.FileRenameInformation, *wire.FileLinkInformation,
			*wire.QueryQuotaInfo, *wire.FileGetQuotaInformation:
		default:
			continue
		}
		got := fresh(c.want)
		if _, err := got.DecodeWire(append(bytes.Clone(c.b), make([]byte, extAPadding)...), 0x311); err != nil || !reflect.DeepEqual(got, c.want) {
			t.Errorf("%T of %s, padded: %v\n  %+v\nwant\n  %+v", got, c.from, err, got, c.want)
		}
	}
}

// What a length cannot count, or a list past its bound, is refused on encode.
func TestInfoEncodeRefusals(t *testing.T) {
	big := wire.FullEa{Name: []byte("A"), Value: make([]byte, eaValMax)}
	past := make([]wire.FullEa, listMax/eaValMax+1)
	for i := range past {
		past[i] = big
	}
	for _, c := range []struct {
		name string
		from codec
	}{
		{"an attribute's name past 255 bytes", &wire.FileFullEaInformation{EAs: []wire.FullEa{{Name: make([]byte, eaNameMax+1)}}}},
		{"an attribute's value past 65535 bytes", &wire.FileFullEaInformation{EAs: []wire.FullEa{{Value: make([]byte, eaValMax+1)}}}},
		{"a list past 8 MiB", &wire.FileFullEaInformation{EAs: past}},
		{"an entry's name past 255 code units", &wire.FileNamesInformation{Entries: []wire.NamesEntry{{FileName: strings.Repeat("a", 256)}}}},
	} {
		var out resources.Buf
		if err := c.from.EncodeWire(0x311, &out); err == nil {
			t.Errorf("%s encodes to %d bytes", c.name, len(out.B))
		}
	}
}

// A list of steps too short to be entries claims no memory for them: an 8 MiB
// request of 4-byte steps would make a slice of 2 Mi entries before the first
// one's decode refused it.
func TestInfoShortStepsClaimNoMemory(t *testing.T) {
	if prof.RaceEnabled {
		t.Skip("the allocation count says nothing under the detector")
	}
	b := bytes.Repeat([]byte{4, 0, 0, 0}, 1<<10)
	for _, c := range []codec{&wire.FileFullEaInformation{}, &wire.FileGetEaInformation{}, &wire.FileGetQuotaInformation{}} {
		if n := allocated(func() { _, _ = c.DecodeWire(b, 0x311) }); n > uint64(len(b)) {
			t.Errorf("%T: refusing %d bytes of steps allocates %d", c, len(b), n)
		}
	}
}

// QUERY_INFO allocates nothing for its information: every class encodes into a
// warm buffer, lists and names included, and a class of fixed fields decodes,
// at 0 allocations (RFC 20 section 6.10). The names a FileFullEaInformation
// query asks for take the one slice that holds them, and so do the principals a
// query for quotas does.
func TestInfoAllocations(t *testing.T) {
	if prof.RaceEnabled {
		t.Skip("the allocation count says nothing under the detector")
	}
	out := resources.Buf{B: make([]byte, 0, 4<<10)}
	for _, c := range infoLayouts() {
		if n := testing.AllocsPerRun(100, func() {
			out.B = out.B[:0]
			_ = c.want.EncodeWire(0x311, &out)
		}); n != 0 {
			t.Errorf("%T: its encode allocates %v times, want 0", c.want, n)
		}
		want := 0.0
		switch typ := reflect.TypeOf(c.want).Elem(); {
		case typ == reflect.TypeFor[wire.FileGetEaInformation](), typ == reflect.TypeFor[wire.FileGetQuotaInformation]():
			want = 1
		case typ.NumField() == 1 && typ.Field(0).Type.Kind() == reflect.Slice || typ.Field(typ.NumField()-1).Type.Kind() == reflect.String:
			continue // a name decoded to a string, which only a client reads or a set takes
		}
		into := fresh(c.want)
		if n := testing.AllocsPerRun(100, func() { _, _ = into.DecodeWire(c.b, 0x311) }); n != want {
			t.Errorf("%T: its decode allocates %v times, want %v", c.want, n, want)
		}
	}
}
