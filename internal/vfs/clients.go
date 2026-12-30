package vfs

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/cubbit/dittofs/pkg/identity"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/openstate"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// The Clients area: client records and leases over open state's Clients,
// Recovery, Locks and Grants views, and the Callbacks Connect registers. A call
// here names no share, so its caller is mapped under no share's policy and
// never squashed: the principal a client record's Owner names.
//
// decision: this node's sessions are recorded under the zero node ID, and a
// session ref names node zero, as a single node has no other to tell apart;
// each entry carries the node epoch open state raised at its start, and an
// NFSv4.1 Connect rebinds the back channel to node zero. Give the filesystem
// the node's ID with the cluster.

// who is the openstate caller c acts as for client cl: the principal its
// Identity maps to, never squashed, on c's session if it has one, judged by
// the holder of the state it presents where c is marked so.
func (fs *Filesystem) who(ctx context.Context, c vfs.Call, cl vfs.ClientID) (openstate.Caller, error) {
	return fs.whoFor(ctx, c, cl, false)
}

// whoFor is who, for a call that only gives state back where releases is
// set: a caller resolution answers release-only acts as the principal its
// state is held under (see released).
func (fs *Filesystem) whoFor(ctx context.Context, c vfs.Call, cl vfs.ClientID, releases bool) (openstate.Caller, error) {
	who := openstate.Caller{Client: cl, Sessioned: c.Session != (vfs.SessionRef{}), ByHolder: c.ByHolder, Caps: c.Caps}
	r, err := fs.identity.Resolve(ctx, c.Identity, entity.SharePolicy{}, identity.ReadOnlyNotNarrowed)
	if p, ok := released(err, releases); ok {
		who.Principal = p
		return who, nil
	}
	if err != nil {
		return openstate.Caller{}, err
	}
	who.Principal = r.Mapped
	return who, nil
}

// released is the principal a call that only gives state back acts as when
// its resolution answered err: the one a ReleaseOnly refusal names, for a
// caller whose account is disabled or deleted. Any other call, and any other
// refusal, answers false, and the call is refused as resolution refused it.
//
// decision: a disabled or deleted principal is release-only (RFC 18 §3.7,
// RFC 19 §3.1). The calls that only give state back, Close, Unlock,
// CancelLock, FreeState, TestState, ReclaimComplete and AckRecall, act as the
// principal resolution names in its refusal, so a client whose account went
// can still close, unlock and free what it holds, which would otherwise block
// every other client until its lease ends. Every other call, each that grants
// state or reads or writes data, takes resolution's refusal: this is the one
// place a refusal becomes an answer, and only for a ReleaseOnly. Such a
// caller acts with no groups, no grant and no flag, and open state still
// refuses it any state its principal and client do not hold; Close and
// Unlock read the file as system or not at all. An AckRecall may keep a
// smaller grant than the one recalled, never more than it held. A release
// that serves a queued waiter grants that waiter's owner its lock, the gone
// principal's own included, as another client's release already would:
// waiters are not resolved again at their grant. A claimed caller whose user
// is deleted maps to no one, so it acts as anonymous and releases nothing of
// the user's: its lease's end does. Withdraw a call from the set if it is
// ever made to return data or create state.
func released(err error, releases bool) (entity.Principal, bool) {
	var ro *identity.ReleaseOnly
	if releases && errors.As(err, &ro) {
		return ro.Mapped, true
	}
	return entity.Principal{}, false
}

// record is the client record info proposes or connects for call c, owned
// by p. A record of a client that is a whole machine holds no Owner: many users' sessions share one machine's record, and a host's lock
// service proves no one.
//
// decision: so a stranger who presents a machine's ClientGuid joins its
// record, and shares its grant budget and the caching fence after a missed
// break: by holding grants, or missing a break of its own, it can deny the
// machine caching. It cannot read the machine's breaks, which go by open,
// nor answer them. Keying the record by principal would refuse every user
// but the first on a shared host. Overturned if a ClientGuid shared this way
// is seen in the wild.
func record(c vfs.Call, info vfs.ClientInfo, p entity.Principal) openstate.Client {
	if clientIsMachine(c) {
		p = entity.Principal{}
	}
	return openstate.Client{ClientRecord: entity.ClientRecord{
		Protocol: info.Protocol, Name: info.Name, Boot: info.Boot,
		Owner: p, Protect: info.Protect, Adapter: info.Adapter, Recovery: info.Recovery,
	}, Existing: info.Existing, HeldID: info.HeldID, From: c.Identity.Client}
}

