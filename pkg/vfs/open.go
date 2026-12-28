package vfs

import "time"

// Disposition is what an open does when the name does or does not exist.
type Disposition uint8

const (
	OpenExisting      Disposition = iota + 1 // open it; refused if it does not exist
	CreateNew                                // create it; refused if it exists, but a matching Create.Verifier answers the file (RFC 7 §2.10)
	OpenOrCreate                             // open it, or create it
	Overwrite                                // open and truncate it; refused if it does not exist
	OverwriteOrCreate                        // open and truncate it, or create it
	Supersede                                // replace it, or create it
)

// MaximumAllowed is an open's maximal flag, SMB's MAXIMUM_ALLOWED: beside
// the rights Access names, the open is granted every right the caller holds
// on the file, delete through the directory it resolved through included,
// and refused only when it holds none or lacks one it named.
const MaximumAllowed Access = 0x02000000

// OpenRequest is what an open asks for. It names the file by Dir and Name, the
// directory the path resolved through and the entry in it, or, with no Name,
// by H.
//
// A reconnect matches the open Reconnect names on the call's client, the share
// Dir or H lies in, CreateID and Lease; anything else is refused as an open
// that does not exist. With Adopt, an open under no lease matches whichever
// client holds it, and moves to the call's with its oplock and locks, unless
// that client holds an open under the same CreateID. One that matches is
// ErrInvalid when the open is under a lease and Name, compared under the
// share's fold rule, is not the name the file now has, unless the open is
// delete on close or that name is gone; then ErrAccess when the caller is not
// the open's principal. A refusal leaves the open as it was. What else the
// request asks is ignored.
//
// An open of a directory is granted no caching grant and no durability,
// whatever it asks: its session's end closes it, and no reconnect finds it.
//
// RegularOnly, DirectoryOnly and NonDirectory state the type opened: any other
// is refused a TypeError, before the caller's rights and the deny modes held,
// though a CreateNew of a name that exists is ErrExist first. RefuseSymlink is
// judged before them and that ErrExist. DirectoryOnly beside another of the
// three, or an open that may create a file of a type it refuses, a link under
// RefuseSymlink included, is ErrInvalid before any lookup.
type OpenRequest struct {
	Dir         Handle
	Name        []byte
	H           Handle
	Stream      []byte // the name of the file's named stream to open; empty: the file itself
	Disposition Disposition
	Create      CreateArgs // the object a create makes; an overwrite takes its Xattrs, and its markers under OverwriteMarkers

	Access, Deny  Access
	DeleteOnClose bool
	Backup        bool // backup or restore intent: privileged when the caller is, else an ordinary open
	RegularOnly   bool // open a regular file alone: a directory is ErrIsDir, any other ErrInvalid
	DirectoryOnly bool // open a directory alone: any other is ErrNotDir
	NonDirectory  bool // open anything but a directory, a symbolic link too: a directory is ErrIsDir
	RefuseSymlink bool // refuse a symbolic link: ErrInvalid, a TypeError with Symlink set, the only ErrInvalid of the open that has it, with the link's File in the result

	// OverwriteMarkers has an open that overwrites a file replace its hidden,
	// system, archive and read-only markers with Create.Attrs's, asking write
	// attributes beside write data; a hidden or system file is ErrAccess
	// unless Create.Attrs has the same marker.
	OverwriteMarkers bool

	Want   GrantKind   // the caching grant asked for; GrantNone: none
	Lease  LeaseKey    // the lease to cover the open; zero: none
	Parent LeaseKey    // a v2 lease request's parent key
	Epoch  *uint16     // a v2 lease request's epoch; nil: a v1 lease or an oplock
	Conn   []Principal // SMB, with Lease: the principals of the other sessions signed in on the open's connection; one among the lease's openers lets the caller join it

	Durability Durability    // asked for; durable is granted only under handle caching, and none on a directory
	Timeout    time.Duration // a durable or persistent open's: how long it is kept once its session ends
	CreateID   [16]byte      // the create's own ID, which a reconnect or a replay names; zero: none
	Instance   AppInstance   // zero: none
	Replay     bool          // a create marked as a replay: one whose CreateID names an open its client holds answers that open and changes nothing
	Reconnect  *OpenRef      // a durable reconnect: the open its FileId names, as DecodeFileID reads it; nil: a new open
	Adopt      bool          // a reconnect may move another client's open to the call's client: one a later session can come back as
	Reclaim    bool          // an open the client held before its shard lost its state
	Snapshot   []byte        // the snapshot opened; nil: the live file

	WriteThrough bool // every write through the open is stable, until SetAttr changes it; ignored by a replay and a reconnect

	Owner LockOwner // the owner of opens; zero where the protocol has none
	Seqs  Seqs
}

// OpenResult is what an open answers. Granted is the access stored with the
// open, a maximal request's resolved to rights and never MaximumAllowed: a
// reconnect and a replay answer it as stored, whatever the file's ACL became,
// while MaximalAccess is what the caller could be granted now, on the file as
// the open leaves it: read-only, it holds no write data, though Granted may.
// Durability is what the open holds as it is answered, on a reconnect and a
// replay too: none, with no Timeout, for a durable open under no handle
// caching. WriteThrough is the open's as it is answered, always set for a
// persistent one. Dir is the parent's WCC when it created. A refused open
// answers none of it, but for the File of the link RefuseSymlink refused.
type OpenResult struct {
	Ref           OpenRef
	File          File
	Granted       Access
	MaximalAccess Access
	Grant         *CachingGrant // nil: none
	Durability    Durability
	Timeout       time.Duration // how long a durable or persistent open is kept once its session ends; zero: neither
	WriteThrough  bool
	Confirm       bool // the owner must ConfirmOpen before any other request
	Created       bool
	Replayed      bool // a create marked as a replay, answered with the open its first run made
	Dir           *WCC
}

// Anonymous is the anonymous open of h: I/O with no open.
func Anonymous(h Handle) OpenRef { return OpenRef{Kind: RefAnonymous, Handle: h} }

// Delegated is I/O under delegation g on h.
func Delegated(g GrantID, h Handle) OpenRef {
	return OpenRef{
		Kind:   RefDelegated,
		State:  StateRef{Type: StateGrant, Shard: g.Shard, Instance: g.Instance, Token: g.Token},
		Handle: h,
	}
}
