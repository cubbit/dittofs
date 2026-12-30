package smb

import (
	"context"
	"testing"
)

// RecallAny asks nothing of an SMB client and answers nil, whatever it is
// asked to keep, so the service never waits on SMB to return grants.
func TestRecallAnyIsNil(t *testing.T) {
	for _, keep := range []int{0, 1, 1 << 20} {
		if err := (callbacks{}).RecallAny(context.Background(), keep); err != nil {
			t.Errorf("RecallAny(keep %d) = %v, want nil", keep, err)
		}
	}
}
