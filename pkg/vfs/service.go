package vfs

import (
	"context"
	"net/netip"
	"time"
	"unicode"
)

// Service is the filesystem service: every operation any protocol needs, one
// interface per area. An adapter is handed the whole Service; a component
// that needs one area takes that area's interface.
//
// Every method that acts for a caller takes it as a Call: the Identity the
// adapter proved, beside the client, session and channel it came on. A call
// naming no open leaves its Client unused. Every mutating method returns the
// attributes its reply needs, so no handler follows a mutation with a
// GetAttr. Every open-state call is refused StateError NotYours for an
// ID, or state reached through one, that the call's client or principal does
// not hold; a delegation is held by its client alone, and lends no access.
type Service interface {
	Clients
	Names
	Attributes
	Data
	Locking
	Shares
	Principals
}

// Clients is client records and leases. A call naming no share is mapped
// under the installation's defaults, never a share's. The record a call acts
// on is the ClientID it names; c.Client is the client the call came on, zero
// until Connect has answered one.
type Clients interface {
	// Propose is a two-step client's first call; it changes no state and is
	// held by the node that answered it. A name another principal holds, or
	// a protected one the call does not prove the machine credential for, is
	// StateError ClientInUse while the record's client holds state; one
	// holding none is proposed as a new owner's, under a new client ID (RFC
	// 8881 §2.4.3, RFC 7530 §9.1.2): a status client's proposal ends the old
	// one at once, a refusal client's confirm ends it.
	Propose(ctx context.Context, c Call, info ClientInfo) (Proposal, error)
	// Connect registers info, confirming info.Proposal where set, with cb as
	// the client's one Callbacks, the latest Connect's replacing any earlier.
	// Again on another node it moves them there; for an NFSv4 client, refused
	// StateError ClientInUse for any principal but the client's own, and for
	// its own when the record is protected and the call does not prove the
	// machine credential, a confirm only while the record's client holds
	// state, as Propose. An SMB client is connected once per node, at its first authenticated session
	// there, whatever its principal, never by a null one, and by a guest one
	// only as a client of its own whose Recovery is never, and
	// again at each new node epoch while the node holds a session of it:
	// that lists the node in the record's sessions and answers the entry's
	// Gen, which the last session's Disconnect passes back; any other
	// client's is zero. Each time it answers a Gen, a re-list's included,
	// the adapter decides again under its per-client step, and if the node
	// then holds no session of the client, its last having ended or the
	// setup's connection having dropped while the call ran, it sends
	// Disconnect with Last and that Gen itself.
	//
	// A client whose Recovery is notice, an NLM host's, connected under a
	// zero Boot gets its name's current record, created under 0 unless
	// info.Existing is set, then ErrNotFound; one held under Boot 0 takes
	// the first nonzero Boot it is connected with, with no reboot, while any
	// other change of Boot is a reboot; a Connect that keeps such a record
	// writes the nonempty Adapter bytes it carries.
	//
	// A two-step client's (Recovery status or refusal) Connect with no
	// Proposal never creates a record or reboots one: it rebinds info.HeldID,
	// answers StateError StaleClient when the name has no record, or its
	// record is lapsed or holds another ID or Boot, and ErrInvalid when
	// HeldID is zero.
	//
	// The Connect of a client whose Recovery is status, an NFSv4.1 one's,
	// that sets info.BackChannel also re-registers its back channel at this
	// node, which clears a lost channel's mark (ChannelDown). One that binds
	// no back channel leaves the mark set.
	Connect(ctx context.Context, c Call, info ClientInfo, cb Callbacks) (ClientID, uint64, error)
	// AddSession records this node's session, listing the node in the
	// record's sessions with its entry's Gen raised, and writes next as the
	// record's adapter bytes if they still equal prev; otherwise it writes
	// nothing and answers StateError RecordChanged with the current record.
	// On its success the adapter reads its node's entry's Gen from the
	// record answered and decides again, as after Connect: if the node then
	// holds no session of the client, it sends Disconnect with Last and that
	// Gen.
	AddSession(ctx context.Context, c Call, cl ClientID, prev, next []byte) (ClientRecord, error)
	// Record is the record as written, its adapter bytes included.
	Record(ctx context.Context, c Call, cl ClientID) (ClientRecord, error)
	// ClientByName is the confirmed record held under (p, name), found false
	// when there is none, a name only a proposal holds counting as none.
	// sameOwner is whether the call's mapped principal is the record's Owner,
	// or the record has none; the record comes back either way, so the caller
	// reads its verifier and Protect before it answers a principal. Where
	// sameOwner is false or the record is protected, rec.HoldsState is
	// whether its client holds state, which alone keeps the name from such a
	// caller (Propose). It makes no proposal and changes nothing.
	ClientByName(ctx context.Context, c Call, p Protocol, name []byte) (rec ClientRecord, found, sameOwner bool, err error)
	// Owns is whether cl's record has Protect set and the call's mapped
	// principal is its Owner: NFSv4.1's SP4_MACH_CRED check, which the
	// adapter makes after its own check of the call's proof, before each
	// operation the client's state protection names. A record ended or gone
	// answers StateError StaleClient. It changes nothing.
	Owns(ctx context.Context, c Call, cl ClientID) (bool, error)
	// ChannelDown is sent by the node holding cl's back channel when that
	// connection goes: it sets the record's Reach.Down if its
	// Reach.Callback names this node, and changes nothing otherwise. cl is
	// offered no grant until a Connect re-registers the channel. A record
	// released answers StateError StaleClient.
	ChannelDown(ctx context.Context, c Call, cl ClientID) error
	Renew(ctx context.Context, c Call, cl ClientID) (ClientStatus, error)
	// Disconnect ends one session of client cl as end says: SMB LOGOFF or
	// a failed re-authentication's teardown with Logoff, closing every open
	// of the session; the end of its last channel without, keeping its
	// durable opens for their Timeout; NFSv4.1 DESTROY_SESSION, which
	// closes no open, with Last only. Its closes run as a Close's do:
	// locks released, waiters served, delete-on-close and orphaned content
	// released. Last marks this node's last session of cl: once the closes
	// have run, it removes the node from the record's sessions in the same
	// call if the entry's Gen is still end.Gen, so a Destroy is no longer
	// refused for it. A listing since keeps the node listed, and Disconnect
	// answers that entry's newer Gen; it answers zero once the entry is
	// gone, and StateError StaleClient once the record is released.
	//
	// The adapter decides first and last under a per-client step of its own,
	// held only around that decision and never across this call or Connect.
	// On a non-zero Gen it stores that Gen and decides again under its step,
	// repeating the Disconnect with it if the node still holds no session of
	// the client, and stopping otherwise. An error leaves the node listed:
	// the adapter repeats the call until it succeeds, and a repeat finds the
	// closed opens gone and closes nothing twice; StaleClient, a repeat's
	// answer once the record is released, it counts as success.
	Disconnect(ctx context.Context, c Call, cl ClientID, s SessionRef, end SessionEnd) (uint64, error)
	// Destroy ends a client holding no state, StateError ClientBusy
	// otherwise; a revoked reference is not state it holds.
	Destroy(ctx context.Context, c Call, cl ClientID) error
	// ReclaimComplete ends only the grace instances shown, as Renew reported
	// them.
	ReclaimComplete(ctx context.Context, c Call, cl ClientID, shown []GraceRef) error
	// FreeState frees a revoked reference, or a lock state holding no locks;
	// a zero cl with c.ByHolder frees it for the reference's holder.
	FreeState(ctx context.Context, c Call, cl ClientID, s StateRef) error
	// TestState answers one error per reference, in order, changing nothing.
	TestState(ctx context.Context, c Call, cl ClientID, s []StateRef) []error
	// ReleaseLockOwner is StateError LocksHeld while o holds a lock.
	ReleaseLockOwner(ctx context.Context, c Call, cl ClientID, o LockOwner) error
	// HostRestarted is an NSM notice, or an NLM FREE_ALL: it ends the host's
	// record when its Boot differs from state, 0 included; it never adopts a
	// state and writes nothing for a host with no record.
	HostRestarted(ctx context.Context, c Call, host []byte, state uint32) error
	// NoticeCallbacks registers cb at this node for every client whose
	// Recovery is notice, an NLM host's, that has no Callbacks of its own
	// here: a lost shard's RevokedShardState for one goes to cb. Until one is
	// registered, as at a node's start before its NFS adapter has started,
	// the service holds those reports, and delivers them to cb once it is; a
	// nil cb holds them again. The latest call's cb replaces any earlier.
	NoticeCallbacks(ctx context.Context, cb Callbacks) error
	// Lease is the client lease open state arms, fixed from the node's start:
	// NFSv4's lease_time, and how long a proposal the adapter holds waits for
	// its confirm. It reads a value and answers no error of its own.
	Lease(ctx context.Context) (time.Duration, error)
}

