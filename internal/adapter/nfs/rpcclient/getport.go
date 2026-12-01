package rpcclient

import (
	"context"
	"encoding/binary"
	"fmt"
	"net/netip"
	"time"
)

// The port mapper's program, version 2 and its GETPORT procedure, and the
// protocol numbers a mapping names (RFC 1833 section 3).
const (
	progPortmap uint32 = 100000
	versPortmap uint32 = 2
	procGetport uint32 = 3
	portmapPort uint16 = 111
	protoTCP    uint32 = 6
	protoUDP    uint32 = 17
)

// getport asks host's port mapper, over TCP from from, for the port prog at
// vers listens on over proto (RFC 1833 section 3.2), the dial and the reply
// each bounded by bound under ctx. A port of 0, the program not registered
// over proto, is ErrUnreachable.
//
// decision: a host whose NLM is registered over UDP only answers port 0 and is
// unreachable, its grant failing as a silence does, since every call this
// client makes to a host is over TCP; overturned if a supported client
// registers NLM over UDP only.
func getport(ctx context.Context, dial DialFunc, bound time.Duration, xid uint32, from, host netip.Addr, prog, vers, proto uint32) (uint16, error) {
	nc, err := dialBounded(ctx, dial, bound, "tcp", from, netip.AddrPortFrom(host, portmapPort))
	if err != nil {
		return 0, err
	}
	defer func() { _ = nc.Close() }()

	var args [16]byte
	binary.BigEndian.PutUint32(args[0:], prog)
	binary.BigEndian.PutUint32(args[4:], vers)
	binary.BigEndian.PutUint32(args[8:], proto)
	res, err := exchange(ctx, nc, bound, xid, progPortmap, versPortmap, procGetport, args[:])
	if err != nil {
		return 0, err
	}
	if len(res) != 4 {
		return 0, fmt.Errorf("rpcclient: %w: GETPORT answered %d bytes, not a port", ErrUnreachable, len(res))
	}
	port := binary.BigEndian.Uint32(res)
	if port == 0 || port > 0xffff {
		return 0, fmt.Errorf("rpcclient: %w: program %d version %d not registered over protocol %d at %s (port %d)", ErrUnreachable, prog, vers, proto, host, port)
	}
	return uint16(port), nil
}
