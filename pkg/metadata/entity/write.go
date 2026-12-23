package entity

import (
	"errors"
	"iter"
	"math"
	"time"
)

// ErrGenerationMismatch is a write whose expect is not the generation, or
// the version, of the record as stored: the caller read an older one, or
// expected none where one exists. Nothing was written.
var ErrGenerationMismatch = errors.New("entity: record changed since it was read")

// ErrIdempotencyMismatch is a request whose idempotency key its account
// already used for a request with another digest. Nothing was written.
var ErrIdempotencyMismatch = errors.New("entity: idempotency key used for another request")

// ErrOperationRunning is an operation started on a target while another of
// its kind runs there. Nothing was written.
var ErrOperationRunning = errors.New("entity: an operation of this kind already runs on this target")

// ErrNewerSchema is a setting whose schema is above the newest one
// the store was opened to write. Nothing was written.
var ErrNewerSchema = errors.New("entity: setting schema newer than this node writes")

// OperationRunningError is ErrOperationRunning naming the operation that
// runs: ID is the one a caller polls instead of starting its own.
type OperationRunningError struct{ ID OperationID }

func (e *OperationRunningError) Error() string { return ErrOperationRunning.Error() }

func (e *OperationRunningError) Is(target error) bool { return target == ErrOperationRunning }

// IdempotentReplay is a request whose idempotency key its account already
// used for the same request: Answer is the answer recorded then, and nothing
// was written.
type IdempotentReplay struct{ Answer []byte }

func (*IdempotentReplay) Error() string {
	return "entity: request already answered under its idempotency key"
}

// IDRange is the span uids and gids are allocated from, both ends included.
type IDRange struct {
	Lo uint32 `json:"lo"`
	Hi uint32 `json:"hi"`
}

// IDRangeSetting is the installation setting holding the IDRange a missing
// uid or gid is allocated from, and DefaultIDRange its value where no
// setting row sets it: above SSSD's default span, 200000 to 2000199999, so
// an allocated ID lies in no slice a default SSSD client maps, and below
// 2^31, so a tool reading a uid as a signed 32-bit number reads it right.
const IDRangeSetting = "identity.id_range"

var DefaultIDRange = IDRange{Lo: 2_000_200_000, Hi: math.MaxInt32}

// Alloc names the IDs a user or group create draws from the store's uid, gid
// and RID counters in its own transaction. An ID it does not name is written
// as the record holds it. Range is the span a named uid or gid is drawn from,
// as the caller read the installation's range setting; a RID is appended to
// the installation's domain SID. A write that is not a create names none.
//
// decision: a missing uid or gid is allocated, never filled with a default:
// a default makes every principal without one the same principal to every
// check that reads a uid. So the write names what the store allocates, and a
// zero ID is never read as "allocate one". Overturned only by a client
// protocol that must derive a uid from another spelling and cannot be given
// an allocated one.
//
// decision: the caller passes the range rather than the store reading the
// setting, which would couple the store to that setting's encoding. A caller
// that read the range before a change commits still allocates from the old
// one, and since the counters never go back, a range ending at or below a
// counter's last ID allocates nothing more: every create naming it fails
// ErrNoSpace until the range is widened. Withdraw it if the store comes to
// decode settings itself.
type Alloc struct {
	UID, GID, RID bool
	Range         IDRange
}

// MintBatch is one Minter create: each record with the IDs to allocate for
// it. A record marked Unnamed is minted without its name, so a name another
// principal holds never fails the batch.
type MintBatch struct {
	Users  []MintUser
	Groups []MintGroup
	// PastTable is raised into Installation.IDMap.PastTable in the batch's
	// transaction, each k keeping the higher RID.
	PastTable map[uint32]uint32
	// Judged is the IDMap record the batch's numbers were judged against:
	// the batch is refused with a conflict, and nothing written, when the
	// stored record's domain SID or past-table keys differ from it at commit.
	// Nil judges against no record.
	Judged *IDMap
}

// MintUser is a user or machine record of a MintBatch.
type MintUser struct {
	User    User
	Alloc   Alloc
	Unnamed bool
}

// MintGroup is a group record of a MintBatch.
type MintGroup struct {
	Group   Group
	Alloc   Alloc
	Unnamed bool
}

// Renaming is one record's new name in a Minter rename: Name "" gives the
// name up, leaving the record unnamed and found by its SID and entry ID.
type Renaming struct {
	P    Principal
	Name string
}

// WriteMeta is what a control-plane write records beside its change, each in
// the change's own transaction. The write's function may complete the
// records through these pointers: the audit record's After and Outcome, the
// idempotency record's Answer.
type WriteMeta struct {
	Audit *AuditRecord // nil for a write nothing audits
	// More is a provisioning apply's further audit records, one per record
	// it writes beyond Audit's, committed with them; nil for every other
	// caller. It is a pointer so the write's function can append the records
	// it learns it writes, as it completes Audit's.
	More        *[]AuditRecord
	Idempotency *IdempotencyRecord // nil for a request that carries no key
}