// Names is the namespace. Every method also takes a pseudo-filesystem handle.
type Names interface {
	Lookup(ctx context.Context, c Call, dir Handle, name []byte) (Handle, File, error)
	// LookupEntry is a listing of one name: the entry ReadDir would list for
	// name, compared as Lookup compares it, under its stored spelling, and
	// ErrNotFound for a name ReadDir would not list, "." and ".." included. It
	// needs ReadDir's right on dir, not Lookup's.
	LookupEntry(ctx context.Context, c Call, dir Handle, name []byte, want EntryFields) (DirEntry, error)
	ReadDir(ctx context.Context, c Call, dir Handle, after Cursor, max int, want EntryFields) (Page, error)
	// Create makes a directory, symlink, special file, or an NFSv3 regular
	// file.
	Create(ctx context.Context, c Call, dir Handle, name []byte, a CreateArgs) (CreateResult, error)
	Link(ctx context.Context, c Call, dir Handle, name []byte, target Handle) (CreateResult, error)
	// Unlink removes any entry, a directory only when empty.
	Unlink(ctx context.Context, c Call, dir Target, name []byte) (UnlinkResult, error)
	// Rmdir removes a directory only: ErrNotDir otherwise.
	Rmdir(ctx context.Context, c Call, dir Target, name []byte) (UnlinkResult, error)
	// Rename moves the entry fromName of the directory from. Through an open
	// named by its ID, from is the open's file and fromName is empty: the entry
	// is the one the open was made through, as renames have moved it.
	Rename(ctx context.Context, c Call, from Target, fromName []byte, to Handle, toName []byte, noReplace bool) (RenameResult, error)
}

