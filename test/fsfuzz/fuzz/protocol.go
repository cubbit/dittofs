//go:build linux

package fuzz

import (
	"fmt"
	"maps"
	"slices"
	"strings"
)

// Protocol is what one file protocol can express through the Linux client:
// the operations its plans may draw, the roots they start from and how its
// results compare. A step outside a protocol's operations is refused when a
// plan is parsed and again when it is resolved, so a hand-written or
// minimised plan cannot smuggle one in.
type Protocol struct {
	Name string
	// Ops are the operations every plan of this protocol may draw. GatedOps
	// are drawn only when their generator has reached them and, where Needs
	// is set, the round's mount options make them reach the server.
	Ops      []WeightedChoice[string]
	GatedOps []GatedOp
	Roots    []WeightedChoice[string]
	// MountOptions names the client mount options a round may draw from, the
	// values each can take and how each value changes the mount. It is data
	// only: the plan carries the options it drew, and a fixture renders them
	// over its fixed set with MergeMountOptions.
	MountOptions []MountOption
	// NodeTypes is the domain mknod draws its type from at generator 5 and
	// later. Empty keeps the shared NodeTypes table.
	NodeTypes []string
}

// NodeTypesFor returns the node-type domain a protocol draws from at gen.
func (p *Protocol) NodeTypesFor(gen int) []string {
	if gen >= 5 && len(p.NodeTypes) > 0 {
		return p.NodeTypes
	}
	return NodeTypes
}

// PointsFor returns the offset/length points a protocol draws from at gen.
func (p *Protocol) PointsFor(gen int) []Point {
	if p.Name == "nfs" && gen >= 9 {
		return append(append([]Point(nil), AllPoints...), nfsGen9Points...)
	}
	return AllPoints
}

// PoolFor returns the path pool a protocol draws from at gen.
func (p *Protocol) PoolFor(gen int) []PoolObj {
	if p.Name != "nfs" || gen < 9 {
		return Pool
	}
	out := append([]PoolObj(nil), Pool...)
	for _, s := range nfsGen9Special {
		out = append(out, s.obj)
	}
	return out
}

// poolSpecialsFor returns the special pool names a protocol uses at gen.
func (p *Protocol) poolSpecialsFor(gen int) []poolSpecialEntry {
	if p.Name != "nfs" || gen < 9 {
		return poolSpecial
	}
	return append(append([]poolSpecialEntry(nil), poolSpecial...), nfsGen9Special...)
}

// FillCountsFor returns the wide-directory fill sizes a protocol draws at gen.
func (p *Protocol) FillCountsFor(gen int) []WeightedChoice[int] {
	if p.Name == "nfs" && gen >= 9 {
		return append(append([]WeightedChoice[int](nil), fillCounts...), WeightedChoice[int]{5000, 0.5})
	}
	return fillCounts
}

// MountValue is one value a mount option can take.
//
// Drop names the mount tokens to remove from the fixture's fixed set before
// Add is appended, so a drawn value replaces the fixed one instead of
// repeating it. A bare flag is Add{"nobrl"} with Drop{"nobrl"}; turning a
// default flag off is Drop{"nolease"} with no Add. V is the value the plan
// writes; it need not be the mount token's own value (ac=no renders noac).
type MountValue struct {
	V    string
	Drop []string
	Add  []string
	W    float64
	// Since is the first generator version that may draw this value. Zero
	// means it predates the versioned tables.
	Since int
}

// MountOption is one drawable client mount option.
type MountOption struct {
	Name    string // the plan's key
	Default string // the value in the fixture's fixed set
	// Since is the first generator version that may draw the option. Zero
	// means the option predates the versioned tables, so every generator that
	// draws options may carry it.
	Since  int
	Values []MountValue // every value a plan may carry, Default included
	// Needs reports whether the option is meaningful with the options drawn
	// so far, defaults filled in. nil means always.
	Needs func(drawn map[string]string) bool
}

