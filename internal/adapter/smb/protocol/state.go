package protocol

import (
	"context"
	"encoding/binary"
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/gss"
	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// State is what a request's handler reads of its connection, session, tree
// and opens. The router sets it as each request's core.Request.State, and
// core carries it without reading it (RFC 20 §4.7).
//
// A related member of a compound shares the State of the member before it,
// so it reads the session, tree and open that member left. Every other
// request, a related member with no member before it included, gets a new
// one, which holds only its connection's Conn.
type State struct {
	Conn    *Conn    // its connection's, the same for every request on it
	Session *Session // nil until the request's session is resolved
	Tree    *Tree    // nil until its tree is resolved, and once the chain disconnects it
	Files   *FileIDs // the session's opens; nil with no session

	// Current is the chain's current open, nil where the chain has none. It
	// points at Slot, where the open is copied, so setting it allocates
	// nothing.
	Current *Open
	Slot    Open

	// Chained is whether the request the State is with is a related member
	// after another, whose FileId is the chain's and not the one it sends. The
	// router sets it for each member that shares the State.
	Chained bool

	// Charge is the CreditCharge of the request the State is with, which the
	// router sets for each member of a chain that shares the State.
	Charge uint16

	// OwnBody is whether the command's encoder writes the body of a reply whose
	// status is not success: its own response, or an ERROR response with data.
	// The handler sets it, and the header stage takes it as it encodes that
	// reply, to which it then adds no ERROR response.
	OwnBody bool

	// TreeMade is set with a Tree that a TREE_CONNECT earlier in the chain
	// made, which tells a related member naming that tree from one whose tree
	// is not the one its signature and encryption were checked against.
	TreeMade bool

	header *header // that of the request the State is with, set as Charge is
}

// Preauth is the hash of the sign-in a SESSION_SETUP is a leg of, that leg taken
// in, which the session's keys derive from on 3.1.1; zero before it.
func (s *State) Preauth() Preauth { return s.header.preauth }

// SessionID is the ID of the session the request names, or that of the member
// before a related one; 0 for none.
func (s *State) SessionID() uint64 { return s.header.session }

// Made names the session that the SESSION_SETUP s is with started, or goes on
// setting up: its reply and the related members after it are that session's. by
// signs the reply, nil until the session is set up and for one with no key. Nothing
// else reads the header while the handler runs, since a SESSION_SETUP is given no
// interim.
func (s *State) Made(session uint64, by *Signer) {
	v := s.header
	v.session, v.signer = session, by
	if by != nil && v.inChain() {
		v.conn.chained.add(v.h.MessageID(), by)
	}
}

// OfMachine reports whether the request's session shares the client record of the
// machine its client named, whose users' opens alone are granted caching. A guest's
// session and one of an all-zero ClientGuid have a record of their own, which no
// later session names (RFC 22 §4.4).
func (s *State) OfMachine() bool {
	return s.Session.Kind == SessionAuthenticated && s.Conn.Negotiated.Load().Client.GUID != [16]byte{}
}

// creditBytes is what one credit pays for, of a request or its answer (MS-SMB2
// 3.3.5.2.5).
const creditBytes = 64 << 10

// Pays reports whether the request's CreditCharge covers n bytes, the larger of
// what it carries and what it asks: a credit for each creditBytes or part of it,
// a charge of 0 covering one.
func (s *State) Pays(n uint64) bool { return n <= uint64(max(s.Charge, 1))*creditBytes }

// Conn is what one connection negotiated, shared by every State of its
// requests.
type Conn struct {
	// Negotiated is nil until the connection's SMB2 NEGOTIATE stores it,
	// once, whole. It never changes after, so the connection's requests, each
	// on a goroutine of its own, read it without a lock.
	Negotiated atomic.Pointer[Negotiated]

	// Sessions is the sessions the connection holds: nil holds none. It is
	// set, if at all, before the connection reads a request.
	Sessions *ConnSessions

	dialects []uint16 // those the operator's range admits, the highest first
	credits  credits

	// negotiating is set by the connection's first SMB2 NEGOTIATE, whatever
	// becomes of it. It is atomic since records are read at once, each chain on
	// a goroutine of its own. An SMB1 NEGOTIATE needs no mark: its message ID is
	// 0, which the window grants once, so it is the connection's first message
	// or closes it.
	//
	// decision: an SMB2 NEGOTIATE that was refused counts as the connection's
	// one, where MS-SMB2 3.3.5.4 lets another follow until a dialect is chosen:
	// RFC 22 §4.1 closes on any second one, and which of two runs first would
	// otherwise be a race. A client refused a dialect connects again. The close
	// also drops the replies a chain still holds, so a chain of two is answered
	// nothing, its first included. Overturned if a client is seen to send its
	// second offer on the connection, or in the chain, of the first.
	negotiating atomic.Bool
	chained     chained

	// preauth is nil until the reply to the NEGOTIATE that chose 3.1.1 is
	// about to be sent, and never changes after.
	preauth atomic.Pointer[Preauth]
}

// Preauth is the connection's preauthentication hash, which the hash of each
// session set up on it goes on from. It is zero on a dialect before 3.1.1, and
// on a 3.1.1 connection whose NEGOTIATE came later in a chain, which no session
// may be set up on: its hash would not cover the NEGOTIATE.
func (c *Conn) Preauth() Preauth {
	if p := c.preauth.Load(); p != nil {
		return *p
	}
	return Preauth{}
}

// dialect is the dialect the connection negotiated, 0 until it has.
func (c *Conn) dialect() uint16 {
	if n := c.Negotiated.Load(); n != nil {
		return n.dialect
	}
	return 0
}

// held is what the connection holds of session: nil where it holds no such
// session.
func (c *Conn) held(session uint64) *Held {
	if c.Sessions == nil {
		return nil
	}
	return c.Sessions.Held(session)
}

// OtherUsers is the principals of the sessions on the connection other than session:
// the users of one machine share its connection, so the CREATE of one joins the lease
// of another (RFC 22 §4.4).
//
// ponytail: it walks the connection's sessions at each CREATE that asks a lease. Keep
// the list as sessions join and leave if a host of many users shows the walk.
func (c *Conn) OtherUsers(session uint64) []vfs.Principal {
	if c.Sessions == nil {
		return nil
	}
	c.Sessions.mu.RLock()
	defer c.Sessions.mu.RUnlock()
	var users []vfs.Principal
	for _, id := range c.Sessions.carried {
		if id != session {
			users = append(users, c.Sessions.held[id].Session.Proof.Evidence.Principal)
		}
	}
	return users
}

// Negotiated is what a connection's NEGOTIATE settled: the capabilities a
// handler asks, never a dialect number (RFC 20 §4.9), and what the client said
// of itself.
type Negotiated struct {
	Caps   Caps
	Client Client

	dialect uint16 // the version the connection's messages are coded at
}

// Client is what a client's NEGOTIATE says of the client, which its
// VALIDATE_NEGOTIATE_INFO says again (MS-SMB2 2.2.31.4).
type Client struct {
	GUID         [16]byte
	SecurityMode uint16
	Capabilities uint32
	Dialects     []uint16 // in the order it offered them
}

// Equal reports whether c and o say the same, dialects in the same order.
func (c Client) Equal(o Client) bool {
	return c.GUID == o.GUID && c.SecurityMode == o.SecurityMode && c.Capabilities == o.Capabilities && slices.Equal(c.Dialects, o.Dialects)
}

// Caps is what a connection's dialect and negotiate contexts give it, which
// a handler asks in place of comparing dialects (RFC 20 §4.9).
type Caps struct {
	Signing      SigningAlg // HMAC-SHA256, AES-CMAC, AES-GMAC
	Encryption   Cipher     // none, AES-128/256-CCM/GCM
	Leases       LeaseKind  // none, file
	Durable      DurableKind
	Multichannel bool
	LargeMTU     bool
}

// SigningAlg is the algorithm a connection signs with.
type SigningAlg uint8

// Cipher is the cipher a connection encrypts with.
type Cipher uint8

// LeaseKind is the leases a connection grants.
type LeaseKind uint8

// DurableKind is the durable handles a connection grants.
type DurableKind uint8

// SessionKind is how a session was authenticated. Its zero value is none of
// the three, so a kind never set is not taken for an authenticated one.
type SessionKind uint8

const (
	SessionAuthenticated SessionKind = iota + 1 // a user's credentials
	SessionGuest                                // the guest account
	SessionNull                                 // anonymous, with no credentials
)

// Session is one session as a request's handlers read it: its ID and its
// kind. The caller's identity and session reference travel in the request's
// vfs.Call, so a guest and a null session, which carry the same identity, are
// told apart by Kind alone (RFC 22 §16.1). A Session never changes once a
// State holds it: a re-authentication publishes a new one, which carries the
// same Trees.
type Session struct {
	ID    uint64 // from 1, and never given out twice in a process
	Epoch uint64 // the node epoch it was started under, whatever the node's is since
	// Addr is the client's address on the connection the session was started on.
	// What it holds is charged for this address, whatever connection it is used on.
	Addr  netip.Addr
	Kind  SessionKind
	Trees *Trees
	// Proof is what its sign-in established, which each request's Identity is
	// built from. It holds no key.
	Proof *gss.Context
	// Client is its client's record at the service, zero while it has none.
	Client vfs.ClientID
}

// Ref names the session to the service, apart from one of the same ID that an
// earlier process of the node gave out (RFC 22 §4.3).
//
// decision: the node is zero, as open state counts a single node, whose ID of 16
// bytes a SessionRef's Node does not hold. Overturned by a second node, which
// widens it.
func (s *Session) Ref() vfs.SessionRef { return vfs.SessionRef{NodeEpoch: s.Epoch, ID: s.ID} }

// call is a call made as the session, from the client at from, on a request that
// came protected as p (RFC 22 §16.1).
func (s *Session) call(from netip.Addr, p vfs.Protection) (vfs.Call, error) {
	id, err := gss.Identity(s.Proof, from)
	if err != nil {
		return vfs.Call{}, err
	}
	id.Protection = p
	return vfs.Call{Identity: id, Session: s.Ref(), Client: s.Client, Caps: vfs.SMBCaps}, nil
}

// Name is what a client record of the session's own is named: node, the one it is
// on, the epoch and the ID, which no other session shares (RFC 22 §4.4). It is
// longer than a machine's name, so neither is taken for the other.
func (s *Session) Name(node [16]byte) []byte {
	return binary.BigEndian.AppendUint64(binary.BigEndian.AppendUint64(node[:], s.Epoch), s.ID)
}

// Tree is one tree connect: its ID, its share's ID, the share's root handle,
// the marks the adapter enforces on every request on it, and what of the
// share is fixed for its life. It keeps no vfs.ShareInfo, since an adapter
// caches no answer that can change past the request that read it (RFC 20 §2.2,
// RFC 22 §5.1). On IPC$ all but ID and Pipe are zero. A Tree never changes
// once a State holds it.
//
// decision: Name is kept though a share can be renamed, since it is only the
// label of the volume the client mounted, which its own path to the share
// names so until it connects again. Overturned if a client is found that
// expects the label to follow.
type Tree struct {
	ID           uint32
	Share        vfs.ShareID
	Root         vfs.Handle
	Pipe         bool         // the IPC$ endpoint of named pipes
	Encrypt      bool         // every later request on it must be encrypted
	Available    bool         // its share is continuously available
	Name         string       // the share's name when the tree was connected
	FileIDHigh   uint64       // the high half of the 128-bit ID of every file of the share
	Fold         vfs.FoldRule // how the share compares file names
	Names        vfs.NameRule // how SMB spells the share's file names
	MaxNameBytes int          // the longest file name the share stores
}

// Open is one entry of a session's table of opens: the FileId it was
// answered, the ID of the tree it was made or reconnected on, the service's
// open, the access that open was granted, with MAXIMUM_ALLOWED and the generic
// rights resolved, its oplock, zero with none, the key of the lease it was asked
// under, granted or not, zero for none, the CreateAction its CREATE was answered,
// whether it was made with FILE_WRITE_THROUGH, which makes every WRITE on it stable
// (RFC 22 §9.4), whether it is persistent, whether its LOCKs are told from their
// replays, as those of a durable v2 or persistent open are (RFC 22 §6.5), and the
// order of its LOCKs and what a directory's is told of its changes, which Add sets,
// the second nil on any other. A named pipe has no service open: its Ref is zero.
type Open struct {
	ID           wire.FileID
	Tree         uint32
	Ref          vfs.OpenRef
	Oplock       vfs.GrantID
	Lease        vfs.LeaseKey
	Access       vfs.Access
	Action       uint32
	WriteThrough bool
	Persistent   bool // which keeps WriteThrough set (RFC 22 §9.4)
	LockReplay   bool
	Locks        *OpenLocks
	Watch        *OpenWatch
	// Path is the path the CREATE, or a rename through the open since, named, as
	// its client spelled it: relative to the share, with no backslash before it,
	// and empty for the share's root.
	Path string
	// NextEA is how many of the file's extended attributes the open's scan of
	// them has answered (MS-SMB2 3.3.5.20.1's CurrentEaIndex, from 0).
	NextEA int
	// Position and SequentialOnly are what the client said of its reads, kept to
	// answer its own queries (MS-FSA 2.1.5.15.8, 2.1.5.15.10).
	Position       uint64
	SequentialOnly bool
	// Directory and Symlink are the type of the open's file, which never changes.
	Directory, Symlink bool
	// Listing is a directory's enumeration, which Add makes.
	Listing *Listing

	cost *resources.Reservation // what Path is charged, one for every copy; nil: nothing
}

// Close has o begin to close: what waits on it is answered, its LOCK and its
// CHANGE_NOTIFYs, and its watch taken back from the service. One that comes later finds
// it closed.
func (o Open) Close(ctx context.Context) {
	o.Locks.Close(ctx)
	if o.Watch != nil {
		o.Watch.Close(ctx)
	}
}

// Ended is Close of an open that has ended at the service, with all it held: a LOCK
// that waits is answered lock, and the service asked nothing.
func (o Open) Ended(lock error) {
	o.Locks.Ended(lock)
	if o.Watch != nil {
		o.Watch.Ended()
	}
}

// LockOwner is the owner of the byte-range locks client takes through o: the
// open, named by its OpenID, whose locks stack and are mandatory (RFC 22 §7).
func (o Open) LockOwner(client vfs.ClientID) vfs.LockOwner {
	return vfs.LockOwner{Client: client, Name: binary.BigEndian.AppendUint64(nil, uint64(o.Ref.Open)), Stack: true}
}

// Release gives back what Reserve charged o. The table does so for an open in
// it, so only an open that entered none is released by its maker.
func (o Open) Release() {
	if o.cost != nil {
		o.cost.Release()
	}
}

// FileIDs is one session's table of opens, keyed by a FileId's volatile half
// (RFC 20 §2.2), and the set of the session's connected trees. Its zero value
// is an empty table. It is safe for concurrent use, and its lock is held for
// the table's own work and Change's function, never across a service call (RFC
// 20 §6.9). Trees takes it under its own lock, so nothing here may call into
// Trees.
//
// decision: one table serves the whole session, and an entry carries its tree,
// so another tree's FileId is told from its own by a comparison and a copy may
// name a source on another tree. Overturned if a mutex profile shows a
// session's requests waiting for it.
type FileIDs struct {
	pool   *resources.Budget // NewTrees sets it; a table with none charges nothing
	client netip.Addr        // whom pool is charged for, set with it

	mu    sync.Mutex
	last  uint64 // the volatile half issued last; 0 before the first
	opens map[uint64]Open
	trees map[uint32]struct{}
	on    map[*core.Conn]func() // the connections that carry the session, each with the release of its Keep, nil while it is not kept
}

// carriedBy says that c carries the session, until it closes and leftBy says so.
func (f *FileIDs) carriedBy(c *core.Conn) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.on == nil {
		f.on = map[*core.Conn]func(){}
	}
	f.on[c] = nil
	f.keep()
}

