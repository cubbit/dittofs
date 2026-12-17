package storage_test

import (
	"syscall"
	"testing"

	"github.com/cubbit/dittofs/pkg/journal/internal/platform"
	"github.com/cubbit/dittofs/pkg/journal/internal/storage"
)

// errorInvalidParameter is Windows' ERROR_INVALID_PARAMETER.
const errorInvalidParameter = 87

// The operating system's storage is implemented on Windows, so the contract
// runs on it here, on NTFS.
func init() {
	errInvalid = syscall.Errno(errorInvalidParameter)
	targets = append(targets, target{
		name: "platform.OS",
		open: func(t *testing.T, dir string) storage.FS {
			return platform.NewOS(dir)
		},
	})
}