// MountEdit is one option's change to a mount's option list.
type MountEdit struct {
	Drop []string
	Add  []string
}

// GatedOp is an operation a protocol draws only from a generator version
// and, where Needs is set, under the mount options that make it reach the
// server.
type GatedOp struct {
	Op    WeightedChoice[string]
	Since int // the first generator that may draw it
	// Needs reports whether the effective mount options serve the operation.
	Needs func(eff map[string]string) bool
}

// Can reports whether the protocol expresses op at all, drawn or gated.
func (p *Protocol) Can(op string) bool {
	for _, o := range p.Ops {
		if o.V == op {
			return true
		}
	}
	for _, g := range p.GatedOps {
		if g.Op.V == op {
			return true
		}
	}
	return false
}

// OpsFor returns the operations a plan of generator gen may draw under opts:
// the protocol's fixed operations and the gated ones the options serve.
func (p *Protocol) OpsFor(gen int, opts map[string]string) []WeightedChoice[string] {
	out := append([]WeightedChoice[string](nil), p.Ops...)
	eff := p.Effective(opts)
	for _, g := range p.GatedOps {
		if g.Since > gen {
			continue
		}
		if g.Needs != nil && !g.Needs(eff) {
			continue
		}
		out = append(out, g.Op)
	}
	return out
}

// RootsFor returns the round roots a plan of generator gen may draw under
// opts. Under squash=root non-root actors keep their identity and all roots
// stay drawable.
//
// decision: under squash=all every actor becomes anonymous and an alice-owned
// root (shared/private) cannot be exercised meaningfully, so those rounds
// stay on the root-owned roots. Overturn if the fixture gains an anonymous
// root owned by a recorded principal or the comparer models a useful
// all-squashed private-root case.
func (p *Protocol) RootsFor(gen int, opts map[string]string) []WeightedChoice[string] {
	if p.Name == "nfs" && gen >= 8 && p.Effective(opts)["squash"] == "all" {
		var out []WeightedChoice[string]
		for _, r := range p.Roots {
			if r.V == "open" || r.V == "sticky" {
				out = append(out, r)
			}
		}
		return out
	}
	return p.Roots
}

// RootAllowed reports whether root is drawable under gen and opts.
func (p *Protocol) RootAllowed(root string, gen int, opts map[string]string) bool {
	return slices.ContainsFunc(p.RootsFor(gen, opts), func(r WeightedChoice[string]) bool { return r.V == root })
}

// Gated reports the gate on op, or nil when op is a fixed operation.
func (p *Protocol) Gated(op string) *GatedOp {
	for i := range p.GatedOps {
		if p.GatedOps[i].Op.V == op {
			return &p.GatedOps[i]
		}
	}
	return nil
}

// StepAllowed reports whether a plan of generator gen under opts may contain
// op. A fixed operation is always allowed; a gated one needs its generator
// and its mount options.
func (p *Protocol) StepAllowed(op string, gen int, opts map[string]string) bool {
	eff := p.Effective(opts)
	for _, g := range p.GatedOps {
		if g.Op.V != op {
			continue
		}
		return g.Since <= gen && (g.Needs == nil || g.Needs(eff))
	}
	return p.Can(op)
}