// ControlPlaneTx is the control plane's writes and tracked reads inside one
// write's transaction. Each write checks its expect as the view's method
// does and returns the record's new generation, or version, the value a
// read after the commit reports and the next write passes as its expect; a
// quota that limits nothing is deleted and returns zero. A deletion is its
// first transaction, the mark. A read is tracked, NodeIDs alone excepted, so
// a concurrent write of what it read makes the transaction retry, and the
// write's function runs again.
type ControlPlaneTx interface {
	Setting(scope SettingScope, key string) (Setting, bool, error)
	User(p Principal) (User, bool, error)   // false for a user or machine marked deleted, or a record of another kind than p's
	Group(p Principal) (Group, bool, error) // false for a group marked deleted, or a principal of another kind
	// UserNamed, GroupNamed and ShareNamed are the record a name names, read
	// tracked over the name's index row and the record, so a concurrent
	// create, rename or deletion under the name conflicts; false when none
	// holds it. A user's name is folded as sign-in folds it, a share's
	// under the share-name fold.
	UserNamed(name string) (User, bool, error)
	GroupNamed(name string) (Group, bool, error)
	ShareNamed(name string) (Share, bool, error)
	// Grant is the stored grant naming p's ID on share, its version the
	// expect of a write replacing or deleting it; false when none does.
	Grant(share ShareID, p Principal) (ShareGrant, bool, error)
	// Member reports whether the membership is stored.
	Member(m Membership) (bool, error)
	// Netgroup is the netgroup of name; false when none is stored.
	Netgroup(name string) (Netgroup, bool, error)
	// Quota is share's quota on the user or group p, the zero p naming the
	// share's own; false when it has none.
	Quota(share ShareID, p Principal) (Quota, bool, error)
	Share(id ShareID) (Share, bool, error)
	// ShareLive reports whether a share-scoped setting may be written: false
	// for a share that does not exist, true for an enabled or quiesced one,
	// ErrStale for one in any other state, being removed or retired among
	// them. It reads the share's state row, tracked, so a removal that marks
	// the share before the write commits conflicts with it.
	ShareLive(id ShareID) (bool, error)
	// ExportPolicy is the share's export policy; the default one, version
	// zero, when none is stored.
	ExportPolicy(share ShareID) (ExportPolicy, error)
	// EnabledAdmins counts the enabled users whose role is admin, tracked
	// over the whole set, so two writes that each remove one of the last
	// ones conflict.
	EnabledAdmins() (int, error)
	// IDHighWater is the last uid and the last gid allocated, zero for one
	// never drawn, read tracked, so a create that raises either conflicts
	// with the write that read it.
	IDHighWater() (uid, gid uint32, err error)
	Installation() (Installation, error)
	// SetNTLMOff records a write turning identity.ntlm off at settings
	// generation gen, clearing the NT-hash deletion completed before it.
	SetNTLMOff(gen uint64) error
	// SetNTHashDeleted records the NT-hash deletion op as completed.
	SetNTHashDeleted(op OperationID) error
	// SetMachineJoin records the machine account's join, raising the
	// settings generation, so every node re-reads it.
	SetMachineJoin(j MachineJoin) error
	// SetMachinePassword names the secret holding the computer account's
	// password, in the write that seals its version.
	SetMachinePassword(ref SecretRef) error
	// SetSigningKey names the secret holding the management API's
	// access-token signing key, in the write that seals its first version.
	SetSigningKey(ref SecretRef) error
	// Now is the transaction's store time, fixed for its life; a retried
	// attempt gets a new one.
	Now() time.Time

	// DeleteUser refuses, as an invalid argument and marking nothing, a user
	// whose password or NT hash reference names a held secret sealed for
	// another holder or as another kind than the field's.
	DeleteUser(p Principal, expect uint64) error
	DeleteGroup(p Principal, expect uint64) error
	DeleteShare(share ShareID, snapshots SnapshotDisposition, expect uint64) error
	// PutUser refuses, as an invalid argument, a password or NT hash
	// reference naming a held secret sealed for another holder or as another
	// kind than the field's, or both fields naming one secret.
	PutUser(u User, expect uint64, a Alloc) (uint64, error)
	PutGroup(g Group, expect uint64, a Alloc) (uint64, error)
	PutShare(s Share, expect uint64) (uint64, error)
	SetShareState(share ShareID, from, to ShareState) error
	SetGrant(g ShareGrant, expect uint64) (uint64, error)
	DeleteGrant(share ShareID, p Principal, expect uint64) error
	PutExportPolicy(p ExportPolicy, expect uint64) (uint64, error)
	SetQuota(share ShareID, q Quota, expect uint64) (uint64, error)
	PutNetgroup(n Netgroup, expect uint64) (uint64, error)
	DeleteNetgroup(name string, expect uint64) error
	PutSetting(s Setting, expect uint64) (uint64, error)
	// PutOperation creates an operation, expect zero, or changes the one
	// whose generation expect names. Its kind and target never change, and
	// an ended one does not change at all.
	PutOperation(op Operation, expect uint64) (uint64, error)
	// RunningOperation is the operation of kind running on target; false
	// when none runs.
	RunningOperation(kind string, target ResourceRef) (Operation, bool, error)
	AddMember(m Membership) error
	RemoveMember(m Membership) error

	Namespace(id NamespaceID) (Namespace, bool, error)
	// Node is a node's record; false for a node never registered or since
	// removed.
	Node(id NodeID) (Node, bool, error)
	// NodeIDs is every node with a record, in node ID order: a scan, not
	// tracked, so a node registering concurrently does not conflict.
	NodeIDs() ([]NodeID, error)
	// StoreNamed reports whether any namespace names the remote store,
	// tracked over the store's whole index, so a namespace created on it
	// concurrently conflicts.
	StoreNamed(store [16]byte) (bool, error)
	// EveryNamespace is every namespace, on every store, each with its ID
	// and Store alone, tracked over the whole store index, so a namespace
	// created or deleted concurrently conflicts.
	EveryNamespace() ([]Namespace, error)
	// NamespaceNamed reports whether any share names the namespace, tracked
	// over the whole set, so a share created into it concurrently conflicts.
	NamespaceNamed(ns NamespaceID) (bool, error)
	PutNamespace(n Namespace, expect uint64) (uint64, error)
	DeleteNamespace(id NamespaceID, expect uint64) error
	// HeldIn is every principal whose spelling of scheme, a uid or a gid,
	// lies in [lo, hi], read tracked over the scheme's whole index, so a
	// spelling of scheme written concurrently conflicts; a principal marked
	// deleted is left out.
	HeldIn(scheme ProtocolScheme, lo, hi uint32) iter.Seq2[Principal, error]
	// Holding is the principal, of any kind, whose record holds the
	// spelling id, read tracked over the spelling's row, so a write of it
	// conflicts; false when none does or its holder is marked deleted.
	Holding(id ProtocolID) (Principal, bool, error)
	// Holder is the user or machine whose record holds the spelling id,
	// tracked over the spelling's row and the record; false when none does
	// or a group does.
	Holder(id ProtocolID) (User, bool, error)
	Session(id [16]byte) (Session, bool, error)
	// SessionByRefresh finds the session a refresh hash was issued to,
	// whether it is the session's current hash or one it replaced.
	SessionByRefresh(hash [32]byte) (Session, bool, error)
	// PutSession creates s; UpdateSession rewrites an existing one, keeping
	// every refresh hash it had before indexed beside s.Refresh. Either
	// refuses a refresh hash indexed to another session.
	PutSession(s Session) error
	UpdateSession(s Session) error
	// DeleteSession deletes the session and every refresh hash it had; an
	// absent session is already deleted.
	DeleteSession(id [16]byte) error
	APIToken(id [16]byte) (APIToken, bool, error)
	APITokenByHash(hash [32]byte) (APIToken, bool, error)
	// PutAPIToken creates t; a token is never rewritten, and its hash names
	// no other token.
	PutAPIToken(t APIToken) error
	DeleteAPIToken(id [16]byte) error
	SignInFailures(key SignInKey) (SignInFailures, bool, error)
	// PutSignInFailures writes the count and moves its expiry with it: a
	// source's 15 min after Failed, a pair's 24 h after Last; an account's
	// does not expire.
	PutSignInFailures(key SignInKey, f SignInFailures) error
	DeleteSignInFailures(key SignInKey) error

	// DeleteSetting removes an override, so the wider scope's value is
	// effective, and raises the settings generation as a put does.
	DeleteSetting(scope SettingScope, key string, expect uint64) error
	// Secret is one version of a secret, still sealed; version 0 reads the
	// current one. A tracked read, so a write that checks a reference's kind
	// and owner conflicts with a concurrent change of the secret. False when
	// no such version is held: it was pruned, or never written.
	Secret(id SecretRef, version uint64) (Secret, bool, error)
	// PutSecret writes a new version, expect naming the current one (0 for
	// the first), and raises the settings generation; refused if its Kind or
	// Owner differs from the current one's.
	PutSecret(s Secret, expect uint64) error
	// PruneSecret deletes every version below the one named, never the
	// current one.
	PruneSecret(id SecretRef, below uint64) error

	// ProvisionSource is the record of what the source name last applied;
	// false when it never applied.
	ProvisionSource(name string) (ProvisionSource, bool, error)
	// PutProvisionSource writes the source's record. It is never deleted.
	PutProvisionSource(p ProvisionSource) error
	// ManagedBy is every record the source's mark is on, read tracked over
	// the source's whole index, so a record marked or unmarked concurrently
	// conflicts.
	ManagedBy(source string) ([]ResourceRef, error)
}
