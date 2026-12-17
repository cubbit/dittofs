//go:build !windows

package kit

import (
	"os"
	"syscall"
)

// errInvalid is the error a range no file can hold fails with, EINVAL as the
// platform's Allocate returns it.
const errInvalid = syscall.EINVAL

// openFile opens path for the seam. Outside Windows an open file can be
// renamed and removed as it is, so os.OpenFile is all it needs.
func openFile(path string, flag int, perm os.FileMode) (*os.File, error) {
	return os.OpenFile(path, flag, perm)
}