// smbMountOptions are the cifs options a round may draw.
//
// decision: vers is drawn from generator 3 among the older dialects the
// reference serves and RFC 22 has the node serve: 2.1, 3.0 and 3.02. 3.1.1
// stays the default, and 2.0.2 is not drawn because the reference and RFC 22
// both refuse it. decision: nobrl
// is not drawable: it lets the client answer byte-range locks, and §7.5 needs
// the server to answer them.
// noperm is not drawable either: the fixed multiuser already implies it, so
// drawing it off would change nothing. decision: multiuser and sec are not
// drawable: the fixture's workers and authentication are fixed when it signs
// in, and a krb5
// ticket cannot be drawn onto an NTLM mount. decision: cifsacl follows the
// profile, not the round. decision: serverino, nosharesock and soft stay
// fixed because the inode relation (§9.4) and the hung-server error (§9.5)
// depend on them.
//
// decision: mfsymlinks and sfu are drawn from generator 4 because the plans
// of that version create symlinks and FIFOs, which only those client
// encodings send. decision: unix (posix) is not drawable: RFC 22 §12.2 has
// the node not offer the SMB 3.1.1 POSIX extensions, so a unix mount fails at
// mount time, and RFC 29 R10 would then grade every such epoch not run;
// nounix is the SMB2+ default and drawing it changes nothing.
var smbMountOptions = []MountOption{
	{Name: "cache", Default: "none", Values: []MountValue{
		{V: "none", Drop: []string{"cache"}, Add: []string{"cache=none"}, W: 1},
		{V: "strict", Drop: []string{"cache"}, Add: []string{"cache=strict"}, W: 1},
		{V: "loose", Drop: []string{"cache"}, Add: []string{"cache=loose"}, W: 1},
	}},
	{Name: "actimeo", Default: "0", Values: []MountValue{
		{V: "0", Drop: []string{"actimeo"}, Add: []string{"actimeo=0"}, W: 1},
		{V: "600", Drop: []string{"actimeo"}, Add: []string{"actimeo=600"}, W: 1},
	}},
	{Name: "nolease", Default: "yes", Values: []MountValue{
		{V: "yes", Drop: []string{"nolease"}, Add: []string{"nolease"}, W: 1},
		{V: "no", Drop: []string{"nolease"}, W: 1},
	}},
	{Name: "nohandlecache", Default: "yes", Values: []MountValue{
		{V: "yes", Drop: []string{"nohandlecache"}, Add: []string{"nohandlecache"}, W: 1},
		{V: "no", Drop: []string{"nohandlecache"}, W: 1},
	}},
	{Name: "rsize", Default: "1048576", Values: []MountValue{
		{V: "4096", Drop: []string{"rsize"}, Add: []string{"rsize=4096"}, W: 1},
		{V: "65536", Drop: []string{"rsize"}, Add: []string{"rsize=65536"}, W: 1},
		{V: "1048576", Drop: []string{"rsize"}, Add: []string{"rsize=1048576"}, W: 1},
	}},
	{Name: "wsize", Default: "1048576", Values: []MountValue{
		{V: "4096", Drop: []string{"wsize"}, Add: []string{"wsize=4096"}, W: 1},
		{V: "65536", Drop: []string{"wsize"}, Add: []string{"wsize=65536"}, W: 1},
		{V: "1048576", Drop: []string{"wsize"}, Add: []string{"wsize=1048576"}, W: 1},
	}},
	{Name: "seal", Default: "no", Needs: func(drawn map[string]string) bool {
		// SMB 2.1 has no encryption, so a sealed 2.1 mount is refused rather
		// than compared.
		return drawn["vers"] != "2.1"
	}, Values: []MountValue{
		{V: "no", Drop: []string{"seal"}, W: 1},
		{V: "yes", Drop: []string{"seal"}, Add: []string{"seal"}, W: 1},
	}},
	{Name: "vers", Default: "3.1.1", Since: 3, Values: []MountValue{
		{V: "2.1", Drop: []string{"vers"}, Add: []string{"vers=2.1"}, W: 1},
		{V: "3.0", Drop: []string{"vers"}, Add: []string{"vers=3.0"}, W: 1},
		{V: "3.02", Drop: []string{"vers"}, Add: []string{"vers=3.02"}, W: 1},
		{V: "3.1.1", Drop: []string{"vers"}, Add: []string{"vers=3.1.1"}, W: 1},
	}},
	{Name: "mfsymlinks", Default: "no", Since: 4, Values: []MountValue{
		{V: "no", Drop: []string{"mfsymlinks"}, W: 1},
		{V: "yes", Drop: []string{"mfsymlinks"}, Add: []string{"mfsymlinks"}, W: 1},
	}},
	{Name: "sfu", Default: "no", Since: 4, Values: []MountValue{
		{V: "no", Drop: []string{"sfu"}, W: 1},
		{V: "yes", Drop: []string{"sfu"}, Add: []string{"sfu"}, W: 1},
	}},
}

