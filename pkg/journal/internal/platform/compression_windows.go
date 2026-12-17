package platform

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"
)

// probeCompression reads, through the table c, the attributes of dir and of
// each regular file in it, for checkCompression. A failed call is returned
// as an error naming the call and the path, never as a refusal.
func probeCompression(c calls, dir string) (uint32, []attrFile, error) {
	dirAttrs, err := fileAttributes(c, dir)
	if err != nil {
		return 0, nil, err
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0, nil, err
	}

	var files []attrFile

	for _, e := range entries {
		if !e.Type().IsRegular() {
			continue
		}

		path := filepath.Join(dir, e.Name())

		attrs, err := fileAttributes(c, path)
		if errors.Is(err, fs.ErrNotExist) {
			// decision: a file the listing saw that is gone when its
			// attributes are read is skipped, as the Linux probe skips it:
			// the journal unlinks segments as it rotates them, and a file
			// that is gone holds no attribute.
			continue
		}
		if err != nil {
			return 0, nil, err
		}

		files = append(files, attrFile{path: path, attrs: attrs})
	}

	return dirAttrs, files, nil
}

// fileAttributes returns GetFileAttributes' answer for path.
func fileAttributes(c calls, path string) (uint32, error) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, &fs.PathError{Op: "GetFileAttributes", Path: path, Err: err}
	}

	attrs, err := c.getFileAttributes(p)
	if err != nil {
		return 0, &fs.PathError{Op: "GetFileAttributes", Path: path, Err: err}
	}

	return attrs, nil
}