// leftBy forgets c, which is closing, where the session may go on without it.
func (f *FileIDs) leftBy(c *core.Conn) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.on, c)
}

// keep keeps the session's connections from the idle timeout while the table holds an
// open, and lets them go with the last one (RFC 20 §6.4). The caller holds the lock.
func (f *FileIDs) keep() {
	for c, release := range f.on {
		switch {
		case release == nil && len(f.opens) > 0:
			f.on[c] = c.Keep()
		case release != nil && len(f.opens) == 0:
			release()
			f.on[c] = nil
		}
	}
}

// Reserve is the open a CREATE of path is about to make, or a rename to path to
// change, of which only Path is set, once the path is charged to the
// connection-state pool (RFC 24 §4.5): a client chooses it, up to 64 KiB of
// UTF-16, which is up to 96 KiB of the UTF-8 it is kept and charged as. A pool
// with no room is a vfs.Delay of DelayResources, so a CREATE is refused before
// it opens anything.
func (f *FileIDs) Reserve(path string) (Open, error) {
	if f.pool == nil || path == "" {
		return Open{Path: path}, nil
	}
	cost, err := f.pool.ReserveFor(f.client, int64(len(path)))
	if err != nil {
		return Open{}, fmt.Errorf("%w: an open's path: %v", &vfs.Delay{Cause: vfs.DelayResources}, err)
	}
	return Open{Path: path, cost: &cost}, nil
}