// Attributes is attributes, ACLs, xattrs and streams.
type Attributes interface {
	GetAttr(ctx context.Context, c Call, h Handle) (File, error)
	// DeletePending reports whether h's file is marked for delete, whichever
	// open marked it: an open that asked delete on close and has not closed
	// does not count. It is admitted as GetAttr is, but for a HostCall, which
	// it refuses.
	DeletePending(ctx context.Context, c Call, h Handle) (bool, error)
	// SetAttr changes a's attributes, all or none, but that a size change
	// failing after the rest applied answers a PartialError naming them.
	SetAttr(ctx context.Context, c Call, t Target, a AttrChange) (WCC, error)
	// GetACL is the parts named of t's ACL, no other part, and the owner and
	// group its file held in the same read. Through an open t names by its ID,
	// that open's grant decides it, and not the file's mode or ACL.
	GetACL(ctx context.Context, c Call, t Target, parts ACLParts) (ACLView, error)
	SetACL(ctx context.Context, c Call, t Target, acl ACL) (WCC, error)
	// Xattrs answers h's xattrs, their names in byte order.
	Xattrs(ctx context.Context, c Call, h Handle) ([]Xattr, error)
	// XattrSizes lists h's xattrs without their values, in byte order: those
	// whose names sort after after, all of them where it is nil. It stops once
	// the names and values of those listed pass room bytes, the last one of
	// them included, and more is whether it did, so that others may be left.
	XattrSizes(ctx context.Context, c Call, h Handle, after []byte, room int) (xs []XattrSize, more bool, err error)
	// XattrValues answers the xattrs of h that want names, compared by bytes,
	// in want's order and as one moment had them. It leaves out one h does not
	// hold and one whose value is longer than want's Size, so a short answer
	// says that h changed since XattrSizes listed want.
	XattrValues(ctx context.Context, c Call, h Handle, want []XattrSize) ([]Xattr, error)
	SetXattr(ctx context.Context, c Call, t Target, x Xattr, m XattrMode) (WCC, error)
	// ChangeXattrs applies xs in order, all or none, as one change, matching
	// names folded by FoldUpcase on every share: a value replaces that of the
	// first stored name in byte order that matches, keeping its spelling, and
	// an empty value removes every match, none being no error. SetXattr and
	// RemoveXattr compare bytes.
	ChangeXattrs(ctx context.Context, c Call, t Target, xs []Xattr) (WCC, error)
	RemoveXattr(ctx context.Context, c Call, t Target, name []byte) (WCC, error)
	Streams(ctx context.Context, c Call, h Handle) ([]File, error)
	// Access is the part of want the caller is granted; parent is zero when
	// unknown.
	Access(ctx context.Context, c Call, h, parent Handle, want Access) (Access, error)
}

