package platform

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"unsafe"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/journal/internal/core"

	"golang.org/x/sys/windows"
)

// compressionFormatDefault is COMPRESSION_FORMAT_DEFAULT, the format
// FSCTL_SET_COMPRESSION's input names to turn compression on (winnt.h).
const compressionFormatDefault uint16 = 1

// compress sets NTFS compression on path, a directory when dir is set, the
// way an operator's compact /c does. A volume that cannot compress, one not
// on NTFS, fails the test: no test in this package may skip.
func compress(t *testing.T, path string, dir bool) {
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

	err = windows.DeviceIoControl(
		h,
		windows.FSCTL_SET_COMPRESSION,
		(*byte)(unsafe.Pointer(&format)),
		uint32(unsafe.Sizeof(format)),
		nil,
		0,
		&returned,
		nil,
	)
	if err != nil {
		t.Fatalf("FSCTL_SET_COMPRESSION on %s: %v", path, err)
	}
}

// attributesRecorder returns the real table with GetFileAttributes logging
// the path of each call and passing it to Windows, and the log.
func attributesRecorder() (calls, func() []string) {
	var (
		mu  sync.Mutex
		log []string
	)

	c := realTable
	c.getFileAttributes = func(name *uint16) (uint32, error) {
		mu.Lock()
		log = append(log, windows.UTF16PtrToString(name))
		mu.Unlock()

		return windows.GetFileAttributes(name)
	}

	return c, func() []string {
		mu.Lock()
		defer mu.Unlock()

		return slices.Clone(log)
	}
}

// TestCheckDirRefusesNTFSCompression sets real NTFS compression on a
// journal directory, then on one segment of an uncompressed directory, and
// asserts the check Init and open run refuses each with
// ErrUnsuitableStorage naming the compressed path, through a table that
// passes every call to Windows and logs the paths whose attributes it read.
// The journal never clears the attribute, so each case also asserts it is
// still set after the check.
func TestCheckDirRefusesNTFSCompression(t *testing.T) {
	prof.Watch(t, prof.Options{})

	if fileAttributeCompressed != windows.FILE_ATTRIBUTE_COMPRESSED {
		t.Fatalf("fileAttributeCompressed = %#x, want windows.FILE_ATTRIBUTE_COMPRESSED %#x", fileAttributeCompressed, windows.FILE_ATTRIBUTE_COMPRESSED)
	}

	compressedDir := t.TempDir()
	compress(t, compressedDir, true)

	plainDir := t.TempDir()
	seg := filepath.Join(plainDir, "00000000000000000001.seg")
	if err := os.WriteFile(seg, make([]byte, 4096), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(plainDir, "format"), []byte("format"), 0o600); err != nil {
		t.Fatal(err)
	}
	compress(t, seg, false)

	for _, tc := range []struct {
		name, dir, want string
	}{
		{"compressed directory", compressedDir, compressedDir},
		{"compressed segment", plainDir, seg},
	} {
		t.Run(tc.name, func(t *testing.T) {
			table, logged := attributesRecorder()

			for _, check := range []struct {
				name string
				run  func() error
			}{
				{"checkDirVolume", func() error { return checkDirVolume(table, tc.dir) }},
				{"CheckDir", func() error { return CheckDir(tc.dir, nil) }},
			} {
				err := check.run()

				wantRefusal(t, err, ruleCompression, tc.dir, "", "", tc.want)

				if !errors.Is(err, core.ErrUnsuitableStorage) {
					t.Fatalf("%s of %s: got %v, want it matching core.ErrUnsuitableStorage", check.name, tc.dir, err)
				}
				if !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "NTFS compression") {
					t.Errorf("%s of %s: got %q, want the message naming %s and NTFS compression", check.name, tc.dir, err, tc.want)
				}
			}

			if got := logged(); !slices.Contains(got, tc.want) {
				t.Errorf("GetFileAttributes was called on %q, want it called on %s", got, tc.want)
			}

			p, err := windows.UTF16PtrFromString(tc.want)
			if err != nil {
				t.Fatal(err)
			}
			attrs, err := windows.GetFileAttributes(p)
			if err != nil {
				t.Fatalf("GetFileAttributes of %s: %v", tc.want, err)
			}
			if attrs&windows.FILE_ATTRIBUTE_COMPRESSED == 0 {
				t.Errorf("attributes of %s after the check: got %#x, want FILE_ATTRIBUTE_COMPRESSED still set", tc.want, attrs)
			}
		})
	}
}