// Add enters open, with no LOCK or watch yet, stores the FileId it issues in the
// entry's ID and answers it. The persistent half is vfs.EncodeFileID's of the open's shard and
// OpenID, whose refusal Add answers: a named pipe's zero Ref is refused so. An
// open of a tree not in the set, one disconnected while the open was being
// made, is core.ErrNoTree. A refusal enters nothing, and leaves the caller to
// release open.
//
// decision: the volatile half counts up from 1 and none is issued twice in a
// session, so a stale FileId, or one a held request still names, never reaches
// another open. It is never 0, nor the all-ones a related member sends for the
// file of the member before it (MS-SMB2 3.2.4.1.4): a session that made an
// open each nanosecond would take five centuries to count that far.
// Overturned if a client is found that needs small or reused IDs.
func (f *FileIDs) Add(open Open) (wire.FileID, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.trees[open.Tree]; !ok {
		return wire.FileID{}, core.ErrNoTree
	}
	ref := open.Ref
	ref.State = vfs.StateRef{Shard: ref.State.Shard} // all a FileId has room for
	persistent, err := vfs.EncodeFileID(ref)
	if err != nil {
		return wire.FileID{}, err
	}
	f.last++
	open.ID = wire.FileID{Persistent: persistent, Volatile: f.last}
	open.Locks = new(OpenLocks)
	if open.Directory {
		open.Watch, open.Listing = new(OpenWatch), newListing()
	}
	if f.opens == nil {
		f.opens = map[uint64]Open{}
	}
	f.opens[f.last] = open
	f.keep()
	return open.ID, nil
}