// Data is opens and I/O.
type Data interface {
	Open(ctx context.Context, c Call, req OpenRequest) (OpenResult, error)
	// Downgrade and ConfirmOpen answer the open's new stateid seqid.
	Downgrade(ctx context.Context, c Call, ref OpenRef, q Seqs, access, deny Access) (uint32, error)
	ConfirmOpen(ctx context.Context, c Call, ref OpenRef, q Seqs) (uint32, error)
	// Close answers the parent's WCC when a delete on close ran.
	Close(ctx context.Context, c Call, ref OpenRef, q Seqs) (*WCC, error)
	// Refuse advances the owner a numbered request names for a refusal the
	// adapter made before any other call, as open state's step would for
	// cause, and creates no sequence: RefusedInvalid advances it,
	// RefusedBadState advances nothing. ref is the reference the request
	// presents, or for an open vfs.Anonymous of its current filehandle,
	// which admits and routes the call by handle; o is the owner of opens an
	// open names, else zero, ref's state naming the owner. A number out of
	// sequence is StateError BadSeqID. A Refuse its own admission refuses
	// answers that refusal, which moves the owner in cause's place.
	Refuse(ctx context.Context, c Call, ref OpenRef, o LockOwner, q Seqs, cause Refusal) error
	// Read reads the file into dst from off and answers a ReadResult: N, the
	// bytes read, whether they reach the file's end, and the file's
	// attributes as the read found them. It writes every byte of
	// dst[:N], N <= len(dst), a hole's as zeros, so nothing dst held shows
	// in them. It may answer N bytes and then the error for the run after
	// them. Past N it promises nothing: a read that stops at a run it cannot
	// read may have written the file's later bytes there, so a caller uses
	// dst[:N] alone.
	Read(ctx context.Context, c Call, ref OpenRef, off int64, dst []byte) (ReadResult, error)
	Write(ctx context.Context, c Call, ref OpenRef, off int64, src []byte, s Stability) (WriteResult, error)
	Commit(ctx context.Context, c Call, ref OpenRef, off, length int64) (Verifier, error)
	Deallocate(ctx context.Context, c Call, ref OpenRef, off, length int64) (WCC, error)
	// Seek answers ErrPastEnd from at or past the end; otherwise the first
	// offset found, or the size with eof when none is before it; with a
	// limit above 0, off+limit without eof when that is below the size and
	// none is before it.
	Seek(ctx context.Context, c Call, ref OpenRef, off int64, what SeekWhat, limit int64) (at int64, eof bool, err error)
	// Copy copies in bounded chunks, synchronously, and may be short.
	Copy(ctx context.Context, c Call, a CopyArgs) (CopyResult, error)
	// Clone is atomic.
	Clone(ctx context.Context, c Call, a CopyArgs) (WCC, error)
}

