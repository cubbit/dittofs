package platformtest

import (
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

// compressionFormatDefault is COMPRESSION_FORMAT_DEFAULT, the format
// FSCTL_SET_COMPRESSION's input names to turn compression on (winnt.h).
const compressionFormatDefault uint16 = 1

// fsNameLen is the buffer GetVolumeInformation's file system name is read
// into: MAX_PATH+1, the size its doc gives for the name buffers.
const fsNameLen = windows.MAX_PATH + 1

// Compress sets NTFS compression on path, a directory when dir is set, as
// an operator's compact /c does. A volume that cannot compress fails t,
// naming the volume's file system, so a run on ReFS or a Dev Drive reads as
// the host's, not as a refusal that regressed.
func Compress(t testing.TB, path string, dir bool) {
	t.Helper()

	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}

	var flags uint32
	if dir {
		flags = windows.FILE_FLAG_BACKUP_SEMANTICS
	}

	h, err := windows.CreateFile(
		p,
		windows.GENERIC_READ|windows.GENERIC_WRITE,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil,
		windows.OPEN_EXISTING,
		flags,
		0,
	)
	if err != nil {
		t.Fatalf("CreateFile of %s: %v", path, err)
	}
	defer func() { _ = windows.CloseHandle(h) }()

	format := compressionFormatDefault
	var returned uint32

	if err := windows.DeviceIoControl(
		h,
		windows.FSCTL_SET_COMPRESSION,
		(*byte)(unsafe.Pointer(&format)),
		uint32(unsafe.Sizeof(format)),
		nil,
		0,
		&returned,
		nil,
	); err != nil {
		t.Fatalf("FSCTL_SET_COMPRESSION on %s, a volume of file system %q: %v; the test needs NTFS", path, fileSystem(p), err)
	}
}

// fileSystem returns the name of the file system path's volume, or the
// error that kept it unread.
func fileSystem(path *uint16) string {
	var root [windows.MAX_PATH + 1]uint16
	if err := windows.GetVolumePathName(path, &root[0], uint32(len(root))); err != nil {
		return "unknown: " + err.Error()
	}

	var name [fsNameLen]uint16
	if err := windows.GetVolumeInformation(&root[0], nil, 0, nil, nil, nil, &name[0], fsNameLen); err != nil {
		return "unknown: " + err.Error()
	}

	return windows.UTF16ToString(name[:])
}