var smbProtocol = Protocol{
	Name:  "smb",
	Ops:   opWeights,
	Roots: roundRootWeights,
	GatedOps: []GatedOp{
		// A symlink is sent as a native reparse point unless mfsymlinks
		// makes the client store it as an XSym file, which is what the
		// reference serves.
		{Op: WeightedChoice[string]{"symlink", 5}, Since: 4, Needs: func(eff map[string]string) bool {
			return eff["mfsymlinks"] == "yes"
		}},
		{Op: WeightedChoice[string]{"readlink", 3}, Since: 4, Needs: func(eff map[string]string) bool {
			return eff["mfsymlinks"] == "yes"
		}},
		// sfu is the client encoding that turns a FIFO into a SYSTEM file
		// with an LnxFIFO header.
		{Op: WeightedChoice[string]{"mknod", 4}, Since: 4, Needs: func(eff map[string]string) bool {
			return eff["sfu"] == "yes"
		}},
	},
	MountOptions: smbMountOptions,
}

// nfsProtocol is what the Linux NFS client over NFSv3, v4.0, v4.1 and v4.2
// can express. Operations that need NFSv4.2 (xattrs, ALLOCATE, clone) are
// gated to a v4.2 mount from generator 9; the SMB security-descriptor and
// DOS-attribute calls are left out, so a plan for NFS never draws them.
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
	GatedOps: []GatedOp{
		// NFSv3 has no client encoding gate for these: SYMLINK, READLINK
		// and MKNOD reach the server directly. The fixture mounts every NFS
		// round with nosuid,nodev,nosymfollow, so a link target cannot leave
		// the round directory and a device node cannot be opened locally.
		// decision: chr and blk are drawn admin-only, with rdev 0:0. A device
		// node needs CAP_MKNOD (only admin has it; the kernel exempts chr 0:0
		// as a whiteout). chr is drawn as that 0:0 node so no real device
		// number can name a host device in the knfsd export. Overturn if the
		// fixture gains a device-safe backend or a plan needs rdev coverage.
		{Op: WeightedChoice[string]{"symlink", 5}, Since: 5},
		{Op: WeightedChoice[string]{"readlink", 3}, Since: 5},
		{Op: WeightedChoice[string]{"mknod", 4}, Since: 5},
		// NFSv4.2-only operations: the Linux client rejects them before
		// reaching the server on older versions, so they are drawn only when
		// the effective mount options name vers=4.2.
		// decision: READ_PLUS is not plan-controllable. The kernel uses it for
		// pread only when built with CONFIG_NFS_V4_2_READ_PLUS; there is no
		// system call or mount option that selects it. Overturn if the client
		// gains a way to force it.
		{Op: WeightedChoice[string]{"fallocate", 6}, Since: 9, Needs: nfsV42},
		{Op: WeightedChoice[string]{"setxattr", 3}, Since: 9, Needs: nfsV42},
		{Op: WeightedChoice[string]{"getxattr", 2}, Since: 9, Needs: nfsV42},
		{Op: WeightedChoice[string]{"listxattr", 2}, Since: 9, Needs: nfsV42},
		{Op: WeightedChoice[string]{"removexattr", 2}, Since: 9, Needs: nfsV42},
		{Op: WeightedChoice[string]{"ficlone_range", 2}, Since: 9, Needs: nfsV42},
		{Op: WeightedChoice[string]{"access", 4}, Since: 9},
		{Op: WeightedChoice[string]{"pathconf", 2}, Since: 9},
		{Op: WeightedChoice[string]{"readdirplus", 5}, Since: 9},
		{Op: WeightedChoice[string]{"opendir", 8}, Since: 9},
		{Op: WeightedChoice[string]{"getdents", 30}, Since: 9},
	},
	NodeTypes:    append(append([]string(nil), NodeTypes...), "sock", "chr", "blk"),
	MountOptions: nfsMountOptions,
}

