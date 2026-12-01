package nfsclient_test

import (
	"bytes"
	"encoding/binary"
	"net/netip"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfsclient"
)

// A GETPORT written by hand from RFC 1833 for NLM version 4 over TCP is
// answered with the port of the Host's NLM service, and kept with the address
// it came from. A Host naming another port, or keeping no source, would let
// every callback test pass on the wrong service or address.
func TestHostAnswersGETPORTWithItsNLMPort(t *testing.T) {
	adaptertest.CheckLeaks(t, nil)
	h, err := nfsclient.NewHost(netip.MustParseAddr("127.0.0.2"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.Close() })
	from := netip.MustParseAddr("127.0.0.3")
	c, err := nfsclient.DialFrom(t.Context(), from, netip.AddrPortFrom(h.Addr, h.Port(nfsclient.ServicePortmap)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })

	call := unhex(t, `00000009 00000000 00000002 000186a0 00000002 00000003
		00000000 00000000 00000000 00000000
		000186b5 00000004 00000006 00000000`)
	if err := c.Send(call); err != nil {
		t.Fatal(err)
	}
	rec, err := c.Read(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	want := binary.BigEndian.AppendUint32(unhex(t, "00000009 00000001 00000000 00000000 00000000 00000000"), uint32(h.Port(nfsclient.ServiceNLM)))
	if !bytes.Equal(rec, want) {
		t.Errorf("GETPORT for NLM v4 over TCP answered %x, want %x, the NLM port %d", rec, want, h.Port(nfsclient.ServiceNLM))
	}
	got := h.Calls()
	if len(got) != 1 || got[0].From.Addr() != from || got[0].Service != nfsclient.ServicePortmap || got[0].Proc != 3 {
		t.Errorf("the Host kept %+v, want one GETPORT to its port mapper from %v", got, from)
	}
}
