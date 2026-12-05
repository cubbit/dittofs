package nlm

import (
	"context"
	"errors"
	"net/netip"
	"sync"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
	"github.com/cubbit/dittofs/internal/adapter/nfs/rpcclient"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// Handlers is what NLM's handlers share: the service every procedure calls,
// the constructor of the callbacks value Connect registers for a host (RFC 20
// section 3.3), the client a grant is sent through, the queue a *_RES waits
// on for a worker to send it through that client (msg.go), the notice table
// a lost shard's SM_NOTIFY waits in (callbacks.go's Revoked), the node's host
// table (hosts.go), its waiting-request table (waiting.go) and its share table
// (share.go).
type Handlers struct {
	VFS       vfs.Service
	Callbacks func(vfs.ClientID, vfs.Protocol, uint32) vfs.Callbacks
	RPC       *rpcclient.Client
	Results   *rpcclient.Queue
	Notices   *rpcclient.Notices

	hosts  hosts
	shares shares
	waits  waits
}

// recoverNotice is the recovery kind of an NLM host: its loss of state is
// told it by an NSM notice.
//
// ponytail: the value of the open state's RecoverNotice, which pkg/vfs does
// not export yet; a test pins the two together. Replace it by the exported
// name when pkg/vfs has one.
const recoverNotice vfs.RecoveryKind = 4

// hosts is the node's host table: each NLM host's client Name, its source
// address and caller_name (protocol.NLMHostName), with the ClientID and NSM state
// its last Connect here got, held per source. Only LOCK carries a state, so
// TEST, UNLOCK, CANCEL and UNSHARE find their client here; SHARE connects
// every time (RFC 21 section 6.2). It is a cache of the name's current ID,
// never of the record: a call passes the ID, which the service refuses
// StaleClient once stale, and the handler then connects the host afresh; a
// call missing here finds the record through the service. So a source holding
// maxHostsPerSource entries drops one of them for a new one.
//
// ponytail: an entry is dropped by the Revoked that ends its client (a
// reboot, a notice or FREE_ALL that ends it, an expiry), by the host's own
// FREE_ALL under another state, by a call that finds the host has no record,
// or to make room in its source, and replaced by its next LOCK or by a SHARE
// that finds another client, never by a notice that keeps the record; an idle
// host's entry lasts until its next call. Drop idle entries by age if they
// show in a profile.
type hosts struct {
	mu sync.Mutex
	m  map[netip.Prefix]map[string]hostEntry
}

// maxHostsPerSource is the most entries the table holds from one source,
// the open state's own count of NLM records from one source, so the table
// holds no more hosts than open state can.
const maxHostsPerSource = 64

// hostEntry is a host's ClientID and the NSM state it was connected under.
type hostEntry struct {
	id    vfs.ClientID
	state uint32
}

// ipv6SourceBits is the prefix an IPv6 source is held under, a /64.
const ipv6SourceBits = 64

// sourceOf is the source an address's entries are held under, as open state
// counts records: an IPv4 address is one, and an IPv6 /64, since one host
// holds a whole prefix.
func sourceOf(a netip.Addr) netip.Prefix {
	a = a.Unmap()
	bits := a.BitLen()
	if a.Is6() {
		bits = ipv6SourceBits
	}
	p, _ := a.Prefix(bits)
	return p
}

func (t *hosts) get(src netip.Addr, name []byte) (hostEntry, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	e, ok := t.m[sourceOf(src)][string(name)]
	return e, ok
}

// put makes e name's entry under src's source, except that a state-0
// Connect, which finds the record whatever state it holds, keeps the state of
// an entry naming the same client, so a later FREE_ALL under that state still
// keeps the entry.
func (t *hosts) put(src netip.Addr, name []byte, e hostEntry) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.m == nil {
		t.m = map[netip.Prefix]map[string]hostEntry{}
	}
	p := sourceOf(src)
	names := t.m[p]
	if names == nil {
		names = map[string]hostEntry{}
		t.m[p] = names
	}
	old, ok := names[string(name)]
	if ok && e.state == 0 && old.id == e.id {
		return
	}
	if !ok && len(names) >= maxHostsPerSource {
		for k := range names {
			delete(names, k) // any one: its host's next call finds its record through the service
			break
		}
	}
	names[string(name)] = e
}

// dropClient drops every entry naming client cl, whose record the service
// ended; an entry a later connect put under another client stays.
func (t *hosts) dropClient(cl vfs.ClientID) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for p, names := range t.m {
		for k, e := range names {
			if e.id == cl {
				delete(names, k)
			}
		}
		if len(names) == 0 {
			delete(t.m, p)
		}
	}
}

func (t *hosts) drop(src netip.Addr, name []byte) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.dropLocked(sourceOf(src), name)
}