// nfsMountOptions are the client options a round may draw.
//
// decision: vers is drawn from generator 6 among the versions the fixture
// serves: 3, 4.0 and 4.1, and from generator 9 also 4.2. 3 stays the default
// (and the fixture base at gen 6+), so the existing matrix and tests stay on
// v3 unless an epoch draws v4.0, v4.1 or v4.2. The suite's matrix is therefore
// the base version, not the drawn one.
// decision: sec stays sys: the fixture has no Kerberos.
// decision: nolock and local_lock are not drawable: both answer locks in the
// client, which would compare two local lock managers rather than the servers
// (RFC 29, the `nfs` mount mapping).
// decision: no v4-only option is drawn: the options above are valid on all
// four versions, minorversion repeats vers, clientaddr is host plumbing, and
// trunking/migration need several server addresses or fs_locations. Revisit
// if a v4-only client behaviour becomes meaningful on one loopback server.
// decision: proto=udp is not drawable: DittoFS serves NFS and MOUNT over TCP
// only (RFC 21 §2.2), the reference runs with --no-udp, and many kernel
// clients disable NFS-over-UDP, so every such epoch would be not run. Revisit
// if DittoFS adds UDP and the fixture serves it.
// decision: hard is not drawable and soft stays fixed: a hard mount to a dead
// server hangs unmount and teardown, and the hung-server rule depends on
// soft; timeo is drawn regardless. Revisit if teardown gains a bounded kill
// for hard mounts.
// decision: noresvport is not drawable because the exports are secure and
// would refuse it. Revisit if the exports drop secure or the fixture uses an
// insecure export.
// decision: noacl is not drawable because it only affects NFSACL, which
// DittoFS does not serve. Revisit if DittoFS serves NFSACL.
// decision: actimeo and acreg/acdir are drawn only with ac=yes and not with
// each other: noac overrides the attribute timeouts, and actimeo overrides
// the per-file/per-directory ones. Revisit if the client offers a way to
// exercise both together or a v4-only attribute-cache knob.
// decision: squash is a server-side setting carried in this table, with no
// client mount tokens; the fixture applies it on both servers. Its anonymous
// uid and gid are the default anonymous principal (65534, RFC 18 §2.1); a
// non-default anonuid/anongid cannot be set because the export-policy wire
// carries no anonymous principal. Revisit if that wire gains an anonymous
// principal.
var nfsMountOptions = []MountOption{
	{Name: "ac", Default: "no", Values: []MountValue{
		{V: "no", Drop: []string{"ac", "noac"}, Add: []string{"noac"}, W: 1},
		{V: "yes", Drop: []string{"ac", "noac"}, Add: []string{"ac"}, W: 1},
	}},
	{Name: "lookupcache", Default: "none", Values: []MountValue{
		{V: "none", Drop: []string{"lookupcache"}, Add: []string{"lookupcache=none"}, W: 1},
		{V: "positive", Drop: []string{"lookupcache"}, Add: []string{"lookupcache=positive"}, W: 1},
		{V: "all", Drop: []string{"lookupcache"}, Add: []string{"lookupcache=all"}, W: 1},
	}},
	{Name: "sync", Default: "yes", Needs: func(drawn map[string]string) bool {
		// With noac, the client forces writes synchronous itself, so async
		// would be overridden rather than exercised.
		return drawn["ac"] == "yes"
	}, Values: []MountValue{
		{V: "yes", Drop: []string{"sync", "async"}, Add: []string{"sync"}, W: 1},
		{V: "no", Drop: []string{"sync", "async"}, Add: []string{"async"}, W: 1},
	}},
	{Name: "rsize", Default: "1048576", Values: []MountValue{
		{V: "4096", Drop: []string{"rsize"}, Add: []string{"rsize=4096"}, W: 1},
		{V: "65536", Drop: []string{"rsize"}, Add: []string{"rsize=65536"}, W: 1},
		{V: "1048576", Drop: []string{"rsize"}, Add: []string{"rsize=1048576"}, W: 1},
	}},
	{Name: "wsize", Default: "1048576", Values: []MountValue{
		{V: "4096", Drop: []string{"wsize"}, Add: []string{"wsize=4096"}, W: 1},
		{V: "65536", Drop: []string{"wsize"}, Add: []string{"wsize=65536"}, W: 1},
		{V: "1048576", Drop: []string{"wsize"}, Add: []string{"wsize=1048576"}, W: 1},
	}},
	{Name: "timeo", Default: "100", Values: []MountValue{
		{V: "100", Drop: []string{"timeo"}, Add: []string{"timeo=100"}, W: 1},
		{V: "600", Drop: []string{"timeo"}, Add: []string{"timeo=600"}, W: 1},
	}},
	{Name: "nconnect", Default: "1", Values: []MountValue{
		{V: "1", Drop: []string{"nconnect"}, W: 1},
		{V: "4", Drop: []string{"nconnect"}, Add: []string{"nconnect=4"}, W: 1},
	}},
	{Name: "cto", Default: "yes", Values: []MountValue{
		{V: "yes", Drop: []string{"cto", "nocto"}, W: 1},
		{V: "no", Drop: []string{"cto", "nocto"}, Add: []string{"nocto"}, W: 1},
	}},
	// A version change cannot be applied to an existing mount: the fixture
	// unmounts both sides and mounts them again at the new version.
	{Name: "vers", Default: "3", Since: 6, Values: []MountValue{
		{V: "3", Drop: []string{"vers"}, Add: []string{"vers=3"}, W: 1},
		{V: "4.0", Drop: []string{"vers"}, Add: []string{"vers=4.0"}, W: 1},
		{V: "4.1", Drop: []string{"vers"}, Add: []string{"vers=4.1"}, W: 1},
		{V: "4.2", Drop: []string{"vers"}, Add: []string{"vers=4.2"}, W: 1, Since: 9},
	}},
	{Name: "retrans", Default: "2", Since: 7, Values: []MountValue{
		{V: "2", Drop: []string{"retrans"}, Add: []string{"retrans=2"}, W: 1},
		{V: "5", Drop: []string{"retrans"}, Add: []string{"retrans=5"}, W: 1},
	}},
	{Name: "actimeo", Default: "default", Since: 7, Needs: func(drawn map[string]string) bool {
		return drawn["ac"] == "yes" && drawn["acreg"] == "default" && drawn["acdir"] == "default"
	}, Values: []MountValue{
		{V: "default", Drop: []string{"actimeo"}, W: 1},
		{V: "0", Drop: []string{"actimeo", "acregmin", "acregmax", "acdirmin", "acdirmax"}, Add: []string{"actimeo=0"}, W: 1},
		{V: "600", Drop: []string{"actimeo", "acregmin", "acregmax", "acdirmin", "acdirmax"}, Add: []string{"actimeo=600"}, W: 1},
	}},
	{Name: "acreg", Default: "default", Since: 7, Needs: func(drawn map[string]string) bool {
		return drawn["ac"] == "yes" && drawn["actimeo"] == "default"
	}, Values: []MountValue{
		{V: "default", Drop: []string{"acregmin", "acregmax"}, W: 1},
		{V: "0-3", Drop: []string{"acregmin", "acregmax"}, Add: []string{"acregmin=0", "acregmax=3"}, W: 1},
		{V: "60-600", Drop: []string{"acregmin", "acregmax"}, Add: []string{"acregmin=60", "acregmax=600"}, W: 1},
	}},
	{Name: "acdir", Default: "default", Since: 7, Needs: func(drawn map[string]string) bool {
		return drawn["ac"] == "yes" && drawn["actimeo"] == "default"
	}, Values: []MountValue{
		{V: "default", Drop: []string{"acdirmin", "acdirmax"}, W: 1},
		{V: "0-3", Drop: []string{"acdirmin", "acdirmax"}, Add: []string{"acdirmin=0", "acdirmax=3"}, W: 1},
		{V: "60-600", Drop: []string{"acdirmin", "acdirmax"}, Add: []string{"acdirmin=60", "acdirmax=600"}, W: 1},
	}},
	{Name: "squash", Default: "none", Since: 8, Values: []MountValue{
		{V: "none", W: 1},
		{V: "root", W: 1},
		{V: "all", W: 1},
	}},
	// rdirplus=no renders nordirplus, which makes the client send READDIR
	// without attributes; the default lets it choose READDIRPLUS. The option
	// only applies to NFSv3.
	//
	// decision: the client chooses READDIR versus READDIRPLUS internally, so
	// the mount option is the only deterministic handle on it; no other
	// protocol option is drawn for this step. Overturn if the client exposes
	// a per-step way to force either listing.
	{Name: "rdirplus", Default: "yes", Since: 9, Needs: func(drawn map[string]string) bool {
		return drawn["vers"] == "3"
	}, Values: []MountValue{
		{V: "yes", W: 1},
		{V: "no", Drop: []string{"rdirplus", "nordirplus"}, Add: []string{"nordirplus"}, W: 1},
	}},
}

