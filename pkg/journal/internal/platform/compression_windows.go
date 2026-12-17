package platform

import (
	"errors"
	"io/fs"
	"path/filepath"

	"golang.org/x/sys/windows"
)

// probeCompression reads, through the table c, the NTFS attributes of dir and
// of each regular file in it, for checkCompression. dir's attributes are its
// target's when dir is a junction or a symbolic link, since CreateFile
// follows both. A failed call is returned as an error naming the call and the
// path, never as a refusal.
func probeCompression(c calls, dir string) (uint32, []attrFile, error) {
	dirAttrs, err := dirAttributes(c, dir)
	if err != nil {
		return 0, nil, err
	}

	// The listing carries each entry's attributes as the directory holds
	// them, so no file is opened: a file the journal is unlinking, delete
	// pending or gone, is read from the same listing as every other.
	pattern := filepath.Join(dir, "*")

	patternPtr, err := windows.UTF16PtrFromString(pattern)
	if err != nil {
		return 0, nil, &fs.PathError{Op: "FindFirstFile", Path: pattern, Err: err}
	}

	var data windows.Win32finddata

	h, err := c.findFirstFile(patternPtr, &data)
	if err != nil {
		return 0, nil, &fs.PathError{Op: "FindFirstFile", Path: pattern, Err: err}
	}

	var (
		files   []attrFile
		listErr error
	)

	for {
		// A directory, ".", ".." and a reparse point are not regular files,
		// as os.DirEntry's IsRegular reads them.
		if data.FileAttributes&(windows.FILE_ATTRIBUTE_DIRECTORY|windows.FILE_ATTRIBUTE_REPARSE_POINT) == 0 {
			files = append(files, attrFile{
				path:  filepath.Join(dir, windows.UTF16ToString(data.FileName[:])),
				attrs: data.FileAttributes,
			})
		}

		if err := c.findNextFile(h, &data); err != nil {
			if !errors.Is(err, windows.ERROR_NO_MORE_FILES) {
				listErr = &fs.PathError{Op: "FindNextFile", Path: pattern, Err: err}
			}

			break
		}
	}

	if err := c.findClose(h); err != nil {
		listErr = errors.Join(listErr, &fs.PathError{Op: "FindClose", Path: pattern, Err: err})
	}

	if listErr != nil {
		return 0, nil, listErr
	}

	return dirAttrs, files, nil
}

// dirAttributes returns the attributes of dir, opened as a directory so a
// junction or a symbolic link is followed to its target.
func dirAttributes(c calls, dir string) (uint32, error) {
	dirPtr, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return 0, &fs.PathError{Op: "CreateFile", Path: dir, Err: err}
	}

	h, err := c.createFile(
		dirPtr,
		windows.GENERIC_READ,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS,
		0,
	)
	if err != nil {
		return 0, &fs.PathError{Op: "CreateFile", Path: dir, Err: err}
	}

	var info windows.ByHandleFileInformation

	infoErr := c.getFileInformationByHandle(h, &info)
	if infoErr != nil {
		infoErr = &fs.PathError{Op: "GetFileInformationByHandle", Path: dir, Err: infoErr}
	}

	if err := c.closeHandle(h); err != nil {
		infoErr = errors.Join(infoErr, &fs.PathError{Op: "CloseHandle", Path: dir, Err: err})
	}

	if infoErr != nil {
		return 0, infoErr
	}

	return info.FileAttributes, nil
}