// Locking is byte-range locks, caching grants and watches. AckRecall, Watch
// and Unwatch act for c.Client.
type Locking interface {
	// Lock answers the lock state's reference, its new Seq included; zero
	// where the protocol names none.
	// A conflict is ErrLocked, and a *LockedError naming the holder; a
	// request recorded as waiting is ErrBlocked, answered through
	// Callbacks.LockWaitOver. r.StateOwner acts for the owner of the lock
	// state ref names; with a reference that is not a lock state's it is
	// StateError BadState.
	Lock(ctx context.Context, c Call, ref OpenRef, r LockReq) (StateRef, error)
	// CancelLock drops o's waiter for r, or reports its lock granted first.
	CancelLock(ctx context.Context, c Call, ref OpenRef, o LockOwner, r ByteRange) (granted bool, err error)
	// TestLock is the lock that would refuse o's lock of r, or nil. A zero
	// Client, in c and in o, is a caller that holds nothing: it needs no
	// record, meets every lock over r as another's and still meets grace's
	// refusal. While a recall the lock would make runs, it is ErrDelay.
	TestLock(ctx context.Context, c Call, ref OpenRef, o LockOwner, r ByteRange, exclusive bool) (*Lock, error)
	// Unlock releases o's rs in order, stopping at the first range not
	// held with ErrRangeNotLocked, and answers the lock state's new seqid;
	// replay is its place in its open's lock replay, as LockReq.Replay. A
	// nil o acts for the owner of the lock state ref names, as an NFSv4
	// LOCKU names none; with a reference that is not a lock state's it is
	// StateError BadState.
	Unlock(ctx context.Context, c Call, ref OpenRef, o *LockOwner, rs []ByteRange, q Seqs, replay *LockSequence) (uint32, error)
	// AckRecall answers a recall of g; to GrantNone returns it.
	AckRecall(ctx context.Context, c Call, g GrantID, to GrantKind) error
	Watch(ctx context.Context, c Call, w WatchSpec) (WatchID, error)
	Unwatch(ctx context.Context, c Call, w WatchID) error
}

// Shares is shares and what they report.
type Shares interface {
	// Root is a share's root handle; the zero ShareRef names the
	// pseudo-root, and is ErrNotFound to a host call.
	Root(ctx context.Context, c Call, s ShareRef) (Handle, ShareInfo, error)
	SecInfo(ctx context.Context, c Call, dir Handle, name []byte) ([]AuthFlavor, error)
	// ListShares is the shares not hidden that would admit c; with a name,
	// the one of them it names, or none.
	ListShares(ctx context.Context, c Call, name string) ([]ShareInfo, error)
	// StatFS is the share's, or the tighter of it and h's project.
	StatFS(ctx context.Context, c Call, h Handle) (FilesystemInfo, error)
	// Quota is p's own, else the share's default for its kind. The zero p is
	// the principal the share maps the caller to, which a squash replaces.
	Quota(ctx context.Context, c Call, h Handle, p Principal) (Usage, Quota, error)
	Snapshots(ctx context.Context, c Call, h Handle) ([]SnapshotInfo, error)
	// MoveTarget is, while this node drains, another gateway node serving
	// h's share at the same path, for an adapter's ErrMoved and NFSv4's
	// fs_locations; the zero Addr when none, which is every answer until
	// RFC 15's topology exists. h is admitted under c, and a handle
	// admission refuses answers admission's error, so no caller learns
	// whether a share that refuses it has a target.
	MoveTarget(ctx context.Context, c Call, h Handle) (netip.Addr, error)
}