// nfsV42 reports whether the effective mount options name NFSv4.2.
func nfsV42(eff map[string]string) bool { return eff["vers"] == "4.2" }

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

// MountOption returns the drawable option named name, or nil.
func (p *Protocol) MountOption(name string) *MountOption {
	for i := range p.MountOptions {
		if p.MountOptions[i].Name == name {
			return &p.MountOptions[i]
		}
	}
	return nil
}

// mountValue returns the value name=v; v=="" means the option's default.
func (p *Protocol) mountValue(name, v string) (MountValue, bool) {
	o := p.MountOption(name)
	if o == nil {
		return MountValue{}, false
	}
	if v == "" {
		v = o.Default
	}
	for _, mv := range o.Values {
		if mv.V == v {
			return mv, true
		}
	}
	return MountValue{}, false
}

// HasMountValue reports whether v is a value option name may carry. An empty
// value is not a value: the plan's header always writes key=value.
func (p *Protocol) HasMountValue(name, v string) bool {
	if v == "" {
		return false
	}
	_, ok := p.mountValue(name, v)
	return ok
}

// ValidMountOptions reports whether opts is a set the protocol could draw:
// every value in its domain and every Needs rule satisfied with defaults
// filled in. A minimised or hand-written plan is held to it too. It does not
// know the generator: ParsePlan checks that an option does not predate the
// plan's version.
func (p *Protocol) ValidMountOptions(opts map[string]string) bool {
	for k, v := range opts {
		if !p.HasMountValue(k, v) {
			return false
		}
	}
	eff := p.Effective(opts)
	for k, v := range opts {
		o := p.MountOption(k)
		// An explicit default is a no-op, so a rule that guards a change of
		// value does not apply to it (sync=yes under noac, for example).
		if o == nil || o.Needs == nil || v == o.Default {
			continue
		}
		if !o.Needs(eff) {
			return false
		}
	}
	return true
}