func (fs *Filesystem) Propose(ctx context.Context, c vfs.Call, info vfs.ClientInfo) (vfs.Proposal, error) {
	ctx, done, err := fs.enter(ctx)
	if err != nil {
		return vfs.Proposal{}, err
	}
	defer done()
	who, err := fs.who(ctx, c, 0)
	if err != nil {
		return vfs.Proposal{}, err
	}
	cl := record(c, info, who.Principal)
	cl.Proved = c.Identity.Proof >= vfs.ProofTicket && c.Identity.Protection >= vfs.ProtectionIntegrity
	p, err := fs.clients.Propose(ctx, cl, c.Identity.Client)
	return p, openErr(err)
}

// Connect makes the client current in open state and registers cb as its
// Callbacks, replacing any this node held for it: who may connect a client
// is open state's to refuse, by the principal its record names. A client
// that recovers by reconnecting is connected at its first authenticated
// session on the node, which lists the node among its sessions, under the
// node's current epoch, until the Disconnect of its last session there. A
// call below a shared-secret proof never connects such a client, and is
// ErrInvalid: one that reconnects its opens must have proved who it is. So is
// a zero info.Recovery: the kind sticks for the record's life, and a client of
// none is never told of a lost shard, so it holds the shard's grace open for
// the whole period. A client that never recovers is one guest session's: it
// is listed as one that reconnects is, and its session's end closes its opens
// and drops its record. It answers the entry's Gen, zero for any other client.
//
// The adapter decides which session is a client's first and last on the
// node under a per-client step held only around that decision; the Gen
// orders the calls, so a session set up while the last one ends either lists
// the node again before the last Disconnect, which then removes nothing, or
// after it, listing the node anew. A re-list with no session behind it that
// lands after the last Disconnect lists the node too, at a Gen above the
// removed one, and the adapter, finding no session on its return, unlists
// the node with that Gen.
func (fs *Filesystem) Connect(ctx context.Context, c vfs.Call, info vfs.ClientInfo, cb vfs.Callbacks) (vfs.ClientID, uint64, error) {
	ctx, done, err := fs.enter(ctx)
	if err != nil {
		return 0, 0, err
	}
	defer done()
	// decision: a guest, who proved no one, gets a record of its own under
	// RecoverNever, since open state keeps no open under a client it does not
	// know and only a record's session closes its opens. Its adapter names the
	// record by the session, never by what the client sent, and open state
	// joins no other session to it while it lives. The exemption holds only
	// while such a client can neither reconnect an open nor hold a caching
	// grant or a durable open: withdraw it if it ever can. A null session
	// proved no one either and reads the same here, so refusing it a client
	// is the adapter's: it never sends a Connect for one.
	if cb == nil || info.Recovery == 0 || info.Recovery == entity.RecoverReconnect && c.Identity.Proof < vfs.ProofSecret {
		return 0, 0, vfs.ErrInvalid
	}
	who, err := fs.who(ctx, c, 0)
	if err != nil {
		return 0, 0, err
	}
	cl := record(c, info, who.Principal)
	cl.Proved = c.Identity.Proof >= vfs.ProofTicket && c.Identity.Protection >= vfs.ProtectionIntegrity
	id, gen, err := fs.clients.Connect(ctx, cl, info.Proposal)
	if err == nil {
		err = fs.reg.settled(ctx, id)
	}
	if err != nil {
		return 0, 0, openErr(err)
	}
	// An NFSv4.1 client that binds a back channel re-registers it, before
	// the reply. A Connect that binds none leaves a lost channel's mark set,
	// so the client is still told its path is down and offered no grant.
	if info.Recovery == vfs.RecoverStatus && info.BackChannel {
		rebind := openstate.Caller{Client: id, Principal: who.Principal}
		if err := fs.clients.Rebind(ctx, rebind, entity.NodeID{}); err != nil {
			return 0, 0, openErr(err)
		}
	}
	var host string
	if info.Recovery == entity.RecoverNotice {
		host = string(info.Name) // registered by name for its restart notice
	}
	fs.reg.register(id, host, cb)
	return id, gen, nil
}

// AddSession records a session of the client here.
func (fs *Filesystem) AddSession(ctx context.Context, c vfs.Call, cl vfs.ClientID, prev []byte, next []byte) (vfs.ClientRecord, error) {
	ctx, done, err := fs.enter(ctx)
	if err != nil {
		return vfs.ClientRecord{}, err
	}
	defer done()
	rec, err := fs.clients.AddSession(ctx, cl, entity.NodeID{}, prev, next)
	return rec, openErr(err)
}

// ClientByName reads the confirmed record under (p, name) through open
// state's table, never the store, and compares the call's mapped principal
// with its Owner there, as Propose does, except that it does not zero the
// principal for a machine call: no NFSv4 call is one. It proposes nothing and
// writes nothing.
func (fs *Filesystem) ClientByName(ctx context.Context, c vfs.Call, p vfs.Protocol, name []byte) (vfs.ClientRecord, bool, bool, error) {
	ctx, done, err := fs.enter(ctx)
	if err != nil {
		return vfs.ClientRecord{}, false, false, err
	}
	defer done()
	who, err := fs.who(ctx, c, 0)
	if err != nil {
		return vfs.ClientRecord{}, false, false, err
	}
	rec, found, same, err := fs.clients.ByName(ctx, p, name, who.Principal)
	return rec, found, same, openErr(err)
}