// find is id's open, comparing both halves of id. The caller holds the lock.
func (f *FileIDs) find(id wire.FileID) (Open, bool) {
	o, ok := f.opens[id.Volatile]
	if !ok || o.ID != id {
		return Open{}, false
	}
	return o, true
}

// findOn is find for an open of tree alone.
func (f *FileIDs) findOn(tree uint32, id wire.FileID) (Open, bool) {
	o, ok := f.find(id)
	if !ok || o.Tree != tree {
		return Open{}, false
	}
	return o, true
}

// Get answers a copy of id's open on tree, comparing both halves of id: false
// for an open of another tree.
func (f *FileIDs) Get(tree uint32, id wire.FileID) (Open, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.findOn(tree, id)
}

// GetAcrossTrees finds id's open on any tree of the session, comparing both
// halves of id, for the source of a copy or clone and the acknowledgement of an
// oplock's break alone.
func (f *FileIDs) GetAcrossTrees(id wire.FileID) (Open, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.find(id)
}

// Opened is the entry on tree of the service's open id, for a replay of the CREATE
// that made it.
//
// ponytail: it walks as oplocked does, which a replay alone asks.
func (f *FileIDs) Opened(tree uint32, id vfs.OpenID) (Open, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, o := range f.opens {
		if o.Tree == tree && o.Ref.Open == id {
			return o, true
		}
	}
	return Open{}, false
}

