package kv_test

import (
	"testing"

	merrs "github.com/cubbit/dittofs/pkg/metadata/errors"
	"github.com/cubbit/dittofs/pkg/metadata/kv"
)

// The engine tells a conflict and a closed store apart by the metadata
// contract's errors, so kv's must be those very values.
func TestErrorsAreTheContracts(t *testing.T) {
	for _, c := range []struct {
		name      string
		got, want error
	}{
		{"kv.ErrConflict", kv.ErrConflict, merrs.ErrTxnConflict},
		{"kv.ErrClosed", kv.ErrClosed, merrs.ErrClosed},
	} {
		if c.got != c.want {
			t.Errorf("%s = %q, want the contract's %q itself", c.name, c.got, c.want)
		}
	}
}