// Principals is sign-in and principal spellings. They act on no share, are
// not admitted, and run on the node holding the connection.
type Principals interface {
	SignIn(ctx context.Context, step SignInStep) (SignInResult, error)
	Spell(ctx context.Context, p Principal, as Scheme) (Spelling, error)
	// ServerNames is the names an NTLM CHALLENGE carries, and whether a
	// NEGOTIATE names Kerberos, read for each one.
	ServerNames(ctx context.Context) (ServerNames, error)
	// Keyless records an SMB session setup that made no SignIn, a null or a
	// guest session or the refusal of one that is neither, and one refused
	// after SignIn accepted its user. It decides nothing.
	Keyless(ctx context.Context, k KeylessSetup)
	// Find is the principal holding s; it mints a directory principal only
	// for a proven id.
	Find(ctx context.Context, c Call, s Spelling) (Principal, error)
}

// Op names one Service method, as an event or a metric names it.
type Op uint8

const (
	OpPropose Op = iota + 1
	OpConnect
	OpAddSession
	OpRecord
	OpClientByName
	OpOwns
	OpChannelDown
	OpRenew
	OpDisconnect
	OpDestroy
	OpReclaimComplete
	OpFreeState
	OpTestState
	OpReleaseLockOwner
	OpHostRestarted
	OpNoticeCallbacks

	OpLookup
	OpLookupEntry
	OpReadDir
	OpCreate
	OpLink
	OpUnlink
	OpRmdir
	OpRename

	OpGetAttr
	OpDeletePending
	OpSetAttr
	OpGetACL
	OpSetACL
	OpXattrs
	OpXattrSizes
	OpXattrValues
	OpSetXattr
	OpChangeXattrs
	OpRemoveXattr
	OpStreams
	OpAccess

	OpOpen
	OpDowngrade
	OpConfirmOpen
	OpClose
	OpRefuse
	OpRead
	OpWrite
	OpCommit
	OpDeallocate
	OpSeek
	OpCopy
	OpClone

	OpLock
	OpCancelLock
	OpTestLock
	OpUnlock
	OpAckRecall
	OpWatch
	OpUnwatch

	OpRoot
	OpSecInfo
	OpListShares
	OpStatFS
	OpQuota
	OpSnapshots
	OpMoveTarget

	OpSignIn
	OpSpell
	OpServerNames
	OpKeyless
	OpFind

	OpLease

	opEnd
)

