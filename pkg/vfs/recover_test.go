package vfs_test

import (
	"testing"

	"github.com/cubbit/dittofs/pkg/vfs"
)

// A status-only client is told its loss of state by a status: RecoverStatus
// is the kind that reads "status", not the refusal or another kind.
func TestRecoverStatusIsTheStatusKind(t *testing.T) {
	if got := vfs.RecoverStatus.String(); got != "status" {
		t.Errorf("vfs.RecoverStatus is %q, want %q", got, "status")
	}
}
