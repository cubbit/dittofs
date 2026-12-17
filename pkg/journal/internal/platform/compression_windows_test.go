package platform

import (
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/platform/platformtest"

	"golang.org/x/sys/windows"
)

// junction makes link a junction to target, as mklink /J does.
func junction(t *testing.T, link, target string) {
	t.Helper()

	if out, err := exec.Command("cmd", "/c", "mklink", "/J", link, target).CombinedOutput(); err != nil {
		t.Fatalf("mklink /J %s %s: %v: %s", link, target, err, out)
	}
}

// TestCheckDirRefusesNTFSCompression sets real NTFS compression on a
// journal directory, on one segment of an uncompressed directory, and on the
// target of a junction named as the directory, and asserts the check Init
// and open run refuses each with ErrUnsuitableStorage naming the compressed
// path. The journal never clears the attribute, so each case also asserts
// it is still set after the check.
func TestCheckDirRefusesNTFSCompression(t *testing.T) {
	prof.Watch(t, prof.Options{})

	if fileAttributeCompressed != windows.FILE_ATTRIBUTE_COMPRESSED {
		t.Fatalf("fileAttributeCompressed = %#x, want windows.FILE_ATTRIBUTE_COMPRESSED %#x", fileAttributeCompressed, windows.FILE_ATTRIBUTE_COMPRESSED)
	}

	compressedDir := t.TempDir()
	platformtest.Compress(t, compressedDir, true)

	plainDir := t.TempDir()
	seg := filepath.Join(plainDir, "00000000000000000001.seg")
	if err := os.WriteFile(seg, make([]byte, 4096), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(plainDir, "format"), []byte("format"), 0o600); err != nil {
		t.Fatal(err)
	}
	platformtest.Compress(t, seg, false)

	// The junction itself carries no compression; only its target does.
	linked := filepath.Join(t.TempDir(), "journal")
	junction(t, linked, compressedDir)

	for _, tc := range []struct {
		name, dir, want, compressed string
	}{
		{"compressed directory", compressedDir, compressedDir, compressedDir},
		{"compressed segment", plainDir, seg, seg},
		{"junction to a compressed directory", linked, linked, compressedDir},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, check := range []struct {
				name string
				run  func() error
			}{
				{"checkDirVolume", func() error { return checkDirVolume(realTable, tc.dir) }},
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

			p, err := windows.UTF16PtrFromString(tc.compressed)
			if err != nil {
				t.Fatal(err)
			}
			attrs, err := windows.GetFileAttributes(p)
			if err != nil {
				t.Fatalf("GetFileAttributes of %s: %v", tc.compressed, err)
			}
			if attrs&windows.FILE_ATTRIBUTE_COMPRESSED == 0 {
				t.Errorf("attributes of %s after the check: got %#x, want FILE_ATTRIBUTE_COMPRESSED still set", tc.compressed, attrs)
			}
		})
	}
}

// TestProbeCompression pins what probeCompression reads: a compressed
// subdirectory of the journal directory is not a file of it and passes, and
// a directory that cannot be read fails the check as an error naming it,
// never as a refusal.
func TestProbeCompression(t *testing.T) {
	prof.Watch(t, prof.Options{})

	dir := t.TempDir()
	sub := filepath.Join(dir, "sub")
	if err := os.Mkdir(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	platformtest.Compress(t, sub, true)

	dirAttrs, files, err := probeCompression(realTable, dir)
	if err != nil {
		t.Fatalf("probeCompression of %s: %v", dir, err)
	}
	if len(files) != 0 {
		t.Errorf("probeCompression of %s: got files %v, want none: a subdirectory is not a file", dir, files)
	}
	if err := checkCompression(dir, dirAttrs, files); err != nil {
		t.Errorf("checkCompression of %s with a compressed subdirectory: got %v, want it accepted", dir, err)
	}

	missing := filepath.Join(dir, "missing")
	err = checkDirVolume(realTable, missing)

	var r *refusal
	if errors.As(err, &r) {
		t.Fatalf("checkDirVolume of %s: got refusal %v, want the stat's failure", missing, err)
	}
	var pe *fs.PathError
	if !errors.As(err, &pe) || pe.Path != missing || !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("checkDirVolume of %s: got %v, want a not-exist PathError naming it", missing, err)
	}
}

// TestProbeCompressionCallFails fails one call of the probe through the
// table, each over a real directory, and asserts the check returns that
// call's failure naming the path it was made on, never a refusal or a pass:
// a directory whose attributes the probe could not read says nothing about
// its compression.
func TestProbeCompressionCallFails(t *testing.T) {
	prof.Watch(t, prof.Options{})

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "format"), []byte("format"), 0o600); err != nil {
		t.Fatal(err)
	}
	pattern := filepath.Join(dir, "*")
	cause := windows.ERROR_IO_DEVICE

	for _, tc := range []struct {
		name     string
		fault    func(c *calls)
		wantOp   string
		wantPath string
	}{
		{
			name: "the directory's information",
			fault: func(c *calls) {
				c.getFileInformationByHandle = func(windows.Handle, *windows.ByHandleFileInformation) error { return cause }
			},
			wantOp:   "GetFileInformationByHandle",
			wantPath: dir,
		},
		{
			name: "the listing's first entry",
			fault: func(c *calls) {
				c.findFirstFile = func(*uint16, *windows.Win32finddata) (windows.Handle, error) {
					return windows.InvalidHandle, cause
				}
			},
			wantOp:   "FindFirstFile",
			wantPath: pattern,
		},
		{
			name: "the listing partway",
			fault: func(c *calls) {
				c.findNextFile = func(windows.Handle, *windows.Win32finddata) error { return cause }
			},
			wantOp:   "FindNextFile",
			wantPath: pattern,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := realTable
			tc.fault(&c)

			wantCallFailure(t, checkDirVolume(c, dir), tc.wantOp, tc.wantPath, cause)
		})
	}
}