// Owns reads the record through open state's table and compares the call's
// mapped principal with its Owner there, as ClientByName does, but only for a
// record with Protect set: the NFSv4.1 SP4_MACH_CRED check.
func (fs *Filesystem) Owns(ctx context.Context, c vfs.Call, cl vfs.ClientID) (bool, error) {
	ctx, done, err := fs.enter(ctx)
	if err != nil {
		return false, err
	}
	defer done()
	who, err := fs.who(ctx, c, 0)
	if err != nil {
		return false, err
	}
	rec, err := fs.clients.Record(ctx, cl)
	if err != nil {
		return false, openErr(err)
	}
	return rec.Protect && rec.Owner == who.Principal, nil
}

// Lease is open state's client lease, as the node set it at its start.
func (fs *Filesystem) Lease(ctx context.Context) (time.Duration, error) {
	_, done, err := fs.enter(ctx)
	if err != nil {
		return 0, err
	}
	defer done()
	return fs.open.Lease(), nil
}

// ChannelDown marks cl's back channel lost when the record names this node
// as holding it, and changes nothing when it names another.
func (fs *Filesystem) ChannelDown(ctx context.Context, c vfs.Call, cl vfs.ClientID) error {
	ctx, done, err := fs.enter(ctx)
	if err != nil {
		return err
	}
	defer done()

	rec, err := fs.clients.Record(ctx, cl)
	if err != nil {
		return openErr(err)
	}
	// decision: the node is read here and Down written in a second call, so
	// a rebind through another node landing between them is marked down. One
	// node never rebinds elsewhere, so nothing lands there. Move the check
	// under open state's client step, beside the write, with the cluster.
	if rec.Reach.Callback != (entity.NodeID{}) {
		return nil
	}

	return openErr(fs.clients.ChannelDown(ctx, cl))
}

// Record reads the record of cl, changing nothing. A call with no session
// naming a client counts as that client's activity (RFC 17 §3.1), so a
// client whose request is refused after the read still keeps its lease.
func (fs *Filesystem) Record(ctx context.Context, c vfs.Call, cl vfs.ClientID) (vfs.ClientRecord, error) {
	ctx, done, err := fs.enter(ctx)
	if err != nil {
		return vfs.ClientRecord{}, err
	}
	defer done()
	if c.Session == (vfs.SessionRef{}) && c.Client != 0 {
		if err := fs.clients.Active(ctx, c.Client); err != nil {
			return vfs.ClientRecord{}, openErr(err)
		}
	}
	rec, err := fs.clients.Record(ctx, cl)
	return rec, openErr(err)
}

func (fs *Filesystem) Renew(ctx context.Context, c vfs.Call, cl vfs.ClientID) (vfs.ClientStatus, error) {
	ctx, done, err := fs.enter(ctx)
	if err != nil {
		return vfs.ClientStatus{}, err
	}
	defer done()
	st, err := fs.clients.Renew(ctx, cl)
	return st, openErr(err)
}

// Disconnect ends session sess of the client in open state as end says, and
// answers the newer Gen of an entry a later listing kept. A last session's
// end that leaves an SMB record holding nothing releases it there, and its
// Callbacks are then dropped here.
func (fs *Filesystem) Disconnect(ctx context.Context, c vfs.Call, cl vfs.ClientID, sess vfs.SessionRef, end vfs.SessionEnd) (uint64, error) {
	ctx, done, err := fs.enter(ctx)
	if err != nil {
		return 0, err
	}
	defer done()
	gen, err := fs.clients.Disconnect(ctx, cl, sess, end)
	if errors.Is(err, openstate.ErrStaleClient) && end.Last {
		// A repeat after the release, which the adapter counts as success: the
		// Callbacks a failed first call left go too.
		fs.reg.unregister(cl)
		return 0, openErr(err)
	}
	if err != nil || !end.Last || gen != 0 {
		return gen, openErr(err)
	}
	if _, err := fs.clients.Record(ctx, cl); errors.Is(err, openstate.ErrStaleClient) {
		fs.reg.unregister(cl)
	}
	return 0, nil
}

// Destroy deletes the client in open state, then its Callbacks here.
func (fs *Filesystem) Destroy(ctx context.Context, c vfs.Call, cl vfs.ClientID) error {
	ctx, done, err := fs.enter(ctx)
	if err != nil {
		return err
	}
	defer done()
	who, err := fs.who(ctx, c, cl)
	if err != nil {
		return err
	}
	if err := fs.clients.Destroy(ctx, who); err != nil {
		return openErr(err)
	}
	fs.reg.unregister(cl)
	return nil
}

