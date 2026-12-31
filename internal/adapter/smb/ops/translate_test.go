package ops

import (
	"encoding/binary"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
	"github.com/cubbit/dittofs/internal/adapter/translate"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest/memory"
)

// statusBadImpersonation is STATUS_BAD_IMPERSONATION_LEVEL, written from
// MS-ERREF 2.3, not from wire.
const statusBadImpersonation core.Status = 0xC00000A5

// translate reads the bits of CreateOptions by values of its own: each of
// wire's asks what its name says. FileWriteThrough and FileNoEaKnowledge
// change nothing here, so they are held to MS-SMB2 2.2.13's values too, or a
// wrong one would pass for a hint.
func TestCreateOptionsAreWires(t *testing.T) {
	regular := vfs.OpenRequest{Create: vfs.CreateArgs{Kind: vfs.CreateRegular}, Access: vfs.ReadData, Disposition: vfs.OpenExisting, RefuseSymlink: true}
	dir, only, link, deleted, backup := regular, regular, regular, regular, regular
	dir.Create.Kind, dir.DirectoryOnly, only.NonDirectory, link.RefuseSymlink = vfs.CreateDir, true, true, false
	deleted.DeleteOnClose, backup.Backup = true, true
	for _, c := range []struct {
		name    string
		options uint32
		want    vfs.OpenRequest
		status  core.Status
	}{
		{"FileDirectoryFile", wire.FileDirectoryFile, dir, 0},
		{"FileNonDirectoryFile", wire.FileNonDirectoryFile, only, 0},
		{"FileOpenReparsePoint", wire.FileOpenReparsePoint, link, 0},
		{"FileDeleteOnClose", wire.FileDeleteOnClose, deleted, 0},
		{"FileOpenForBackupIntent", wire.FileOpenForBackupIntent, backup, 0},
		{"FileWriteThrough", wire.FileWriteThrough, regular, 0},
		{"FileSequentialOnly", wire.FileSequentialOnly, regular, 0},
		{"FileNoEaKnowledge", wire.FileNoEaKnowledge, regular, 0},
		{"FileOpenByFileID", wire.FileOpenByFileID, vfs.OpenRequest{}, statusNotSupported},
		{"FileCreateTreeConnection", wire.FileCreateTreeConnection, vfs.OpenRequest{}, statusNotSupported},
		{"FileReserveOpfilter", wire.FileReserveOpfilter, vfs.OpenRequest{}, statusNotSupported},
	} {
		var got vfs.OpenRequest
		if s := statusOf(translate.CreateOptions(1, vfs.OpenExisting, c.options, &got)); s != c.status || !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s asks %+v, status %#x; want %+v, %#x", c.name, got, uint32(s), c.want, uint32(c.status))
		}
	}
	for _, c := range []struct {
		name      string
		got, want uint32
	}{
		{"FileWriteThrough", wire.FileWriteThrough, 0x00000002},
		{"FileSequentialOnly", wire.FileSequentialOnly, 0x00000004},
		{"FileNoEaKnowledge", wire.FileNoEaKnowledge, 0x00000200},
		{"FileCreateTreeConnection", wire.FileCreateTreeConnection, 0x00000080},
		{"FileOpenByFileID", wire.FileOpenByFileID, 0x00002000},
		{"FileReserveOpfilter", wire.FileReserveOpfilter, 0x00100000},
	} {
		if c.got != c.want {
			t.Errorf("%s is %#x, want %#x", c.name, c.got, c.want)
		}
	}
}

// Each value of a CREATE's fields that is refused is refused with its status.
func TestUnmappedCreateFieldsStatus(t *testing.T) {
	share := func(v uint32) error { _, err := translate.DenyMode(v); return err }
	disposition := func(v uint32) error { _, err := translate.Disposition(v); return err }
	const unbuffered = 0x00000008 // FILE_NO_INTERMEDIATE_BUFFERING
	access := func(v uint32) error {
		return translate.CreateOptions(v, vfs.OpenExisting, unbuffered, new(vfs.OpenRequest))
	}
	options := func(v uint32) error {
		return translate.CreateOptions(1, vfs.OpenExisting, v, new(vfs.OpenRequest))
	}
	for _, c := range []struct {
		field string
		judge func(uint32) error
		value uint32
		want  core.Status
	}{
		{"ShareAccess", share, 7, 0},
		{"ShareAccess", share, 8, statusInvalidParameter},
		{"CreateDisposition", disposition, 5, 0},
		{"CreateDisposition", disposition, 6, statusInvalidParameter},
		{"CreateOptions", options, 0x00800000, 0},
		{"CreateOptions", options, 0x01000000, statusInvalidParameter},
		{"CreateOptions", options, 0x80000000, statusInvalidParameter},
		{"CreateOptions", options, 0x00000080, statusNotSupported},
		{"CreateOptions", options, 0x00000041, statusInvalidParameter},
		{"DesiredAccess, unbuffered,", access, 5, 0},
		{"DesiredAccess, unbuffered,", access, 4, statusAccessDenied},
		{"DesiredAccess", access, 0, statusAccessDenied},
		{"ImpersonationLevel", translate.Impersonation, 3, 0},
		{"ImpersonationLevel", translate.Impersonation, 4, statusBadImpersonation},
	} {
		if got := statusOf(c.judge(c.value)); got != c.want {
			t.Errorf("%s %#x is answered %#x, want %#x", c.field, c.value, uint32(got), uint32(c.want))
		}
	}
}

// The generic mapping from the bytes of DesiredAccess, through what the
// service is asked, to the bytes FileAccessInformation answers with the
// rights it granted, against testdata/generic-rights.golden, so a change to
// the mapping shows in review as a change to that file. The opens are an
// administrator's with backup intent, to whom the service grants every right of
// a file with an execute bit, so the grant is what was asked.
func TestGenericRightsGolden(t *testing.T) {
	const golden = "testdata/generic-rights.golden"
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatal(err)
	}
	s := memory.New(t)
	c := smbCall(t, s)
	made, err := s.Create(t.Context(), s.Admin(), s.Store.Root, []byte("f"), vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: vfs.Attrs{}.WithMode(0o700)})
	if err != nil {
		t.Fatal(err)
	}
	var got strings.Builder
	for line := range strings.Lines(string(want)) {
		if strings.HasPrefix(line, "#") {
			got.WriteString(line)
			continue
		}
		sent, name, _ := strings.Cut(strings.TrimSuffix(line, "\n"), " ")
		_, name, _ = strings.Cut(name, "  ")
		desired := binary.LittleEndian.Uint32(unhex(sent))
		req := vfs.OpenRequest{H: made.Handle}
		if err := translate.CreateOptions(desired, vfs.OpenExisting, wire.FileOpenForBackupIntent, &req); err != nil {
			t.Fatal(err)
		}
		r, err := s.Open(t.Context(), c, req)
		if err != nil {
			t.Fatalf("an open asking %s, %#x: %v", name, req.Access, err)
		}
		var reply resources.Buf
		if err := (&wire.FileAccessInformation{AccessFlags: uint32(r.Granted)}).EncodeWire(0, &reply); err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&got, "%s 0x%08x %x  %s\n", sent, uint32(req.Access), reply.B, name)
	}
	if got.String() != string(want) {
		t.Errorf("the generic mapping is\n%s\nwant %s\n%s", got.String(), golden, want)
	}
}
