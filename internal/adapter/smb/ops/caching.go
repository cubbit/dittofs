package ops

import (
	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// The flags of a lease's context (MS-SMB2 2.2.13.2.10, 2.2.14.2.10, 2.2.14.2.11).
const (
	leaseBreaking  = 0x02 // a response's: a break of the lease is in flight
	leaseHasParent = 0x04 // of a v2 context: ParentLeaseKey is set
)

// caching is what a CREATE asks to cache: an oplock, or a lease under its key.
type caching struct {
	want  vfs.GrantKind
	lease leaseContextV2 // as it was sent, with a zero key for an oplock
	v2    bool           // the client sent the second version
}

// askedCaching is the caching that a, a CREATE on s, asks. A lease's context counts
// under the level of a lease alone, which asks nothing without one (MS-SMB2
// 3.3.5.9.8), and an all-zero key names no lease, as Samba reads it: it is the key
// of a grant that is none.
func askedCaching(s *protocol.State, a *createRequest) caching {
	if !s.OfMachine() {
		return caching{}
	}
	switch wire.OplockLevel(a.RequestedOplockLevel) {
	case wire.OplockLevelII:
		return caching{want: vfs.GrantRead}
	case wire.OplockLevelExclusive:
		return caching{want: vfs.GrantRead | vfs.GrantWrite}
	case wire.OplockLevelBatch:
		return caching{want: allCaching}
	case wire.OplockLevelLease:
		if c := askedLease(a); c.isLease() {
			c.want = leaseKind(wire.LeaseState(c.lease.LeaseState))
			return c
		}
	}
	return caching{}
}

// askedLease is the lease a's context names, no lease without one.
func askedLease(a *createRequest) caching {
	if v2 := a.Asked.LeaseV2; v2 != nil {
		return caching{lease: *v2, v2: true}
	} else if v1 := a.Asked.Lease; v1 != nil {
		return caching{lease: leaseContextV2{LeaseKey: v1.LeaseKey, LeaseState: v1.LeaseState}}
	}
	return caching{}
}

func (c *caching) isLease() bool { return c.lease.LeaseKey != [16]byte{} }

// parent is the parent key the client set, zero for none.
func (c *caching) parent() vfs.LeaseKey {
	if c.lease.LeaseFlags&leaseHasParent == 0 {
		return vfs.LeaseKey{}
	}
	return c.lease.ParentLeaseKey
}

// ask has req, the Open of a CREATE on s, ask c.
func (c *caching) ask(s *protocol.State, req *vfs.OpenRequest) {
	req.Want = c.want
	if !c.isLease() {
		return
	}
	req.Lease, req.Conn = c.lease.LeaseKey, s.Conn.OtherUsers(s.Session.ID)
	if c.v2 {
		req.Parent, req.Epoch = c.parent(), &c.lease.Epoch
	}
}

// answer puts in out what the Open that asked c was granted: g, nil for nothing.
// The context of a lease has the lease's version, whatever this CREATE sent. Under an
// oplock a replay may ask less than its open holds, and is answered the lower level,
// and one that asks an oplock for an open under a lease is answered the lease (RFC 22
// §6.4, §6.5).
//
// decision: a lease that is granted nothing on a file is answered as a lease of no
// caching, under its key, as MS-SMB2 3.3.5.9.8 has it and smbtorture's smb2.lease
// expects, and not with no lease. It is what a stranger to the key is answered too,
// who so learns nothing of whose the key is. Its epoch is one past the one sent, or a
// client that still held caching under the key would take the answer for an old one
// (3.2.5.7.5). A directory has no lease to answer for (RFC 22 §6.2). Overturned if a
// client is found that takes a lease of no caching for a failure.
func (c *caching) answer(g *vfs.CachingGrant, directory bool, out *createResponse) {
	if g != nil && g.Key == (vfs.LeaseKey{}) {
		out.OplockLevel = uint8(oplockLevel(g.Kind & c.want))
		return
	}
	if directory || (g == nil && !c.isLease()) {
		return
	}
	if g == nil {
		g = &vfs.CachingGrant{Key: c.lease.LeaseKey, Parent: c.parent(), Epoch: c.lease.Epoch + 1, V2: c.v2}
	}
	lease := leaseContextV2{LeaseKey: g.Key, LeaseState: uint32(protocol.LeaseState(g.Kind))}
	if g.Recall != nil {
		lease.LeaseFlags = leaseBreaking
	}
	var data resources.Buf
	if g.V2 {
		lease.Epoch = g.Epoch
		if g.Parent != (vfs.LeaseKey{}) {
			lease.LeaseFlags |= leaseHasParent
			lease.ParentLeaseKey = g.Parent
		}
		_ = lease.EncodeWire(0, &data) // of a fixed layout, which always encodes
	} else {
		_ = (&leaseContext{LeaseKey: lease.LeaseKey, LeaseState: lease.LeaseState, LeaseFlags: lease.LeaseFlags}).EncodeWire(0, &data)
	}
	out.OplockLevel = uint8(wire.OplockLevelLease)
	out.Contexts = append(out.Contexts, createReplyContext{Name: []byte(contextLease), Data: data.B})
}

// oplockLevel is the level of an oplock that caches k.
func oplockLevel(k vfs.GrantKind) wire.OplockLevel {
	switch {
	case k == allCaching:
		return wire.OplockLevelBatch
	case k&vfs.GrantWrite != 0:
		return wire.OplockLevelExclusive
	case k&vfs.GrantRead != 0:
		return wire.OplockLevelII
	}
	return wire.OplockLevelNone
}
