package nfsclient

import (
	"context"
	"fmt"
	"net"
	"net/netip"
)

// maxDatagram is the largest UDP payload, which one read takes whole.
const maxDatagram = 64 << 10

// DialUDP opens a UDP socket from the address from to addr: each call is one
// datagram, with no record mark (RFC 5531 section 11 marks records over TCP
// alone), and each reply the next datagram from addr. A zero from lets the
// system choose.
func DialUDP(ctx context.Context, from netip.Addr, addr netip.AddrPort) (*Client, error) {
	var d net.Dialer
	if from.IsValid() {
		d.LocalAddr = net.UDPAddrFromAddrPort(netip.AddrPortFrom(from, 0))
	}
	nc, err := d.DialContext(ctx, "udp", addr.String())
	if err != nil {
		return nil, fmt.Errorf("nfsclient: dial udp %s: %w", addr, err)
	}
	return &Client{conn: nc, dgram: true}, nil
}

// readDatagram reads the next datagram whole.
func (c *Client) readDatagram() ([]byte, error) {
	b := make([]byte, maxDatagram)
	n, err := c.conn.Read(b)
	if err != nil {
		return nil, err
	}
	return b[:n], nil
}
