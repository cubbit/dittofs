//go:build linux

package fuzz

import "fmt"

// Protocol is what one file protocol can express through the Linux client:
// the operations its plans may draw, the roots they start from and how its
// results compare. A step outside a protocol's operations is refused when a
// plan is parsed and again when it is resolved, so a hand-written or
// minimised plan cannot smuggle one in.
type Protocol struct {
	Name  string
	Ops   []WeightedChoice[string]
	Roots []WeightedChoice[string]
	// MountOptionDomain names the client mount options a round may draw
	// from, and the values each can take, for the option fuzzing a later
	// change adds. It is data only: the plan carries the options it drew,
	// and a fixture mounts with them.
	MountOptionDomain map[string][]string
}

// setupOps are the tree setup's operations, which no plan draws and every
// protocol resolves.
var setupOps = map[string]bool{"mkfiles": true}

// Can reports whether the protocol expresses op.
func (p *Protocol) Can(op string) bool {
	if setupOps[op] {
		return true
	}
	for _, o := range p.Ops {
		if o.V == op {
			return true
		}
	}
	return false
}

var smbProtocol = Protocol{
	Name:  "smb",
	Ops:   opWeights,
	Roots: roundRootWeights,
	MountOptionDomain: map[string][]string{
		"vers":  {"2.1", "3.0", "3.02", "3.1.1"},
		"cache": {"strict", "loose", "none"},
		"sec":   {"ntlmssp", "krb5", "krb5i"},
	},
}

// Protocols are the file protocols a plan may target. SMB is the initial
// one; an NFS table is its own, since a protocol expresses only what its
// client and server can carry.
var Protocols = map[string]*Protocol{"smb": &smbProtocol}

// ProtocolFor returns the protocol named name.
func ProtocolFor(name string) (*Protocol, error) {
	p, ok := Protocols[name]
	if !ok {
		return nil, fmt.Errorf("unknown protocol %q", name)
	}
	return p, nil
}

// roundRootWeights are the roots a round directory may start from, by name.
var roundRootWeights = []WeightedChoice[string]{
	{"open", 40}, {"owner-only", 25}, {"protected", 20}, {"empty", 15},
}
