package wire

import (
	"errors"
	"net/netip"
)

// ErrNLMNameTooLong refuses a caller_name past 1,008 bytes, which with the
// 16-byte address would pass the 1,024 bytes a client's Name may hold.
var ErrNLMNameTooLong = errors.New("nfs/wire: an NLM caller_name past 1,008 bytes")

// errNLMNoAddress refuses a request with no source address: every call
// arrives from one, so this is a caller's bug, answered at the fault.
var errNLMNoAddress = errors.New("nfs/wire: an NLM host with no source address")

// ipv4Len and ipv6Len are an address's bytes in each form: net's IPv4len and
// IPv6len, which a wire package, importing no net, spells again.
const (
	ipv4Len = 4
	ipv6Len = 16
)

// MaxClientName is the most bytes a client's or a lock owner's Name holds
// (RFC 14).
const MaxClientName = 1024

// maxNLMCaller is the longest caller_name NLMHostName takes: a client's Name
// is at most MaxClientName bytes, the address's 16-byte IPv6 form among them.
const maxNLMCaller = MaxClientName - ipv6Len

// NLMHostName is an NLM host's client Name: the 16 bytes of src in its IPv6
// form, an IPv4 address mapped, then caller as sent (RFC 21 sections 6.1 and
// 11.4). An IPv4 address and its mapped form name one host. The record is
// durable and indexed by its Name, so changing this layout once records exist
// strands every host's record until its next reboot.
//
// decision: binding a host to its source address stops one host from
// releasing another's locks by naming it, which is all NLM's design allows.
// It does not stop a sender that forges the source address on the same
// network; NLM has no other identity to check, and every NLM server shares
// that ceiling. A host whose address changes, a DHCP renewal, is a new
// client, and its old locks stay until revoked, as after any NLM host loss
// (RFC 14 section 4.5). Withdraw only for a deployment whose NLM hosts
// authenticate, which NLM cannot express.
func NLMHostName(caller []byte, src netip.Addr) ([]byte, error) {
	if !src.IsValid() {
		return nil, errNLMNoAddress
	}
	if len(caller) > maxNLMCaller {
		return nil, ErrNLMNameTooLong
	}
	a := src.As16()
	return append(a[:], caller...), nil
}