func (fs *Filesystem) ReclaimComplete(ctx context.Context, c vfs.Call, cl vfs.ClientID, shown []vfs.GraceRef) error {
	ctx, done, err := fs.enter(ctx)
	if err != nil {
		return err
	}
	defer done()
	who, err := fs.whoFor(ctx, c, cl, true)
	if err != nil {
		return err
	}
	return openErr(fs.recovery.ReclaimComplete(ctx, who, shown))
}

func (fs *Filesystem) FreeState(ctx context.Context, c vfs.Call, cl vfs.ClientID, ref vfs.StateRef) error {
	ctx, done, err := fs.enter(ctx)
	if err != nil {
		return err
	}
	defer done()
	who, err := fs.whoFor(ctx, c, cl, true)
	if err != nil {
		return err
	}
	return openErr(fs.recovery.FreeState(ctx, who, ref))
}

func (fs *Filesystem) TestState(ctx context.Context, c vfs.Call, cl vfs.ClientID, refs []vfs.StateRef) []error {
	errs := make([]error, len(refs))
	ctx, done, err := fs.enter(ctx)
	if err == nil {
		defer done()
		var who openstate.Caller
		if who, err = fs.whoFor(ctx, c, cl, true); err == nil {
			for i, err := range fs.recovery.TestState(ctx, who, refs) {
				errs[i] = openErr(err)
			}
			return errs
		}
	}
	for i := range errs {
		errs[i] = err
	}
	return errs
}

func (fs *Filesystem) ReleaseLockOwner(ctx context.Context, c vfs.Call, cl vfs.ClientID, o vfs.LockOwner) error {
	ctx, done, err := fs.enter(ctx)
	if err != nil {
		return err
	}
	defer done()
	who, err := fs.who(ctx, c, cl)
	if err != nil {
		return err
	}
	return openErr(fs.lockState.ReleaseLockOwner(ctx, who, o))
}

// HostRestarted ends the host's record when it is held under a state other
// than the notice's, 0 included, as a reboot ends it, telling the client
// through its Revoked. It never adopts the state and writes nothing for a
// host with no record: the host's next lock creates one.
func (fs *Filesystem) HostRestarted(ctx context.Context, c vfs.Call, host []byte, state uint32) error {
	ctx, done, err := fs.enter(ctx)
	if err != nil {
		return err
	}
	defer done()
	return openErr(fs.clients.Restarted(ctx, entity.ProtocolNLM, host, entity.NSMBoot(state)))
}

// AckRecall answers a recall of g for the caller's client. A lease or an
// oplock is answered only by one of its openers' principals, never on the
// client alone: anyone else, a stranger presenting the machine's ClientGuid
// included, is StateError NotYours, and the recall stays in flight.
func (fs *Filesystem) AckRecall(ctx context.Context, c vfs.Call, g vfs.GrantID, to vfs.GrantKind) error {
	ctx, done, err := fs.enter(ctx)
	if err != nil {
		return err
	}
	defer done()
	opens, err := fs.grants.Openers(ctx, g)
	if err != nil {
		return openErr(err)
	}
	// decision: a grant no open is under, an NFSv4 delegation, is returned on
	// a session with no principal resolved: it is its client's, the session
	// proves the client, and open state refuses any other client NotYours, so
	// a client whose account was deleted or disabled can still let go of it
	// and of its client ID (among RFC 18 §3.7's exemptions from resolution,
	// with Renew, which a session's SEQUENCE in front of the return makes;
	// RFC 19 §3.1's return of a grant as a release). A return
	// grants no state and reads no data. A grant that covers opens is still
	// answered only by an opener, and a call on no session, judged by the
	// holder's principal, is still resolved, a disabled or deleted one
	// release-only (see released). Resolve here again if a
	// delegation ever carries anything but caching.
	who := openstate.Caller{Client: c.Client, Sessioned: c.Session != (vfs.SessionRef{}), ByHolder: c.ByHolder, Caps: c.Caps}
	if len(opens) == 0 && who.Sessioned {
		return openErr(fs.grants.AckRecall(ctx, who, g, to))
	}
	if who, err = fs.whoFor(ctx, c, c.Client, true); err != nil {
		return err
	}
	if c.Channel.Open != 0 {
		leave, err := fs.inChannel(ctx, c, who)
		if err != nil {
			return err
		}
		defer leave()
	}
	if len(opens) > 0 && !slices.ContainsFunc(opens, func(o openstate.Open) bool { return o.Principal == who.Principal }) {
		return &vfs.StateError{Kind: vfs.StateNotYours}
	}
	return openErr(fs.grants.AckRecall(ctx, who, g, to))
}
