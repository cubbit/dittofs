package ops

import (
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/pkg/resources"
)

// The room a SESSION_SETUP's reply is given holds the largest token the server
// makes. Catches a reply that outgrows what its budget was charged.
func TestASessionSetupsBoundHoldsItsLargestReply(t *testing.T) {
	var out resources.Buf
	res := sessionSetupResponse{SecurityBuffer: make([]byte, maxServerToken)}
	if err := res.EncodeWire(0x0311, &out); err != nil {
		t.Fatal(err)
	}
	if n, ok := sessionSetupBound(&core.Request{}, &sessionSetupRequest{}, 0); !ok || n < len(out.B) {
		t.Errorf("a SESSION_SETUP's reply is given %d bytes, %v; its largest takes %d", n, ok, len(out.B))
	}
}
