package protocol

import (
	"encoding/binary"
	"errors"
	"slices"
	"sync/atomic"

	"github.com/cubbit/dittofs/internal/adapter/gss"
	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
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

	// Charge is the CreditCharge of the request the State is with, which the
	// router sets for each member of a chain that shares the State.
	Charge uint16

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
// signs the reply, nil until the session is set up and for one with no key.
func (s *State) Made(session uint64, by *Signer) {
	v := s.header
	v.made.Store(&made{session, by})
	if by != nil && v.inChain() {
		v.conn.chained.add(v.h.MessageID(), by)
	}
}

// Pays reports whether the request's CreditCharge covers n bytes, the larger of
// what it carries and what it asks: a credit for each 64 KiB or part of it, a
// charge of 0 covering one (MS-SMB2 3.3.5.2.5).
func (s *State) Pays(n uint64) bool { return n <= uint64(max(s.Charge, 1))<<16 }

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
	chained  chained

	// preauth is nil until the reply to the NEGOTIATE that chose 3.1.1 is
	// about to be sent, and never changes after.
	preauth atomic.Pointer[Preauth]
}

// Preauth is the connection's preauthentication hash, which the hash of each
// session set up on it goes on from; zero on a dialect before 3.1.1.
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
// State holds it: a re-authentication publishes a new one, with the same Trees.
type Session struct {
	ID    uint64 // from 1, and never given out twice in a process
	Epoch uint64 // the node epoch it was started under, whatever the node's is since
	Kind  SessionKind
	// Trees finds the session's connected trees: nil has none. It is safe for
	// concurrent use.
	Trees interface {
		// Get is the tree of this ID, nil once it is disconnected.
		Get(id uint32) *Tree
	}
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

// Name is what a client record of the session's own is named: node, the one it is
// on, the epoch and the ID, which no other session shares (RFC 22 §4.4). It is
// longer than a machine's name, so neither is taken for the other.
func (s *Session) Name(node [16]byte) []byte {
	return binary.BigEndian.AppendUint64(binary.BigEndian.AppendUint64(node[:], s.Epoch), s.ID)
}

// Tree is one tree connect: its ID, its share's ID, the share's root handle
// and the marks the adapter enforces on every request on it. It keeps no
// vfs.ShareInfo, since an adapter caches nothing the service returned past
// the request that read it (RFC 20 §2.2, RFC 22 §5.1). A Tree never changes
// once a State holds it.
type Tree struct {
	ID        uint32
	Share     vfs.ShareID
	Root      vfs.Handle
	Pipe      bool // the IPC$ endpoint of named pipes
	Encrypt   bool // every later request on it must be encrypted
	Available bool // its share is continuously available
}

// Open is one entry of a session's table of opens: the FileId it was
// answered, the ID of the tree it was made or reconnected on, the service's
// open and whether it was made with FILE_WRITE_THROUGH, which makes every
// WRITE on it stable (RFC 22 §9.4). A named pipe has no service open: its Ref
// is zero.
type Open struct {
	ID           wire.FileID
	Tree         uint32
	Ref          vfs.OpenRef
	WriteThrough bool
}

// errNoOpens refuses every open: the table keeps none yet.
var errNoOpens = errors.New("smb: the session's table keeps no open")

// FileIDs is one session's table of opens, keyed by a FileId's volatile half
// (RFC 20 §2.2), and the set of the session's connected trees. It is safe
// for concurrent use (RFC 20 §4.7).
//
// It keeps nothing yet: Add refuses every open, Get and GetAcrossTrees find
// none, and Remove and AddTree do nothing. Each method's comment is what it
// does once the table keeps opens.
type FileIDs struct{}

// Add enters open, stores the FileId it issues in the entry's ID and answers
// it. The persistent half is vfs.EncodeFileID's, whose refusal Add answers,
// or 0 for a named pipe, which has no service open. The volatile half is
// never 0, which with a pipe's persistent half would make an all-zero FileId,
// nor all-ones, which a related member sends for the file of the member
// before it (MS-SMB2 3.2.4.1.4). An open of a tree not in the set, one
// disconnected while the open was being made, is core.ErrNoTree.
func (*FileIDs) Add(open Open) (wire.FileID, error) { return wire.FileID{}, errNoOpens }

// Get finds id's open on tree, comparing both halves of id: false for an
// open of another tree.
func (*FileIDs) Get(tree uint32, id wire.FileID) (Open, bool) { return Open{}, false }

// GetAcrossTrees finds id's open on any tree of the session, comparing both
// halves of id, for the source of a copy or clone alone: false for a named
// pipe.
func (*FileIDs) GetAcrossTrees(id wire.FileID) (Open, bool) { return Open{}, false }

// Remove drops id's open, comparing both halves of id. It takes no tree, so
// a CLOSE finds the open on its own tree with Get first.
func (*FileIDs) Remove(id wire.FileID) {}

// AddTree enters a connected tree in the set, whose opens Add then takes.
func (*FileIDs) AddTree(tree uint32) {}
