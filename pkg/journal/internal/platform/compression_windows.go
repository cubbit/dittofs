package platform

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// probeCompression reads the NTFS attributes of dir and of each regular file
// in it, for checkCompression. dir's attributes are its target's when dir is
// a junction or a symbolic link, since os.Stat follows both. A failed read
// is returned as an error naming the path, never as a refusal.
//
// ponytail: both reads go through package os, outside the calls table, so no
// recorded table can fail or tear the stat or the listing; a test reaches a
// failure only through a real path that cannot be read. Move them into the
// table when a test must fail the listing partway.
func probeCompression(dir string) (uint32, []attrFile, error) {
	info, err := os.Stat(dir)
	if err != nil {
		return 0, nil, err
	}

	dirAttrs, err := attributesOf(dir, info)
	if err != nil {
		return 0, nil, err
	}

	// The listing carries each entry's attributes as the directory holds
	// them, so no file is opened: a file the journal is unlinking, delete
	// pending or gone, is read from the same listing as every other.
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

		info, err := e.Info()
		if err != nil {
			return 0, nil, err
		}

		attrs, err := attributesOf(path, info)
		if err != nil {
			return 0, nil, err
		}

		files = append(files, attrFile{path: path, attrs: attrs})
	}

	return dirAttrs, files, nil
}

// attributesOf returns the Windows file attributes info carries for path.
func attributesOf(path string, info os.FileInfo) (uint32, error) {
	data, ok := info.Sys().(*syscall.Win32FileAttributeData)
	if !ok {
		return 0, fmt.Errorf("journal: %s: no Windows file attributes in %T", path, info.Sys())
	}

	return data.FileAttributes, nil
}
