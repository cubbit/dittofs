package ops

import (
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/gss"
	"github.com/cubbit/dittofs/pkg/resources"
)

// The room a SESSION_SETUP's reply is given holds the longest token a mechanism
// answers. Catches a reply that outgrows what its budget was charged.
func TestASessionSetupsBoundHoldsItsLargestReply(t *testing.T) {
	var out resources.Buf
	res := sessionSetupResponse{SecurityBuffer: make([]byte, gss.MaxReply)}
	if err := res.EncodeWire(0x0311, &out); err != nil {
		t.Fatal(err)
	}
	if n, ok := sessionSetupBound(&core.Request{}, &sessionSetupRequest{}, 0); !ok || n < len(out.B) {
		t.Errorf("a SESSION_SETUP's reply is given %d bytes, %v; one with the longest token takes %d", n, ok, len(out.B))
	}
}
