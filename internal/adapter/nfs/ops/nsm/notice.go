package nsm

import (
	"net/netip"

	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
	"github.com/cubbit/dittofs/internal/adapter/nfs/rpcclient"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/pkg/resources"
)

// Tell owes the NLM host whose record's adapter bytes are adapter an
// SM_NOTIFY carrying state, put in the notice table n, which sends it by UDP
// from the floating address the host's calls arrived on to the host's
// address, and returns at once (RFC 21 section 6.2).
//
// decision: the name the notice carries is the floating address in text
// form, since the name the host's lock manager monitored, the one it mounted
// by, never reaches the server; nfs-utils' statd matches a notice's name by
// resolving it to addresses, so the address matches a hostname that resolves
// to it. Overturned if a client is seen ignoring such a notice, then by a
// server name set per floating address.
func Tell(n *rpcclient.Notices, adapter []byte, state uint32) error {
	rec, err := protocol.ReadNLMRecord(adapter)
	if err != nil {
		return err
	}
	from, ok1 := netip.AddrFromSlice(rec.Server)
	host, ok2 := netip.AddrFromSlice(rec.Host)
	if !ok1 || !ok2 {
		return wire.ErrRecCorrupt
	}
	out := &resources.Buf{}
	if err := (&statChge{MonName: []byte(from.Unmap().String()), State: state}).EncodeWire(wire.VersNSM1, out); err != nil {
		return err
	}
	n.Report(from.Unmap(), host.Unmap(), out.B)
	return nil
}
