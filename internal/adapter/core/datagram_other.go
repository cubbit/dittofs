//go:build !linux

package core

import (
	"net"
	"net/netip"
)

// pktinfoLen is no room: no destination is read on this platform.
const pktinfoLen = 0

// recvPktinfo asks for nothing on this platform.
//
// ponytail: off Linux, a datagram socket bound to the unspecified address
// does not read each datagram's destination, so its connection's Local is
// the zero address and a reply leaves from the address the kernel picks.
// Read IP_RECVDSTADDR or IP_PKTINFO here if a deployment off Linux binds the
// unspecified address and serves datagrams.
func recvPktinfo(*net.UDPConn, bool) error { return nil }

// pktinfoDst names no destination on this platform.
func pktinfoDst([]byte) netip.Addr { return netip.Addr{} }

// pktinfoSrc leaves every reply's source to the kernel on this platform.
func pktinfoSrc(netip.Addr) []byte { return nil }