// Effective fills every option's default and applies the drawn values, so a
// comparer or a report sees the whole set a round mounted with.
func (p *Protocol) Effective(opts map[string]string) map[string]string {
	m := make(map[string]string, len(p.MountOptions))
	for _, o := range p.MountOptions {
		m[o.Name] = o.Default
	}
	for k, v := range opts {
		if p.HasMountValue(k, v) {
			m[k] = v
		}
	}
	return m
}

// EffectiveOn is Effective with the fixture's base options filling anything the
// plan did not draw. A gen <=5 NFS plan never carries vers, so on a --vers 4.x
// fixture its effective set would otherwise claim vers=3 and match the wrong
// known entries. An empty base and a base value outside the option's domain
// change nothing.
func (p *Protocol) EffectiveOn(base, opts map[string]string) map[string]string {
	m := p.Effective(opts)
	for k, v := range base {
		if _, drawn := opts[k]; drawn {
			continue
		}
		if v != "" && p.HasMountValue(k, v) {
			m[k] = v
		}
	}
	return m
}

// MountEdits renders the drawn options as changes to a fixture's fixed set.
func (p *Protocol) MountEdits(opts map[string]string) []MountEdit {
	if len(opts) == 0 {
		return nil
	}
	edits := make([]MountEdit, 0, len(opts))
	for _, k := range slices.Sorted(maps.Keys(opts)) {
		mv, ok := p.mountValue(k, opts[k])
		if !ok {
			continue
		}
		edits = append(edits, MountEdit{Drop: mv.Drop, Add: mv.Add})
	}
	return edits
}

