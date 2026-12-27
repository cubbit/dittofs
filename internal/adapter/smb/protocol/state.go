package protocol

import (
	"errors"
	"sync/atomic"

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

	// TreeMade is set with a Tree that a TREE_CONNECT earlier in the chain
	// made, which tells a related member naming that tree from one whose tree
	// is not the one its signature and encryption were checked against.
	TreeMade bool
}

// Conn is what one connection negotiated, shared by every State of its
// requests.
type Conn struct {
	// Negotiated is nil until the connection's SMB2 NEGOTIATE stores it,
	// once, whole. It never changes after, so the connection's requests, each
	// on a goroutine of its own, read it without a lock.
	Negotiated atomic.Pointer[Negotiated]

	dialects []uint16 // those the operator's range admits, the highest first
	credits  credits
}

// dialect is the dialect the connection negotiated, 0 until it has.
func (c *Conn) dialect() uint16 {
	if n := c.Negotiated.Load(); n != nil {
		return n.dialect
	}
	return 0
}

// Negotiated is what a connection's NEGOTIATE settled: the capabilities a
// handler asks, never a dialect number (RFC 20 §4.9), and the client's GUID.
type Negotiated struct {
	Caps       Caps
	ClientGuid [16]byte

	dialect uint16 // the version the connection's messages are coded at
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
	ID    uint64
	Kind  SessionKind
	Trees *Trees
}

// Tree is one tree connect: its ID, its share's ID, the share's root handle,
// the marks the adapter enforces on every request on it, and what of the
// share is fixed for its life. It keeps no vfs.ShareInfo, since an adapter
// caches no answer that can change past the request that read it (RFC 20 §2.2,
// RFC 22 §5.1). On IPC$ all but ID and Pipe are zero. A Tree never changes
// once a State holds it.
type Tree struct {
	ID         uint32
	Share      vfs.ShareID
	Root       vfs.Handle
	Pipe       bool         // the IPC$ endpoint of named pipes
	Encrypt    bool         // every later request on it must be encrypted
	Available  bool         // its share is continuously available
	FileIDHigh uint64       // the high half of the 128-bit ID of every file of the share
	Fold       vfs.FoldRule // how the share compares file names
	Names      vfs.NameRule // how SMB spells the share's file names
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
