package protocol

import (
	"errors"
	"testing"

	"github.com/cubbit/dittofs/pkg/vfs"
)

// A CHANGE_NOTIFY that reaches its open once that has begun to close is refused before it
// sets a watch, as one that waited for the close to be done is. Catches a watch that
// nothing ends, and a request that nothing answers.
func TestAClosedOpenTakesNoChangeNotify(t *testing.T) {
	var o OpenWatch
	o.Ended()
	if err := o.Ask(t.Context(), nil, NotifyRequest{}); !errors.Is(err, &vfs.StateError{Kind: vfs.StateBadState}) {
		t.Errorf("a CHANGE_NOTIFY of a closed open is answered %v, want a bad state", err)
	}
}