// MergeMountOptions applies edits to a fixture's fixed option list: a drop
// removes the token with that key, then add appends its tokens. A drawn value
// therefore replaces the fixed one rather than repeating it.
func MergeMountOptions(base []string, edits []MountEdit) []string {
	out := append([]string(nil), base...)
	for _, e := range edits {
		drop := make(map[string]bool, len(e.Drop))
		for _, d := range e.Drop {
			drop[d] = true
		}
		kept := out[:0]
		for _, tok := range out {
			key := tok
			if i := strings.IndexByte(tok, '='); i >= 0 {
				key = tok[:i]
			}
			if !drop[key] {
				kept = append(kept, tok)
			}
		}
		out = append(kept, e.Add...)
	}
	return out
}

// ProtocolEffective fills proto's defaults and applies opts, for a fixture
// that reads a server-side setting carried in the option table.
func ProtocolEffective(proto string, opts map[string]string) map[string]string {
	pr, err := ProtocolFor(proto)
	if err != nil {
		return map[string]string{}
	}
	return pr.Effective(opts)
}

// MountOptionsFor renders proto's drawn options over base, for a fixture.
func MountOptionsFor(proto string, base []string, opts map[string]string) []string {
	pr, err := ProtocolFor(proto)
	if err != nil {
		return base
	}
	return MergeMountOptions(base, pr.MountEdits(opts))
}

// CachesAttributes reports whether opts leave the client caching attributes,
// which is what makes a later look time-dependent rather than a server fact.
func (p *Protocol) CachesAttributes(opts map[string]string) bool {
	e := p.Effective(opts)
	if p.Name == "nfs" {
		// ac with actimeo=0 disables the whole attribute cache; acreg/acdir
		// only narrow the per-type timeouts and still cache.
		return e["ac"] == "yes" && e["actimeo"] != "0"
	}
	// actimeo is the attribute timeout, but a lease or cached directory
	// handle lets the client trust attributes before that timeout (cifs
	// checks the lease first), so those count too. cache= alone leaves
	// attribute validation to actimeo and does not by itself make a look
	// stale.
	return (e["actimeo"] != "" && e["actimeo"] != "0") ||
		e["nolease"] == "no" || e["nohandlecache"] == "no"
}

// roundRootWeights are the roots a round directory may start from, by name.
var roundRootWeights = []WeightedChoice[string]{
	{"open", 40}, {"owner-only", 25}, {"protected", 20}, {"empty", 15},
}