// oplocked is the FileId of the open whose oplock g is: false for one not in the
// table.
//
// ponytail: it walks every open of the session. Index the opens by oplock when a
// profile shows a break holding the lock.
func (f *FileIDs) oplocked(g vfs.GrantID) (Open, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, o := range f.opens {
		if o.Oplock == g {
			return o, true
		}
	}
	return Open{}, false
}

// leased reports whether an open in the table asked for the lease under key.
//
// ponytail: it walks as oplocked does.
func (f *FileIDs) leased(key vfs.LeaseKey) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, o := range f.opens {
		if o.Lease == key {
			return true
		}
	}
	return false
}

// Change has change alter the entry Get finds, and reports whether there was
// one. change runs under the table's lock: it sets fields and calls nothing
// that waits or reaches the table, and it leaves ID, Tree, Ref and Path alone.
//
// ponytail: only Renamed sets Path, for the open a rename came through, so a file
// renamed through another open, over NFS or with a directory above it is queried
// under its old name. Ask the service for a file's path once it answers one.
func (f *FileIDs) Change(tree uint32, id wire.FileID, change func(*Open)) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	o, ok := f.findOn(tree, id)
	if ok {
		change(&o)
		f.opens[id.Volatile] = o
	}
	return ok
}

// Renamed gives the open Get finds the path of moved, which Reserve answered for
// the path a rename through that open took, and its charge in place of the old
// one's, and reports whether it did. Where there is none, or the session has
// ended and given back its charges, moved is the caller's to release.
func (f *FileIDs) Renamed(tree uint32, id wire.FileID, moved Open) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	o, ok := f.findOn(tree, id)
	if !ok || f.trees == nil {
		return false
	}
	o.Release()
	o.Path, o.cost = moved.Path, moved.cost
	f.opens[id.Volatile] = o
	return true
}

