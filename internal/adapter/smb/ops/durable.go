package ops

import (
	"time"

	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// durablePersistent asks, and in a reply grants, a persistent handle (MS-SMB2
// 2.2.13.2.11, 2.2.14.2.12).
const durablePersistent = 0x02

// How long a durable open is kept once its session ends: where its CREATE names no
// time, and the longest one may name (RFC 22 §6.4).
const (
	durableTimeout    = 60 * time.Second
	maxDurableTimeout = 300 * time.Second
)

// durableFor is how long an open whose CREATE names ms milliseconds is kept.
func durableFor(ms uint32) time.Duration {
	if ms == 0 {
		return durableTimeout
	}
	return min(time.Duration(ms)*time.Millisecond, maxDurableTimeout)
}

// askDurable has req, the Open of a on s, ask the durability a asks, and name the
// CREATE and the app instance a names. The second version of a durable handle and an
// app instance are 3.x's, and ignored before it (MS-SMB2 3.3.5.9.10, 3.3.5.9.13). A
// session with a client record of its own is granted neither (RFC 22 §4.4). What
// caching durability needs is the service's to judge, on what it grants.
//
// A persistent handle on a stream is asked as a durable one, since open state keeps
// none (RFC 22 §6.4).
func askDurable(s *protocol.State, replay bool, a *createRequest, req *vfs.OpenRequest) {
	kind := s.Conn.Negotiated.Load().Caps.Durable
	v2 := a.Asked.DurableV2
	if kind < protocol.DurableV2 {
		v2 = nil
	}
	if v2 != nil {
		req.CreateID, req.Replay = v2.CreateGUID, replay
	}
	if !s.OfMachine() {
		return
	}
	switch {
	case v2 != nil:
		req.Durability, req.Timeout = vfs.DurabilityDurable, durableFor(v2.Timeout)
		if v2.Flags&durablePersistent != 0 && kind == protocol.DurablePersistent && s.Tree.Available && len(req.Stream) == 0 {
			req.Durability = vfs.DurabilityPersistent
		}
	case a.Asked.Durable:
		req.Durability, req.Timeout = vfs.DurabilityDurable, durableTimeout
	}
	if i := a.Asked.Instance; i != nil && kind >= protocol.DurableV2 {
		req.Instance.ID = i.ID
		if v := a.Asked.InstanceVersion; v != nil {
			req.Instance.Version = [2]uint64{v.High, v.Low}
		}
	}
}

// answerDurable puts in out what res says that the open a asked holds: the durability
// and the timeout the service answers, on a replay too, and never what a asked.
//
// A replay that asks less than a batch oplock, of an open that has one and is not
// persistent, is told of no durability, though the open keeps it: want is the caching
// it asks (RFC 22 §6.4).
func answerDurable(a *createRequest, want vfs.GrantKind, res *vfs.OpenResult, out *createResponse) {
	persistent := res.Durability == vfs.DurabilityPersistent
	leased := res.Grant != nil && res.Grant.Key != (vfs.LeaseKey{})
	if res.Durability == vfs.DurabilityNone || (!persistent && !leased && want&vfs.GrantHandle == 0) {
		return
	}
	if a.Asked.DurableV2 == nil {
		out.Contexts = append(out.Contexts, createReplyContext{Name: []byte(contextDurable)})
		return
	}
	c := createReplyContext{Name: []byte(contextDurableV2)}
	c.DurableV2.Timeout = uint32(res.Timeout.Milliseconds()) //nolint:gosec // at most maxDurableTimeout
	if persistent {
		c.DurableV2.Flags = durablePersistent
	}
	out.Contexts = append(out.Contexts, c)
}
