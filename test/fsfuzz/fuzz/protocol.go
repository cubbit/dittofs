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

// Can reports whether the protocol's plans may draw op.
func (p *Protocol) Can(op string) bool {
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

// nfsProtocol is what the Linux NFS client over NFSv3, v4.0 and v4.1 can
// express. Operations that need NFSv4.2 (xattrs, ALLOCATE, clone) and the SMB
// security-descriptor and DOS-attribute calls are left out, so a plan for NFS
// never draws them.
var nfsProtocol = Protocol{
	Name: "nfs",
	Ops: []WeightedChoice[string]{
		{"open", 18}, {"close", 6},
		{"pread", 20}, {"pwrite", 24}, {"write", 8}, {"ftruncate", 8}, {"truncate", 4},
		{"lseek", 4}, {"fsync", 2}, {"fdatasync", 2}, {"copy_file_range", 3},
		{"mkdir", 12}, {"rmdir", 4}, {"unlink", 8}, {"rename", 12}, {"link", 4}, {"readdir", 8},
		{"stat", 16}, {"lstat", 4}, {"fstat", 8}, {"utimensat", 4}, {"statfs", 2},
		{"chmod", 8}, {"chown", 4},
		{"lock", 5}, {"unlock", 3}, {"testlock", 1}, {"flock", 1},
	},
	Roots: []WeightedChoice[string]{
		{"open", 40}, {"sticky", 20}, {"shared", 20}, {"private", 20},
	},
	MountOptionDomain: map[string][]string{
		"vers": {"3", "4.0", "4.1"},
		"sec":  {"sys"},
		"noac": {"true"},
		"lock": {"nolock"},
	},
}

// RootSpec is an NFS round root: a mode and the owner and group that hold
// it. The numbers are the fixture's AUTH_SYS uids and gids.
type RootSpec struct {
	Mode uint32
	UID  int
	GID  int
}

// NFSRoots are the names nfsProtocol.Roots draws.
var NFSRoots = map[string]RootSpec{
	"open":    {0o777, 0, 0},
	"sticky":  {0o1777, 0, 0},
	"shared":  {0o2770, 20001, 21003}, // alice, group fuzzers
	"private": {0o700, 20001, 20001},  // alice
}

// Protocols are the file protocols a plan may target.
var Protocols = map[string]*Protocol{"smb": &smbProtocol, "nfs": &nfsProtocol}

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