// Remove drops id's open, comparing both halves of id. It takes no tree, so
// a CLOSE finds the open on its own tree with Get first.
func (f *FileIDs) Remove(id wire.FileID) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.find(id); ok {
		f.remove(id.Volatile)
	}
}

// remove takes the entry v out and gives back what its path is charged. The caller
// holds the lock.
func (f *FileIDs) remove(v uint64) {
	o := f.opens[v]
	o.Release()
	delete(f.opens, v)
	f.keep()
}

// end gives back what the opens' paths are charged, lets the session's
// connections go and refuses every later Add, once the session has ended. The
// opens stay for the requests still running on them.
func (f *FileIDs) end() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.trees = nil
	for _, o := range f.opens {
		o.Release()
	}
	for _, release := range f.on {
		if release != nil {
			release()
		}
	}
}

// close has every open of the table begin to close, as Open.Close does, once end lets
// no other enter.
func (f *FileIDs) close(ctx context.Context) {
	f.mu.Lock()
	opens := slices.Collect(maps.Values(f.opens))
	f.mu.Unlock()
	for _, o := range opens {
		o.Close(ctx)
	}
}

// AddTree enters a connected tree in the set, whose opens Add then takes.
func (f *FileIDs) AddTree(tree uint32) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.trees == nil {
		f.trees = map[uint32]struct{}{}
	}
	f.trees[tree] = struct{}{}
}

// HasTree reports whether tree is still in the set, as it is until it ends.
func (f *FileIDs) HasTree(tree uint32) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.trees[tree]
	return ok
}

// RemoveTree drops tree from the set and its opens from the table, in one lock
// hold, and answers those opens for the caller to close. No open of the tree
// enters after it, and of two callers one alone is given each open.
//
// ponytail: it walks every open of the session. Index the opens by tree when a
// profile shows a disconnect holding the lock.
func (f *FileIDs) RemoveTree(tree uint32) []Open {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.trees, tree)
	var opens []Open
	for v, o := range f.opens {
		if o.Tree == tree {
			opens = append(opens, o)
			f.remove(v)
		}
	}
	return opens
}
