package storage_test

import (
	"syscall"
	"testing"

	"github.com/cubbit/dittofs/pkg/journal/internal/platform"
	"github.com/cubbit/dittofs/pkg/journal/internal/storage"
)

// errInvalid is the error the operating system names an invalid argument with.
const errInvalid = syscall.EINVAL

// The operating system's storage is implemented on macOS, so the contract
// runs on it here.
func init() {
	targets = append(targets, target{
		name: "platform.OS",
		open: func(t *testing.T, dir string) storage.FS {
			return platform.NewOS(dir)
		},
	}, target{
		name: "platform.OS unsynced",
		open: func(t *testing.T, dir string) storage.FS {
			return platform.NewUnsyncedOS(dir)
		},
	})
}