var opNames = [...]string{
	OpPropose: "Propose", OpConnect: "Connect", OpAddSession: "AddSession", OpRecord: "Record", OpClientByName: "ClientByName", OpOwns: "Owns",
	OpChannelDown: "ChannelDown", OpRenew: "Renew", OpDisconnect: "Disconnect",
	OpDestroy: "Destroy", OpReclaimComplete: "ReclaimComplete",
	OpFreeState: "FreeState", OpTestState: "TestState", OpReleaseLockOwner: "ReleaseLockOwner",
	OpHostRestarted: "HostRestarted", OpNoticeCallbacks: "NoticeCallbacks",
	OpLookup: "Lookup", OpLookupEntry: "LookupEntry", OpReadDir: "ReadDir", OpCreate: "Create", OpLink: "Link", OpUnlink: "Unlink",
	OpRmdir: "Rmdir", OpRename: "Rename",
	OpGetAttr: "GetAttr", OpDeletePending: "DeletePending", OpSetAttr: "SetAttr", OpGetACL: "GetACL", OpSetACL: "SetACL", OpXattrs: "Xattrs",
	OpXattrSizes: "XattrSizes", OpXattrValues: "XattrValues",
	OpSetXattr: "SetXattr", OpChangeXattrs: "ChangeXattrs", OpRemoveXattr: "RemoveXattr", OpStreams: "Streams", OpAccess: "Access",
	OpOpen: "Open", OpDowngrade: "Downgrade", OpConfirmOpen: "ConfirmOpen", OpClose: "Close", OpRefuse: "Refuse", OpRead: "Read",
	OpWrite: "Write", OpCommit: "Commit", OpDeallocate: "Deallocate", OpSeek: "Seek", OpCopy: "Copy",
	OpClone: "Clone",
	OpLock:  "Lock", OpCancelLock: "CancelLock", OpTestLock: "TestLock", OpUnlock: "Unlock",
	OpAckRecall: "AckRecall", OpWatch: "Watch", OpUnwatch: "Unwatch",
	OpRoot: "Root", OpSecInfo: "SecInfo", OpListShares: "ListShares", OpStatFS: "StatFS", OpQuota: "Quota",
	OpSnapshots: "Snapshots", OpMoveTarget: "MoveTarget",
	OpSignIn: "SignIn", OpSpell: "Spell", OpServerNames: "ServerNames", OpKeyless: "Keyless", OpFind: "Find",
	OpLease: "Lease",
}

// String is the Service method op names.
func (op Op) String() string {
	if op == 0 || op >= opEnd {
		return "Op(?)"
	}
	return opNames[op]
}

// Label is op's metric label: its name in snake case, as RFC 25 §2.4 spells
// a label value, so ReadDir is read_dir and SetACL set_acl.
func (op Op) Label() string {
	if op == 0 || op >= opEnd {
		return "unknown"
	}
	return opLabels[op]
}

var opLabels = func() (l [opEnd]string) {
	for op := Op(1); op < opEnd; op++ {
		l[op] = snake(opNames[op])
	}
	return l
}()

// snake spells a Go name in snake case: a run of capitals is one word, its
// last capital starting the next word where a lower-case letter follows.
func snake(name string) string {
	r := []rune(name)
	out := make([]rune, 0, 2*len(r))
	for i, c := range r {
		if unicode.IsUpper(c) && i > 0 && (!unicode.IsUpper(r[i-1]) || i+1 < len(r) && unicode.IsLower(r[i+1])) {
			out = append(out, '_')
		}
		out = append(out, unicode.ToLower(c))
	}
	return string(out)
}

// Mutates reports whether op may change state: a file, open state, a client
// record or a lease. A handler makes at most one call for which it is true,
// and any number of the rest. The calls RFC 20 §4.3 leaves outside that rule
// (a waiter withdrawn after a refused park, a revoked reference freed, a last
// Disconnect repeated at a newer Gen, session setup's client-record calls and
// a SignIn or Find a request needs) are true for it too: the handler
// check exempts them by the request they came in, never by their operation.
//
// decision: the calls that change nothing are exactly those in the switch
// below, the service contract's list of calls a handler may repeat.
// Record, ClientByName, Owns and Spell are on it: an NFSv4 GETATTR asking for owner and
// owner_group spells twice, and a READDIR asking for them once per entry.
// A call added here must change nothing, as the one-call
// check stops seeing it.
func Mutates(op Op) bool {
	switch op {
	case OpPropose, OpTestState, OpLookup, OpLookupEntry, OpReadDir, OpGetAttr, OpDeletePending, OpGetACL, OpXattrs, OpXattrSizes, OpXattrValues, OpStreams,
		OpAccess, OpRead, OpSeek, OpTestLock, OpRoot, OpSecInfo, OpListShares, OpStatFS, OpQuota,
		OpSnapshots, OpMoveTarget, OpRecord, OpClientByName, OpOwns, OpSpell, OpServerNames, OpNoticeCallbacks, OpLease:
		return false
	}
	return true
}