// dropIf drops name's entry when it was connected under a state other than
// state, judged under the table's lock: a notice under the state the entry
// holds ended nothing, so the entry still names the host's live client.
func (t *hosts) dropIf(src netip.Addr, name []byte, state uint32) {
	t.mu.Lock()
	defer t.mu.Unlock()
	p := sourceOf(src)
	if e, ok := t.m[p][string(name)]; ok && e.state != state {
		t.dropLocked(p, name)
	}
}

// dropLocked drops name's entry, and its source's map once empty; the caller
// holds mu.
func (t *hosts) dropLocked(p netip.Prefix, name []byte) {
	delete(t.m[p], string(name))
	if len(t.m[p]) == 0 {
		delete(t.m, p)
	}
}

// asHost runs call, one service call, as the host caller names from the
// request's source address, with r.Call.Client set to the host's client: a
// LOCK, whose state is given, connects the host under it first; any other
// call finds its client in the host table, or through the service; a SHARE,
// with create set, always connects, under state 0, which makes the host's
// record if it has none and otherwise writes the record's addresses again
// where they differ, as the host's call may arrive on another floating
// address (RFC 21 section 6.2). A call refused StaleClient connects the
// host afresh and runs once more; a StaleClient met again is answered
// NLM4_DENIED_GRACE_PERIOD, never NLM4_DENIED (RFC 21 section 6.1). Without create, a host with no record
// here runs call with a zero client, a caller that holds nothing.
//
// decision: the client is set here, at the head of the handler, and not in
// the row's Resolve, which RFC 20 section 4.4 names for it: Resolve takes no
// context for Connect to run under, and a LOCK refused while draining is
// refused before its handler, so it connects nothing. The table does not
// hold, so the request is never re-driven from Resolve. Overturned when
// Resolve takes a context.
func (h *Handlers) asHost(ctx context.Context, r *core.Request, caller []byte, state *uint32, create bool, call func(vfs.ClientID) error) error {
	name, err := protocol.NLMHostName(caller, r.Call.Identity.Client)
	if err != nil {
		return err
	}
	for retry := false; ; retry = true {
		cl, err := h.client(ctx, r, caller, name, state, create, retry)
		if err != nil {
			return err
		}
		r.Call.Client = cl
		err = call(cl)
		if retry || !errors.Is(err, &vfs.StateError{Kind: vfs.StateStaleClient}) {
			return err
		}
	}
}

// client is the host's ClientID: connected under state when it is given,
// else, without create, the table's entry. A miss, an entry gone stale, or
// create, connects under state 0, which finds the name's current record,
// whatever state it holds; with create unset ClientInfo.Existing is set, so it creates none: a host
// with no record is client 0, and its entry goes. A miss so never runs with
// a zero client while the host holds something here, after an adapter stop
// and start included, and a call that leaves nothing held writes no record.
func (h *Handlers) client(ctx context.Context, r *core.Request, caller, name []byte, state *uint32, create, stale bool) (vfs.ClientID, error) {
	if state != nil {
		return h.connect(ctx, r, caller, name, *state, false)
	}
	if e, ok := h.hosts.get(r.Call.Identity.Client, name); ok && !stale && !create {
		return e.id, nil
	}
	id, err := h.connect(ctx, r, caller, name, 0, !create)
	if errors.Is(err, vfs.ErrNotFound) {
		h.hosts.drop(r.Call.Identity.Client, name)
		return 0, nil
	}
	return id, err
}

// connect registers the host for restart notification, Connect under its
// Name and state with its caller_name as the monitor name and the two
// addresses a notice travels between in the record's Adapter bytes, and
// keeps the ID it got in the table; with existing set it finds the name's
// record and creates none, ErrNotFound when there is none. The record names no owner: the host is a
// machine its users share, as the call's profile states. Its callbacks value
// is built with no ID, which Connect has yet to answer: each Revocation
// names its client.
func (h *Handlers) connect(ctx context.Context, r *core.Request, caller, name []byte, state uint32, existing bool) (vfs.ClientID, error) {
	rec, err := protocol.WriteRecord(wire.ClientRec{Kind: wire.ClientRecKindNLM, NLM: wire.ClientRecNLM{
		MonName: string(caller),
		Host:    addr(r.Call.Identity.Client),
		Server:  addr(r.Conn.Local()),
	}})
	if err != nil {
		return 0, err
	}
	info := vfs.ClientInfo{
		Protocol: vfs.ProtocolNLM,
		Name:     name,
		Boot:     boot(state),
		Adapter:  rec,
		Recovery: recoverNotice,
		Existing: existing,
	}

	id, _, err := h.VFS.Connect(ctx, r.Call, info, h.Callbacks(0, vfs.ProtocolNLM, 0))
	if err != nil {
		return 0, err
	}
	h.hosts.put(r.Call.Identity.Client, name, hostEntry{id: id, state: state})
	return id, nil
}

// addr is a's bytes, four for an IPv4 address however it came.
func addr(a netip.Addr) []byte { return a.Unmap().AsSlice() }
