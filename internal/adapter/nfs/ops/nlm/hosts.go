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
// on for a worker to send it through that client (msg.go), the node's host table
// (hosts.go) and its waiting-request table (waiting.go).
type Handlers struct {
	VFS       vfs.Service
	Callbacks func(vfs.ClientID, vfs.Protocol) vfs.Callbacks
	RPC       *rpcclient.Client
	Results   *rpcclient.Queue

	hosts hosts
	waits waits
}

// recoverNotice is the recovery kind of an NLM host: its loss of state is
// told it by an NSM notice.
//
// ponytail: the value of the open state's RecoverNotice, which pkg/vfs does
// not export yet; a test pins the two together. Replace it by the exported
// name when pkg/vfs has one.
const recoverNotice vfs.RecoveryKind = 4

// errNoHost refuses a call naming no NSM state from a host this node has not
// connected since its adapter started.
var errNoHost = errors.New("nlm: a host this node has not connected")

// hosts is the node's host table: each NLM host's client Name, its source
// address and caller_name (protocol.NLMHostName), with the ClientID and NSM state
// its last Connect here got. Only LOCK carries a state, so TEST and UNLOCK
// find their client here. It is a cache of the name's current ID, never of
// the record: a call passes the ID, which the service refuses StaleClient
// once stale, and the handler then connects the host afresh.
//
// ponytail: one entry per host connected, dropped only by the host's own
// FREE_ALL under another state and replaced by its next LOCK, so an entry whose client the
// service ended otherwise stays until the host's next call meets
// StaleClient, and an idle host's entry lasts as long as the adapter. Drop
// entries on the Revoked that ends their client, and bound the table, if host
// churn shows.
type hosts struct {
	mu sync.Mutex
	m  map[string]hostEntry
}

// hostEntry is a host's ClientID and the NSM state it was connected under.
type hostEntry struct {
	id    vfs.ClientID
	state uint32
}

func (t *hosts) get(name []byte) (hostEntry, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	e, ok := t.m[string(name)]
	return e, ok
}

func (t *hosts) put(name []byte, e hostEntry) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.m == nil {
		t.m = map[string]hostEntry{}
	}
	t.m[string(name)] = e
}

// dropIf drops name's entry when it was connected under a state other than
// state, judged under the table's lock: a notice under the state the entry
// holds ended nothing, so the entry still names the host's live client.
func (t *hosts) dropIf(name []byte, state uint32) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if e, ok := t.m[string(name)]; ok && e.state != state {
		delete(t.m, string(name))
	}
}

// asHost runs call, one service call, as the host caller names from the
// request's source address, with r.Call.Client set to the host's client: a
// LOCK, whose state is given, connects the host under it first; any other
// call finds its client in the host table. A call refused StaleClient
// connects the host afresh and runs once more; a StaleClient met again is
// answered as the table answers it, NLM4_DENIED_GRACE_PERIOD, never
// NLM4_DENIED (RFC 21 section 6.1).
//
// decision: the client is set here, at the head of the handler, and not in
// the row's Resolve, which RFC 20 section 4.4 names for it: Resolve takes no
// context for Connect to run under, and a LOCK refused while draining is
// refused before its handler, so it connects nothing. The table does not
// hold, so the request is never re-driven from Resolve. Overturned when
// Resolve takes a context.
func (h *Handlers) asHost(ctx context.Context, r *core.Request, caller []byte, state *uint32, call func(vfs.ClientID) error) error {
	name, err := protocol.NLMHostName(caller, r.Call.Identity.Client)
	if err != nil {
		return err
	}
	for retry := false; ; retry = true {
		cl, err := h.client(ctx, r, caller, name, state, retry)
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
// else the table's entry, connected again under the entry's state where
// stale.
//
// decision: a call naming no state from a host the table lacks connects
// nothing and is answered NLM4_DENIED_GRACE_PERIOD, since a Connect under a
// guessed state would be a reboot of the host's record, and open state
// refuses a TestLock with no client. A host whose locks the service kept
// across an adapter stop and start or a Reconfigure retries such a call
// until its next LOCK. Overturned when a Connect under state 0 adopts the
// record, which ClientInfo.Existing then finds without creating one.
//
// ponytail: the retry of a call naming no state connects under the state the
// table last saw, which writes a record again where open state deleted an
// idle host's, a TEST's lasting until its host's next lock and unlock;
// connect with ClientInfo.Existing set when the service has it.
func (h *Handlers) client(ctx context.Context, r *core.Request, caller, name []byte, state *uint32, stale bool) (vfs.ClientID, error) {
	if state == nil {
		e, ok := h.hosts.get(name)
		if !ok {
			return 0, errNoHost
		}
		if !stale {
			return e.id, nil
		}
		state = &e.state
	}
	return h.connect(ctx, r, caller, name, *state)
}

// connect registers the host for restart notification, Connect under its
// Name and state with its caller_name as the monitor name and the two
// addresses a notice travels between in the record's Adapter bytes, and
// keeps the ID it got in the table. The record names no owner: the host is a
// machine its users share, as the call's profile states. Its callbacks value
// is built with no ID, which Connect has yet to answer: each Revocation
// names its client.
func (h *Handlers) connect(ctx context.Context, r *core.Request, caller, name []byte, state uint32) (vfs.ClientID, error) {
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
	}
	id, _, err := h.VFS.Connect(ctx, r.Call, info, h.Callbacks(0, vfs.ProtocolNLM))
	if err != nil {
		return 0, err
	}
	h.hosts.put(name, hostEntry{id: id, state: state})
	return id, nil
}

// addr is a's bytes, four for an IPv4 address however it came.
func addr(a netip.Addr) []byte { return a.Unmap().AsSlice() }
