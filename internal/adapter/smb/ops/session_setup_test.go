package ops

import (
	"context"
	"crypto/rand"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/gss"
	"github.com/cubbit/dittofs/internal/adapter/gss/gsstest"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest/memory"
)

// longNames is a service of a joined server whose every name is as long as one
// can be.
type longNames struct{ vfs.Service }

func (longNames) ServerNames(context.Context) (vfs.ServerNames, error) {
	const netBIOS, dns = 15, 255 // what each kind of name takes at most
	short, long := strings.Repeat("N", netBIOS), strings.Repeat("n", dns)
	return vfs.ServerNames{Computer: short, Domain: short, DNSComputer: long, DNSDomain: long, Joined: true}, nil
}

// The room a SESSION_SETUP's reply is given holds the CHALLENGE of a server with
// the longest names. Catches a reply that outgrows what its budget was charged.
func TestASessionSetupsBoundHoldsItsLargestReply(t *testing.T) {
	tok, _, err := gsstest.SPNEGO(gsstest.Offer{OID: gsstest.OIDNTLM, Mechanism: gsstest.NTLM("admin", "secret", "")}).Step(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	step := vfs.SignInStep{Service: vfs.ServiceCIFS, Transport: vfs.TransportSMB}
	challenge, _, err := gss.SPNEGO(longNames{memory.WithPassword(t, "secret")}, step, rand.Reader).Step(t.Context(), tok)
	if err != nil {
		t.Fatal(err)
	}
	var out resources.Buf
	res := sessionSetupResponse{SecurityBuffer: challenge}
	if err := res.EncodeWire(0x0311, &out); err != nil {
		t.Fatal(err)
	}
	if n, ok := sessionSetupBound(&core.Request{}, &sessionSetupRequest{}, 0); !ok || n < len(out.B) {
		t.Errorf("a SESSION_SETUP's reply is given %d bytes, %v; one with the longest names takes %d", n, ok, len(out.B))
	}
}
