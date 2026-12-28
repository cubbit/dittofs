package openstate

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	merrs "github.com/cubbit/dittofs/pkg/metadata/errors"
	"github.com/cubbit/dittofs/pkg/openstate/conflict"
	"github.com/cubbit/dittofs/pkg/openstate/grantfsm"
	"github.com/cubbit/dittofs/pkg/openstate/sequence"
)

// Open is one open of one file, used only by its opener. Its durable form,
// written only while it keeps an unlinked file alive, is an
// entity.OpenRecord.
type Open struct {
	ID        entity.OpenID // only an SMB open's, or a durable one's, whose record is keyed by it: 40 bits from NextID, unique across the installation, never reused; zero: an NFS open, named by Ref
	Client    entity.ClientID
	Principal entity.Principal // the opener, mapped before squashing; any other caller through the open is refused
	File      entity.FileID    // the file whose table holds it: a named stream's base file
	Stream    entity.FileID    // the named stream it opens; zero: File itself
	Via       entity.FileID    // the directory it was opened through; zero: opened by handle
	Name      []byte           // its entry in Via, the one a delete pending removes; nil: opened by handle
	Owner     LockOwner        // the owner of opens, which holds this one open of the file; zero: the protocol has none
	Mode      OpenMode
	Ref       StateRef // the reference naming it; Seq is the sequence as of the answer
	Grant     GrantID  // the grant covering it: its client's lease under its key, or its oplock; zero: none
	Delete    DeleteMark
	Suspended entity.TimeMask // times I/O through it leaves alone
	LossSeen  uint64          // the file's loss sequence it last reported; volatile

	Durability entity.Durability // none, durable, persistent: what it survives
	Session    entity.SessionRef // the session that opened or last reconnected it; zero: none
	Durable    DurableKeys       // what a reconnect or a replay matches; its Timeout is zero unless durable or persistent
	Clone      *CloneSource      // a clone's hold on its source, an open of no client; nil for every other open
	Channel    Channel           // the order of its requests across channels; Outstanding is volatile

	WriteThrough bool // every write through it is stable, always so for a persistent open; volatile
}

// Channel orders an open's requests across the channels they arrive on.
type Channel struct {
	Seq         uint16    // the newest channel sequence a request through it carried; an older one is stale
	Outstanding [2]uint32 // requests in flight under Seq, and under the sequences before it
}

// CloneSource is a clone's hold on its source: the clone's destination,
// whose removal record holds the clone's spec, and the clone's version.
type CloneSource struct {
	Dst     entity.FileID
	Version entity.JournalVersion
}

// DurableKeys is what a reconnect or a replay of a durable or persistent
// open matches.
type DurableKeys struct {
	Timeout  time.Duration // how long it is kept once its session ends
	Create   [16]byte      // the create's own ID, which a reconnect or a replayed create must name; zero: none
	Instance AppInstance   // an open of the same file under the same ID by another client replaces this one; zero: none
	LockSeq  [64]uint8     // lock replay: per index, a valid bit (0x10) and a 4-bit sequence
}

// ReconnectMatch is what a reconnect presents beside its Caller.
type ReconnectMatch struct {
	Share  entity.ShareID  // the share of the tree the reconnect arrived on
	Create [16]byte        // the create's ID; zero: none presented
	Lease  LeaseKey        // zero: none presented
	Name   []byte          // the last component the reconnect names; nil: none compared, while an empty one is another name
	Fold   entity.FoldRule // the share's rule for comparing Name
	Adopt  bool            // the caller's client may receive another client's open, one under no lease key, which moves to it
}

// OpenMode is what an open may do, and what it refuses other opens.
type OpenMode struct {
	Access     entity.AccessMask // granted at open
	Deny       entity.AccessMask // the access it refuses other opens
	Privileged bool              // backup or restore intent its caller was privileged for
}

// DeleteMark is an open whose close makes the file delete pending.
type DeleteMark struct {
	OnClose bool
	By      entity.Principal // who asked for it; the deferred unlink runs as it
}

// FileKey names the file a call acts on, with where it lives as the service
// resolved it: the shard names a reference minted for it, and the share keys
// its durable records.
type FileKey struct {
	Share entity.ShareID
	Shard ShardID
	ID    entity.FileID
}

// OpenRequest is what an open asks for.
type OpenRequest struct {
	Unlinked      bool          // the file has no entry, as the service resolved it: the open is written durable
	Stream        entity.FileID // the named stream opened, whose base file the call names; zero: none
	Via           entity.FileID // the directory it was opened through; zero: by handle
	Name          []byte        // its name in Via, which a deferred delete unlinks
	Privileged    bool
	Access, Deny  entity.AccessMask
	Overwrites    bool // the open empties the file it finds: other clients' grants are judged as if it asked write data
	DeleteOnClose bool
	Loss          uint64    // the file's loss sequence as the service read it before the call: the open has seen every loss up to it
	Owner         LockOwner // the owner of opens, of the caller's client, which numbers its requests in Seqs; zero: the protocol has none
	Seqs          Seqs
	Lease         LeaseKey           // the key of the lease to cover it; zero: none
	Conn          []entity.Principal // SMB: the principals of the other sessions signed in on the open's connection; one among an existing lease's openers lets the caller join it
	Parent        LeaseKey           // a v2 lease request's parent key, kept with a new lease for the adapter; zero: none
	Epoch         *uint16            // a v2 lease request's epoch, which a new lease starts from; nil: a v1 lease or an oplock; an existing lease keeps its own
	Want          GrantKind          // the grant kind asked for; none: no grant
	SetID         bool               // the file's mode has the setuid or setgid bit, as the service read it: no write caching is offered
	Reclaim       bool               // the open is one the client held before its shard lost its state

	Durability entity.Durability // what the open survives, durable or persistent only with Durable's Timeout set, for a caller wanting OpenIDs; durable is granted only under handle caching
	Durable    DurableKeys
	Session    entity.SessionRef // the opening session
	Replay     bool              // a create marked as a replay: one naming the caller's client's open by Durable.Create answers that open
	MaxRead    bool              // the caller's maximal access to the file includes read, so it may replace another client's open of its app instance
	Channel    uint16            // the create's channel sequence, the open's first

	WriteThrough bool // every write through the open is stable, until Update changes it; a replay ignores it
}

// keeps is what r, asking access and denying deny, leaves each grant of
// another holder: an open that overwrites is judged as one asking write data.
func (r OpenRequest) keeps(access, deny entity.AccessMask) func(*grant) GrantKind {
	if r.Overwrites {
		access |= entity.WriteData
	}
	return func(g *grant) GrantKind { return conflict.GrantKeeps(access, deny, g.key != (LeaseKey{})) }
}

// OpenResult is what an open answers. Open says the durability the open holds as
// it is answered, a replay included: none, with no Timeout, for a durable open
// under no handle caching.
type OpenResult struct {
	Open     Open
	Grant    *CachingGrant // the grant covering the open, or offered with it; nil: none
	Confirm  bool          // the open's owner is new: it must ConfirmOpen before any other request
	Replayed bool          // a replayed create, answered with the open it made
	Prior    *OpenPrior    // the owner's open as it stood before this one upgraded or reclaimed it; nil: an open this request made or replayed
}

// OpenPrior is an owner's open as it stood before an open upgraded or
// reclaimed it.
type OpenPrior struct {
	Access, Deny entity.AccessMask
	Seq          uint32
	Delete       DeleteMark
}

// OpenUpdate is a change made through an open; nil or zero fields change
// nothing.
type OpenUpdate struct {
	Delete          *bool // set or clear the file's delete pending, the disposition; set on a directory, it ends the watches on it
	Suspend, Resume entity.TimeMask
	WriteThrough    *bool // set or clear Open.WriteThrough; a persistent open keeps it set
}

// fileOf is the file r's handle names; zero when it carries none, and
// ErrBadState for a handle that names no file.
func fileOf(r OpenRef) (entity.FileID, error) {
	if len(r.Handle) == 0 {
		return entity.FileID{}, nil
	}
	_, f, err := r.Handle.Parse()
	if err != nil {
		return entity.FileID{}, ErrBadState
	}
	return f, nil
}

// CloseResult is what a close leaves the service to run: open state never
// releases or unlinks a file itself.
type CloseResult struct {
	Orphan bool // the file has no entry and no open: the service runs its release
	// Unlink is the deferred delete of a delete-pending file: the entry the
	// marking open was opened through, which the service unlinks, as By,
	// authorised by the marking open's grant.
	Unlink *entity.DeleteRecord
}

// Opens is the view of opens and deny modes; it runs at the file's primary.
type Opens interface {
	// Open grants an open of f, or refuses it ErrShareViolation against a
	// deny mode either way and ErrDeletePending on a delete-pending file; it
	// never grants less than was asked. An owner of opens holds one open of
	// a file: its second open of it upgrades the first. In grace only a
	// reclaim is granted, judged against what was reclaimed before it and
	// with no grant offered, as the shard lost its grants; outside grace a
	// reclaim is answered with the open, and the grant, the owner still
	// holds, granting nothing new.
	Open(ctx context.Context, who Caller, f FileKey, r OpenRequest) (OpenResult, error)
	// Replay answers a create on share whose create ID names an open the
	// caller's client holds, of whichever file, as Open answers it: a replay
	// with that open, Replayed, any other ErrCreateInUse or ErrAccess. The
	// result is zero where no open is named, and nothing changes. The service
	// asks it before it looks up the name or judges the create, both of which
	// the first run passed. Of r it reads the create ID, the lease key, the
	// session and the replay mark.
	//
	// decision: an owner's sequence is not judged or advanced here, as create
	// IDs are SMB's, whose owners number no request. Number it as Open does
	// if a protocol sends both.
	Replay(ctx context.Context, who Caller, share entity.ShareID, r OpenRequest) (OpenResult, error)
	// Renamed runs tx, a rename of f's entry fromName in fromDir to toName in
	// toDir, and moves every open of f made through the old entry to the new
	// one, whichever open the rename came through, so a deferred unlink
	// removes the entry's current name. Names are compared under fold, the
	// share's rule. The records of f's persistent opens change in tx's own
	// transaction.
	//
	// It answers Write's error, having moved the names only if Moved then says
	// the rename was committed. Until Moved answers, it is asked again before
	// each call on f and by the timer. Meanwhile Moved's own error refuses each
	// call that would write or delete a record of f's opens, a persistent
	// open's close included, each Reconnect to one and each CheckChange of f,
	// and a last close hands over no unlink: Closed raises it once the name is
	// known.
	//
	// A nil tx, with a nil toName and a zero toDir, is the entry's removal, by
	// an unlink or a rename over it that has committed: the opens made through
	// it keep no entry, as one made by handle keeps none, and a directory's
	// watches end. A nil tx beside a toName is ErrInvalid. The service calls
	// Renamed under f's admission lock.
	Renamed(ctx context.Context, f FileKey, fromDir entity.FileID, fromName []byte, toDir entity.FileID, toName []byte, fold entity.FoldRule, tx *RenameTx) error
	// Entry is the entry the open o of f was made through, its directory
	// and its name there as renames have moved them, or a lock state's
	// open's; zero and nil for one made by handle, or for an anonymous
	// reference; ErrBadState for a delegated one. It changes nothing.
	Entry(ctx context.Context, who Caller, f FileKey, o OpenRef) (dir entity.FileID, name []byte, err error)
	// OpenGrant is what the open o names carries into a change made through
	// it, a named stream's its stream's File, and the name of its entry in
	// Via as renames have moved it; a nil Via and name for one made by handle
	// or whose entry is gone. Only a caller that may use the open is answered.
	// It changes nothing.
	OpenGrant(ctx context.Context, who Caller, o OpenRef) (g entity.OpenGrant, name []byte, err error)
	// Suspended is the times the open o of f names leaves alone, or a lock
	// state's open's, which a write through it passes on (§2.2); zero for an
	// anonymous reference; ErrBadState for a delegated one. It changes
	// nothing.
	Suspended(ctx context.Context, who Caller, f FileKey, o OpenRef) (entity.TimeMask, error)
	// Holder is the client a call by who presenting o is judged as: the
	// holder of o's state for a call judged by the holder (Caller.ByHolder),
	// who's own client otherwise. A reference resolve refuses is answered its
	// refusal. It changes nothing.
	Holder(ctx context.Context, who Caller, o OpenRef) (entity.ClientID, error)
	// Privileged reports whether the open o of f names, or a lock state's
	// open, was granted privileged, as a backup-intent open by a privileged
	// caller is; false for an anonymous or delegated reference. It changes
	// nothing.
	Privileged(ctx context.Context, who Caller, f FileKey, o OpenRef) (bool, error)
	// Downgrade narrows an open's access and deny to masks within them, and
	// returns the open's new reference sequence.
	Downgrade(ctx context.Context, who Caller, o OpenRef, q Seqs, access, deny entity.AccessMask) (seq uint32, err error)
	// ConfirmOpen confirms the new owner of the open o names, its request
	// numbered in q, and returns the open's new reference sequence; until it,
	// the owner's requests and I/O through its opens are refused.
	ConfirmOpen(ctx context.Context, who Caller, o OpenRef, q Seqs) (seq uint32, err error)
	// Update sets or clears the file's delete pending, through an open
	// holding delete access, and suspends or resumes the open's times. A
	// named stream's open sets no delete pending, ErrInvalid, as it asks no
	// delete on close, and a directory holding an entry is not marked,
	// ErrNotEmpty; clearing the mark checks no entry. The service calls it
	// under the file's admission lock, so no entry is made between the read
	// and the mark.
	Update(ctx context.Context, who Caller, o entity.OpenID, u OpenUpdate) error
	// DeletePending reports whether f is delete pending, whichever open made
	// it so; an open that asked delete on close and has not closed does not
	// count. It changes nothing.
	DeletePending(ctx context.Context, f FileKey) (bool, error)
	// Close ends an open, and reports what the service runs after it. One
	// with delete on close marks no directory that holds an entry.
	Close(ctx context.Context, who Caller, o OpenRef, q Seqs) (CloseResult, error)
	// Refused advances the sequence of the owner a numbered request names,
	// at its home primary, for a refusal made before the table's step, the
	// service's or an adapter's, as the step's own answer cause would: in
	// sequence and outside the exempt kinds, NotYours among them, Next
	// moves; otherwise nothing changes. An owner with no Sequence stays new.
	// o is the owner of opens an open names; zero, ref names the open or the
	// lock state whose owner numbers the request, a revoked one's as its
	// revoked entry keeps it, which who must be able to use. A number out of
	// sequence is ErrBadSeqID, as the step answers it first.
	Refused(ctx context.Context, who Caller, ref OpenRef, o LockOwner, q Seqs, cause error) error
	// Abandon undoes an open whose answer never reached its client, quoting
	// no owner number: an open the owner held goes back to prior, and a new
	// open ends with its delete on close dropped, as a refused open leaves
	// the file.
	//
	// decision: a grant offered with the undone open is not taken back. A
	// delegation, which covers no open, then stays with a client that never
	// learns of it, as its later opens are offered none: the next
	// conflicting open recalls it and waits out the recall's deadline, one
	// lease period, as the client does not return it. Take back a delegation
	// the undone open minted if such waits are seen.
	Abandon(ctx context.Context, who Caller, o OpenRef, prior *OpenPrior) (CloseResult, error)
	// Reconnect attaches a durable or persistent open, disconnected and
	// within its Timeout, to session s, answering it with the lease covering
	// it. It matches only the open's client, its share, its create ID and its
	// lease key; anything else is ErrNoReclaim, as for an open that does not
	// exist. With m.Adopt an open under no lease key matches whichever client
	// holds it, and is who's client's from then on, with its grant and its
	// locks, past that client's caps too; ErrNoReclaim when that client holds
	// an open under its create ID. One that matches is ErrInvalid when the open
	// is under a lease and m names another file, unless the open is delete on
	// close or its entry is gone, and ErrAccess when only its principal is
	// another. A refusal changes nothing.
	Reconnect(ctx context.Context, who Caller, o entity.OpenID, m ReconnectMatch, s entity.SessionRef) (OpenResult, error)
	// Flushed reports a flush through open o, at the file's loss sequence
	// loss: ErrLost, once, when a loss happened since the open was made or
	// last flushed.
	Flushed(ctx context.Context, who Caller, o entity.OpenID, loss uint64) error
	// Durable is the records of f's opens, for the unlink that may take
	// f's last entry to write in its transaction; an open with no ID is
	// issued one for its record. A clone's hold is left out: its record is
	// the clone's own. The service calls commit once, true when
	// that transaction committed and took the last entry, so it wrote the
	// records; only then does the table hold the opens durable. It holds f's
	// admission lock throughout.
	Durable(ctx context.Context, f FileKey) (recs []entity.OpenRecord, commit func(committed bool), err error)
	// Releasing marks f as being released, before the service removes its
	// bytes: ErrFileOpen while the table holds an open of f, a clone's hold
	// included, and ErrReleasing while f is already marked, either changing
	// nothing. While marked, an open of f is ErrReleasing, which the service
	// answers as for a released file, stale. The service calls done once,
	// true when the release committed, false when it aborted, and either
	// ends the mark. It holds f's admission lock from Releasing to done, so
	// no open lands between the check and the removal. The mark is not
	// written: after a restart the stored pending release is run again.
	Releasing(ctx context.Context, f FileKey) (done func(released bool), err error)
	// CloneOpen holds src for the clone c names in the table: the durable
	// open of no client the clone's first phase wrote in its transaction,
	// which keeps src from release, holds no access, denies nothing, and
	// outlives grace's end. It is ErrBadState when no such hold is stored,
	// and answers the hold's ID, the same for a hold already held.
	CloneOpen(ctx context.Context, src FileKey, c CloneSource) (entity.OpenID, error)
	// CloneClose drops the hold o, once the clone's last batch deleted its
	// record. A source it leaves with no entry and no open, or with a
	// pending unlink, reaches Sink.Closed, as a close the table makes itself
	// does. It serves the file's waiters under the file's admission lock,
	// which it takes itself: the caller must not hold it.
	CloneClose(ctx context.Context, o entity.OpenID) error
	// Channel admits a request through open o carrying channel sequence
	// seq, flagged a replay or not, and counts it in flight until done is
	// called as it leaves. A newer seq becomes the open's, written first for
	// a persistent open. stale reports a request that is older than the
	// open's sequence, or a replay while a request under an earlier one is
	// in flight: it is not counted, and the caller refuses it if it
	// changes the file, running it otherwise.
	Channel(ctx context.Context, who Caller, o entity.OpenID, seq uint16, replay bool) (stale bool, done func(), err error)
}

type opens struct{ t *Table }

// Opens is the view of opens and deny modes.
func (t *Table) Opens() Opens { return opens{t} }

// open is an Open and what the table holds beside it.
type open struct {
	Open
	share entity.ShareID
	lease LeaseKey // the lease key it was opened under; zero: none
	// conn is a new open's Conn, the principals its key is joined through
	// at its mint; nil for an installed open.
	conn     []entity.Principal
	numbered bool // its owner numbers its requests, as an NFSv4.0 one does
	durable  bool // its record is in the store
	// unlinking: an unlink's records list it, and its commit has yet to run;
	// a close by the table meanwhile leaves late for the commit to raise.
	unlinking bool
	late      CloseResult
	// parked is the Elapsed reading a disconnected durable or persistent
	// open's Timeout ends at; zero: attached to a live session.
	parked  time.Duration
	owedTo  *served // the grace waiting for its reconnect, as it was installed when its shard was begun; nil: none
	adopted bool    // installed when its shard was begun, its client made known here for it
	unsaved bool    // a persistent open's change its record lacks, which the timer writes again
	// asks is the access and deny each request that made or widened it
	// asked, which a downgrade must be the union of some of; nil for an
	// installed open, whose record keeps only its mode.
	//
	// ponytail: asks is not written in the open's record, so an installed
	// open downgrades to any mode within its own, and an upgrade Abandon
	// rewinds keeps its ask. Write it as a record field, if a client is seen
	// downgrading a reclaimed open to a mode it never asked.
	asks []shareAsk
}

// shareAsk is the access and deny one open request asked.
type shareAsk struct{ access, deny entity.AccessMask }

// mayDowngrade reports whether access and deny are the union of some of o's asks,
// as a downgrade must be (RFC 7530 section 16.19.4): the asks within them
// cover them. An open whose asks are not kept takes any mode within its own.
//
// decision: NFSv4.0's rule is applied at every minor version, access and deny
// from the same subset of asks, though RFC 8881 section 18.18.3 lets NFSv4.1
// take them from different subsets (a SHOULD). The two differ only for an
// open whose asks name a deny, and Linux's client asks DENY_NONE on every
// OPEN, so no downgrade it sends is refused. Overturned if an NFSv4.1 client
// is seen downgrading, under a deny, to a mode only the looser rule allows.
func (o *open) mayDowngrade(access, deny entity.AccessMask) bool {
	if o.asks == nil {
		return true
	}
	var a, d entity.AccessMask
	for _, k := range o.asks {
		if k.access&^access == 0 && k.deny&^deny == 0 {
			a, d = a|k.access, d|k.deny
		}
	}
	return a == access && d == deny
}

// sessioned is whether the call that created o had a session: the session
// its create named, which its record keeps, so an open installed again after
// a restart keeps the mark. A reconnect changes the session, never the mark.
func (o *open) sessioned() bool { return o.Session != (entity.SessionRef{}) }

// opened is the file o opens: its named stream, or else its file.
func (o *open) opened() entity.FileID {
	if !o.Stream.IsZero() {
		return o.Stream
	}
	return o.File
}

func (o *open) record() entity.OpenRecord {
	r := entity.OpenRecord{
		ID: o.ID, Client: o.Client, Principal: o.Principal, File: o.opened(), Via: o.Via, Name: o.Name,
		Access: o.Mode.Access, Deny: o.Mode.Deny, Privileged: o.Mode.Privileged,
		DeleteOnClose: o.Delete.OnClose, DeleteBy: o.Delete.By, Suspended: o.Suspended,
		Nonce: o.Ref.Token, StateSeq: o.Ref.Seq, Durability: o.Durability, Session: o.Session, ChannelSeq: o.Channel.Seq,
	}
	k := o.Durable
	r.Timeout, r.CreateGUID, r.AppInstance, r.AppVersion, r.LockSeq = k.Timeout, k.Create, k.Instance.ID, k.Instance.Version, k.LockSeq
	if c := o.Clone; c != nil {
		r.Kind, r.CloneDst, r.CloneVersion = entity.OpenCloneSource, c.Dst, c.Version
	}
	return r
}

// pendingFrom is the delete pending o makes, as principal by.
func pendingFrom(o *open, by entity.Principal) *entity.DeleteRecord {
	return &entity.DeleteRecord{Parent: o.Via, Name: o.Name, By: by, Access: o.Mode.Access, Privileged: o.Mode.Privileged}
}

func (v opens) Open(ctx context.Context, who Caller, f FileKey, r OpenRequest) (OpenResult, error) {
	t := v.t
	sink, err := t.running()
	if err != nil {
		return OpenResult{}, err
	}
	var res OpenResult
	if len(r.Owner.Name) > maxName {
		return OpenResult{}, ErrInvalid
	}
	if len(r.Owner.Name) > 0 && r.Owner.Client != who.Client {
		return OpenResult{}, ErrNotYours
	}
	owner := opensOwner(r.Owner)
	var out outbox
	err = t.sequenced(owner, r.Seqs.Owner, seqOpen, func(replaces bool) (err error) {
		if replaces {
			t.closeOpensOf(ctx, r.Owner, &out)
		}
		res, err = t.grantOpen(ctx, who, f, r, &out)
		return err
	})
	out.raise(t, sink)
	if err == nil && r.Reclaim && r.Seqs.Owner != nil {
		t.smu.Lock()
		t.seqs.Confirm(owner) // a reclaimed owner confirmed itself before the loss
		t.smu.Unlock()
	}
	if err != nil {
		t.dropIdle(ctx, who.Client) // a notice client's first open refused leaves no record
	}
	return res, err
}

// grantOpen grants an open of f, or refuses it, and offers it a grant. A
// deny-mode conflict breaks the handle caching covering the opens it meets
// before it is refused, and another holder's caching grant the open conflicts
// with is recalled; either answers ErrDelay until it ends.
func (t *Table) grantOpen(ctx context.Context, who Caller, f FileKey, r OpenRequest, out *outbox) (OpenResult, error) {
	if r.DeleteOnClose && r.Access&entity.Delete == 0 {
		return OpenResult{}, ErrInvalid
	}
	// decision: a named stream's open may not delete on close. Its delete pending
	// would land in the base's entry and unlink the base's name, where MS-FSA
	// deletes only the stream. Allow it once DeleteRecord names a stream and the
	// service can unlink one.
	if r.DeleteOnClose && !r.Stream.IsZero() {
		return OpenResult{}, ErrInvalid
	}
	if r.Durability != entity.DurabilityNone && (r.Durable.Timeout <= 0 || !who.wantsOpenID()) {
		return OpenResult{}, ErrInvalid // only an open named by its ID is found again
	}
	if r.Durability != entity.DurabilityNone && t.neverRecovers(who.Client) {
		return OpenResult{}, ErrInvalid // no later session could reconnect it
	}
	// decision: a persistent open of a named stream is refused, since its
	// record names the stream and not the base file whose table it is
	// installed into, and the store makes no stream to test one on; the
	// adapter asks such an open durable instead, as MS-SMB2 grants one
	// without the persistent flag. Record the base in the open record and
	// install under it once the store creates streams.
	if r.Durability == entity.DurabilityPersistent && !r.Stream.IsZero() {
		return OpenResult{}, ErrInvalid
	}
	// Admitted before the open's ID is issued, so a refusal writes nothing,
	// and again under the step, where grace is judged as it then stands. A
	// replay is judged only there, before grace: it creates no new state.
	var grace bool
	var err error
	if !r.Replay {
		if grace, err = t.admit(who, f.Shard, r.Reclaim); err != nil {
			return OpenResult{}, err
		}
	}
	// Counted once admitted, so a reclaim from a client owing none is
	// ErrNoGrace before anything else (RFC 14 §4.2).
	if err := t.active(who); err != nil {
		return OpenResult{}, err
	}
	var id entity.OpenID
	if who.wantsOpenID() {
		if id, err = t.nextOpenID(ctx); err != nil {
			return OpenResult{}, err
		}
	}
	r.Owner.Name = slices.Clone(r.Owner.Name)
	o := &open{share: f.Share, lease: r.Lease, conn: r.Conn, numbered: r.Seqs.Owner != nil, Open: Open{
		ID: id, Client: who.Client, Principal: who.Principal, File: f.ID, Stream: r.Stream, Via: r.Via, Name: slices.Clone(r.Name), Owner: r.Owner,
		Mode: OpenMode{Access: r.Access, Deny: r.Deny, Privileged: r.Privileged}, LossSeen: r.Loss,
		Durability: r.Durability, Session: r.Session, Durable: r.Durable, Channel: Channel{Seq: r.Channel},
		WriteThrough: r.WriteThrough || r.Durability == entity.DurabilityPersistent,
	}, asks: []shareAsk{{r.Access, r.Deny}}}
	if r.DeleteOnClose {
		o.Delete = DeleteMark{OnClose: true, By: who.Principal}
	}
	var res OpenResult
	err = t.step(f.ID, func(e *entry) (err error) {
		if done, err := t.sameCreate(e, who, f.Share, r, &res); done {
			return err
		}
		if grace, err = t.admit(who, f.Shard, r.Reclaim); err != nil {
			return err
		}
		if r.Reclaim && !grace {
			return t.reclaimHeld(ctx, e, who, r, &res, out)
		}
		if e.releasing {
			return ErrReleasing
		}
		if e.pending != nil {
			return ErrDeletePending
		}
		if r.Lease != (LeaseKey{}) {
			// Judged early, before breakHandles and recallOthers queue
			// recalls, and judged again in mintOpen, which decides.
			//
			// A key travels in clear, and joining makes the caller one of
			// the lease's openers, whose breaks it may then answer: a caller
			// whose principal, and every one of Conn, is none of the key's
			// openers' is granted the open with no grant, under no key, on
			// whichever file the key names. Only one of its openers is
			// refused the key on another file.
			//
			// decision: the first principal to open under a key owns it
			// until its last opener closes, and a key travels in clear, so
			// another user of the client who opens first under alice's key
			// keeps her from caching under it, on that file or any other:
			// she is granted her open uncached. A stranger can deny caching
			// under the key, never an open, data or another's breaks: a
			// stranger's open minted on another file after this check makes
			// her none of the key's openers at her mint, which then mints her
			// open under no key. Bind a key to the principal that chose it,
			// as an adapter-signed key would, if a user is seen pre-empting
			// another's keys.
			t.idx.Lock()
			u := t.keys[clientKey{who.Client, r.Lease}]
			joins := u.joins(who, r.Conn)
			t.idx.Unlock()
			if joins && u.opens > 0 && u.file != f.ID {
				return ErrInvalid // a key names one grant, on one file
			}
			if !joins {
				r.Lease, r.Parent, r.Epoch, r.Want = LeaseKey{}, LeaseKey{}, nil, GrantNone
				o.lease = LeaseKey{}
			}
		}
		// A new open past its client's cap, or whose shard its client's
		// record cannot list, is refused here, before a predecessor or a
		// disconnected open is closed or a recall started. Its place under
		// the cap is taken at the check, so an open of the client racing it
		// cannot take it between the check and the mint, and given back
		// unless the open is minted into it.
		if e.openOf(r.Owner, r.Stream) == nil {
			if err := t.charge(who.Client, cappedOpens, 1, true); err != nil {
				return err
			}
			defer func() {
				if o.Ref == (StateRef{}) {
					_ = t.charge(who.Client, cappedOpens, -1, false)
				}
			}()
			if err := t.markShard(ctx, who.Client, f.Shard); err != nil {
				return err
			}
		}
		if err := t.takeOver(ctx, e, who, r, out); err != nil {
			return err
		}
		granted, access, deny := o, r.Access, r.Deny
		if up := e.openOf(r.Owner, r.Stream); up != nil {
			if !t.mayUse(up, who) {
				return ErrNotYours
			}
			if !t.sharesOwn(up, r) {
				return ErrShareViolation
			}
			granted, access, deny = up, up.Mode.Access|r.Access, up.Mode.Deny|r.Deny
		}
		own := func(g *grant) bool { return g.heldBy(who.Client, r.Lease, granted) }
		var hs []*open
		for _, h := range e.opens {
			if h != granted && !sharesStream(r.Stream, access, deny, h) {
				hs = append(hs, h)
			}
		}
		if err := t.breakHandles(ctx, e, hs, own, out); err != nil {
			return err
		}
		// ponytail: a stream's open recalls the base's and other streams'
		// grants as if it were theirs, which recalls more than it must. Judge
		// a grant against an open of its own stream once grants are per stream.
		if err := t.recallOthers(ctx, e, own, r.keeps(access, deny), out); err != nil {
			return err
		}
		if granted != o {
			prior := &OpenPrior{Access: granted.Mode.Access, Deny: granted.Mode.Deny, Seq: granted.Ref.Seq, Delete: granted.Delete}
			if err := t.upgrade(e, granted, who, r, access, deny); err != nil {
				return err
			}
			res.Prior = prior
		} else if err := t.addOpen(ctx, e, f, o, r); err != nil {
			return err
		} else if o.lease != r.Lease {
			// mintOpen found the caller none of the key's openers.
			r.Lease, r.Parent, r.Epoch, r.Want = LeaseKey{}, LeaseKey{}, nil, GrantNone
		}
		confirmed := t.ownerConfirmed(r)
		res.Confirm = !confirmed && !r.Reclaim // a reclaimed owner confirmed itself before the loss
		// The lease the offer may widen, put back when o's write fails.
		var mine *grant
		var was grantfsm.Grant
		if !grace && confirmed {
			for _, g := range e.grants {
				if g.key != (LeaseKey{}) && g.heldBy(who.Client, r.Lease, granted) {
					mine, was = g, cloneFSM(g.fsm)
				}
			}
			res.Grant = t.offer(e, f, who, granted, r, out)
		}
		if granted == o {
			// Judged once, in the step that makes the open: handle caching
			// that a later open under its lease key adds does not make it
			// durable, as its client was told it is not, and it would keep its
			// locks and deny mode for its whole Timeout after a disconnect.
			o.Open = e.held(o)
			if err := t.persistOpen(ctx, e, o); err != nil {
				t.takeBack(ctx, e, res.Grant, mine, was)
				return err
			}
		}
		res.Open = e.held(granted)
		return nil
	})
	if grace && errors.Is(err, ErrShareViolation) {
		err = ErrReclaimConflict
	}
	if err != nil {
		return OpenResult{}, err
	}
	return res, nil
}

// reclaimHeld answers a reclaim in a shard that lost nothing, under e's
// step, with the open the owner still holds of e's file and the grant it
// holds over it, granting nothing new. One that overwrites recalls other
// clients' grants first, as a new open does.
//
// decision: a reclaim with no such open, or asking access or deny the open
// does not hold, is ErrNoReclaim, the answer to a reclaim of state the
// client did not hold. Answer the wider one ErrInvalid if a client is seen
// reclaiming less than it holds and treating ErrNoReclaim as its state lost.
func (t *Table) reclaimHeld(ctx context.Context, e *entry, who Caller, r OpenRequest, res *OpenResult, out *outbox) error {
	o := e.openOf(r.Owner, r.Stream)
	switch {
	case o == nil, r.Access&^o.Mode.Access != 0, r.Deny&^o.Mode.Deny != 0:
		return ErrNoReclaim
	case !t.mayUse(o, who):
		return ErrNotYours
	}
	own := func(g *grant) bool { return g.heldBy(who.Client, o.lease, o) }
	if r.Overwrites {
		if err := t.recallOthers(ctx, e, own, r.keeps(o.Mode.Access, o.Mode.Deny), out); err != nil {
			return err
		}
	}
	res.Open = e.held(o)
	res.Prior = &OpenPrior{Access: o.Mode.Access, Deny: o.Mode.Deny, Seq: o.Ref.Seq, Delete: o.Delete}
	for _, g := range e.grants {
		if own(g) {
			p := g.public(e.file)
			res.Grant = &p
		}
	}
	return nil
}

func (v opens) Replay(_ context.Context, who Caller, share entity.ShareID, r OpenRequest) (OpenResult, error) {
	t := v.t
	if r.Durable.Create == ([16]byte{}) {
		return OpenResult{}, nil
	}
	if _, err := t.running(); err != nil {
		return OpenResult{}, err
	}
	if err := t.active(who); err != nil {
		return OpenResult{}, err
	}
	t.idx.Lock()
	k, ok := t.creates[createKey{who.Client, r.Durable.Create}]
	h, _ := t.refs.get(k)
	t.idx.Unlock()
	if !ok {
		return OpenResult{}, nil
	}
	var res OpenResult
	err := t.step(h.file, func(e *entry) error {
		_, err := t.sameCreate(e, who, share, r, &res)
		return err
	})
	return res, err
}

// sameCreate answers, under e's step, a create on share naming by its create
// ID an open of who's client. A replay by who may use that open, on the
// session it is attached to, is answered with it, Replayed. One by another
// principal, one naming another lease key than the open's, or one naming a key
// where an oplock covers the open is ErrAccess, wherever it comes from. Any
// other, a create that is no replay, one of an open disconnected, or one on
// another session, another share or another file than e's, is ErrCreateInUse.
// done is false when no open is named, and the create is made as any other.
//
// A replay naming no key is answered whatever covers the open.
//
// decision: a replay naming a key is answered too where the open is under no
// key and no grant that caches covers it, though the two keys differ (RFC 14
// §8.1): the create may have named that key and been refused it, and the open
// keeps no note of that. The replay is still the opener's own, and is told of no
// caching.
// Keep the key the create named on the open if a client is seen reusing a
// create ID under another key.
//
// decision: replay eligibility is not kept. MS-SMB2 ends it on an open's
// first LOCK and the other requests that clear IsReplayEligible, after which
// a create under the same create ID is a new open; here it is still answered
// Replayed or ErrCreateInUse. A client that follows the protocol never sends
// one. Keep the flag on the open if a client is seen reusing a create ID
// after such a request.
//
// decision: this replaces the SMB adapter's create replay cache,
// pending.CreateDRC behind handlers/replay_store.go, once the adapter moves
// onto the table; until then that cache is the live one. Delete it with the
// move.
func (t *Table) sameCreate(e *entry, who Caller, share entity.ShareID, r OpenRequest, res *OpenResult) (done bool, err error) {
	if r.Durable.Create == ([16]byte{}) {
		return false, nil
	}
	t.idx.Lock()
	k, ok := t.creates[createKey{who.Client, r.Durable.Create}]
	t.idx.Unlock()
	if !ok {
		return false, nil
	}
	o := e.opens[k.token]
	switch {
	case o == nil || !r.Replay:
		return true, ErrCreateInUse
	case !t.mayUse(o, who), r.Lease != (LeaseKey{}) && o.lease != r.Lease && (o.lease != (LeaseKey{}) || e.caching(o) != GrantNone):
		return true, ErrAccess
	case o.parked != 0 || o.Session != r.Session || o.share != share:
		return true, ErrCreateInUse
	}
	*res = OpenResult{Open: e.held(o), Grant: e.grantOf(o), Replayed: true}
	return true, nil
}

// takeOver closes, under e's step, the open of e's file another client holds
// under the app instance r names, for a caller who may read the file, before
// r's open is judged; a create whose version is not above that of every such
// open carrying one, a create carrying none included, is refused and closes
// none, whatever the caller's access. What the close leaves the service goes
// to out.
//
// decision: the open replaced is closed first, as MS-SMB2 closes it, so a
// create refused after it, for another open's deny mode or a failed write,
// leaves it closed: its application moved to the caller's machine and does
// not use it again. Close it only once the create is granted if a client is
// seen depending on the earlier open after such a refusal.
//
// decision: a create displaces only the instance's opens of the file and
// stream it names, not its opens of other files, as it holds only that
// file's entry. Widen it if a client is seen relying on one create to end
// its instance's other opens.
func (t *Table) takeOver(ctx context.Context, e *entry, who Caller, r OpenRequest, out *outbox) error {
	k := r.Durable
	if k.Instance.ID == ([16]byte{}) {
		return nil
	}
	var olds []*open // every version is judged before any open is closed
	for _, o := range e.opens {
		ok := o.Durable
		if ok.Instance.ID != k.Instance.ID || o.Client == who.Client || o.Stream != r.Stream {
			continue
		}
		if v, was := k.Instance.Version, ok.Instance.Version; was != ([2]uint64{}) && slices.Compare(v[:], was[:]) <= 0 {
			return ErrInstanceVersion
		}
		olds = append(olds, o)
	}
	if !r.MaxRead {
		return nil
	}
	for _, o := range olds {
		t.closeByTable(ctx, e, o, out)
	}
	return nil
}

// Entry reads o's open's Via and Name under f's step.
func (v opens) Entry(ctx context.Context, who Caller, f FileKey, o OpenRef) (entity.FileID, []byte, error) {
	t := v.t
	if _, err := t.running(); err != nil {
		return entity.FileID{}, nil, err
	}
	var dir entity.FileID
	var name []byte
	err := t.step(f.ID, func(e *entry) error {
		op, _, _, err := t.lockTarget(e, who, o)
		if op != nil {
			dir, name = op.Via, slices.Clone(op.Name)
		}
		return err
	})
	return dir, name, err
}

func (v opens) OpenGrant(_ context.Context, who Caller, ref OpenRef) (g entity.OpenGrant, name []byte, err error) {
	t := v.t
	if _, err := t.running(); err != nil {
		return g, nil, err
	}
	if who, err = t.judge(who, ref); err != nil {
		return g, nil, err
	}
	err = t.withOpen(who, ref, nil, seqOther, func(_ *entry, o *open) error {
		g = entity.OpenGrant{File: o.opened(), Granted: o.Mode.Access, Privileged: o.Mode.Privileged}
		if !o.Via.IsZero() {
			g.Via, name = entity.NewHandle(o.share, o.Via), slices.Clone(o.Name)
		}
		return nil
	})
	return g, name, err
}

func (v opens) Suspended(ctx context.Context, who Caller, f FileKey, o OpenRef) (entity.TimeMask, error) {
	t := v.t
	if _, err := t.running(); err != nil {
		return 0, err
	}
	var times entity.TimeMask
	err := t.step(f.ID, func(e *entry) error {
		op, _, _, err := t.lockTarget(e, who, o)
		if op != nil {
			times = op.Suspended
		}
		return err
	})
	return times, err
}

func (v opens) Privileged(ctx context.Context, who Caller, f FileKey, o OpenRef) (bool, error) {
	t := v.t
	if _, err := t.running(); err != nil {
		return false, err
	}
	if o.Kind == RefDelegated {
		return false, nil
	}
	var privileged bool
	err := t.step(f.ID, func(e *entry) error {
		op, _, _, err := t.lockTarget(e, who, o)
		privileged = op != nil && op.Mode.Privileged
		return err
	})
	return privileged, err
}

// addOpen adds o, a new open of f, to e under its step, its shard already
// listed in its client's record: its reference minted, and, where the file has
// no entry, its ID taken and the open marked durable, for persistOpen to write.
func (t *Table) addOpen(ctx context.Context, e *entry, f FileKey, o *open, r OpenRequest) error {
	if err := t.mintOpen(e, o, f.Shard); err != nil {
		return err
	}
	if !e.unlinked && !r.Unlinked {
		return nil
	}
	// The file has no entry and this open holds it: persistOpen writes its
	// record before the answer, guarding the File against the release, which
	// finds its holders only in the store. The record is keyed by an ID, which
	// an NFS open takes now.
	if o.ID == 0 {
		id, err := t.nextOpenID(ctx)
		if err != nil {
			t.dropOpen(e, o)
			return err
		}
		o.ID = id
		t.nameByID(o)
	}
	o.durable = true
	return nil
}

// sharesStream reports whether an open of stream s, zero for the base file,
// asking access and denying deny can be held beside h. Deny modes are judged
// per stream, as MS-FSA judges sharing: in full between opens of one stream,
// and across a file and its streams only for the base's delete, which a stream
// open not sharing delete refuses, whichever of the two came first.
//
// decision: a stream's own delete access is judged against no other stream's
// or the base's opens, and one stream's open never refuses another stream's;
// only the base's delete, which would remove every stream, is judged across.
// Judge a stream's delete too once a stream can be deleted on its own.
func sharesStream(s entity.FileID, access, deny entity.AccessMask, h *open) bool {
	switch {
	case h.Stream == s:
		return conflict.Shares(access, deny, h.Mode.Access, h.Mode.Deny)
	case s.IsZero():
		return conflict.Shares(access&entity.Delete, 0, h.Mode.Access, h.Mode.Deny)
	case h.Stream.IsZero():
		return conflict.Shares(access, deny, h.Mode.Access&entity.Delete, 0)
	}
	return true
}

// sharesOwn reports whether r, an open by the owner of up, can upgrade up. The
// owner's own open counts in the file's share state (RFC 14 §6): r's access
// and deny are judged against up's as against any other open's.
//
// decision: the rule is RFC 8881 §9.7's as written, which RFC 7530 §9.9
// applies "with no exception for an existing OPEN for the same open-owner": r
// is judged whole, so an owner repeating an open of modes it holds is refused
// where up's own access and deny overlap. knfsd skips the access side when the
// stateid already holds that exact share_access value, and so grants a second
// open for read under its own deny-read; the RFC is followed here. Judge only
// what r adds if a client is seen failing on such a repeat.
//
// decision: a notice client's open, an NLM host's SHARE, is judged against
// the other opens alone. NLM replies are not cached (RFC 21 §11.2), so a
// host's resent SHARE runs again, and it must be granted as the first was.
// Judge it against its own too once NLM replies are cached.
func (t *Table) sharesOwn(up *open, r OpenRequest) bool {
	if conflict.Shares(r.Access, r.Deny, up.Mode.Access, up.Mode.Deny) {
		return true
	}
	t.cmu.Lock()
	defer t.cmu.Unlock()
	return t.known[up.Client].recovery == entity.RecoverNotice
}

// openOf is owner's open of e's file, or of its stream s, on e; nil for none
// or for a protocol with no owner of opens.
func (e *entry) openOf(owner LockOwner, s entity.FileID) *open {
	if len(owner.Name) == 0 {
		return nil
	}
	for _, o := range e.opens {
		if o.Stream == s && sameOwner(o.Owner, owner) {
			return o
		}
	}
	return nil
}

// upgrade widens up, its owner's open of e's file, to access and deny, which
// were judged against every open of the file, up included but for a notice
// client's, under e's step, raising its reference's sequence.
func (t *Table) upgrade(e *entry, up *open, who Caller, r OpenRequest, access, deny entity.AccessMask) error {
	seq, err := t.advance(e, up.Ref)
	if err != nil {
		return err
	}
	up.Mode.Access, up.Mode.Deny, up.Ref.Seq = access, deny, seq
	if k := (shareAsk{r.Access, r.Deny}); up.asks != nil && !slices.Contains(up.asks, k) {
		up.asks = append(up.asks, k) // an ask already held adds nothing to the unions
	}
	if r.DeleteOnClose {
		up.Delete = DeleteMark{OnClose: true, By: who.Principal}
	}
	return nil
}

// mintOpen mints o's reference and adds o to e, file o.File's entry, under
// its step, if o's client is current here; the check and the mint share the
// index lock, so an expiry that drops the client either sees the open or
// refuses it. An open under a lease key holds the key on e's file, and one
// whose key is held on another file is ErrInvalid. A new open whose caller
// is, as the key stands at the mint, none of its openers is minted under no
// key, so the check and the hold are one step under the index lock.
func (t *Table) mintOpen(e *entry, o *open, s ShardID) error {
	ref, err := t.mintUnder(e, o.Client, o.Principal, o.sessioned(), s, StateOpen, func(ref StateRef) error {
		if o.Clone == nil && !t.current(o.Client) {
			return ErrStaleClient
		}
		// decision: an open of a session that ended here is ErrStaleClient,
		// as no neutral error names a session; the adapter answers its
		// session's own status. An installed open names the session it
		// had, and is minted disconnected. Name a session error if a
		// protocol is found answering this one any other way.
		if o.parked == 0 && t.endedLocked(o.Client, o.Session) {
			return ErrStaleClient
		}
		ck := clientKey{o.Client, o.lease}
		u := t.keys[ck]
		if o.lease != (LeaseKey{}) && o.parked == 0 && !u.joins(Caller{Principal: o.Principal}, o.conn) {
			o.lease, ck, u = LeaseKey{}, clientKey{}, keyUse{}
		}
		if o.lease != (LeaseKey{}) && u.opens > 0 && u.file != e.file {
			return ErrInvalid
		}
		// decision: of two installed opens stored under one create ID, the
		// ID names the first installed, and none once that one closes. No
		// create stores such a pair, as the second is refused here. Index
		// both if a store is found holding one.
		ci := createKey{o.Client, o.Durable.Create}
		_, named := t.creates[ci]
		if named && o.parked == 0 {
			return ErrCreateInUse // a create under the ID on another file came first
		}
		// A new open's place under its client's cap was taken when it
		// was judged; an installed open, minted disconnected, is counted
		// here and never refused: it was granted before the restart.
		if o.parked != 0 {
			_ = t.chargeLocked(o.Client, cappedOpens, 1, false)
		}
		if o.lease != (LeaseKey{}) {
			if u.by == nil {
				u.by = map[entity.Principal]int{}
			}
			u.file, u.opens = e.file, u.opens+1
			u.by[o.Principal]++
			t.keys[ck] = u
		}
		if o.ID != 0 {
			t.byID.set(o.ID, refKey{s, ref.Token})
		}
		if ci.id != ([16]byte{}) && !named {
			t.creates[ci] = refKey{s, ref.Token}
		}
		if !o.Via.IsZero() {
			t.via[o.Via]++
		}
		return nil
	})
	if err != nil {
		return err
	}
	o.Ref = ref
	if e.opens == nil {
		e.opens = map[uint64]*open{}
	}
	e.opens[ref.Token] = o
	return nil
}

// dropOpen removes o from e, its file's entry, under its step: its
// reference, its ID, its create ID, its count under Via and its hold on its lease key.
// The client of a disconnected one is noted, whatever ended it: no session may be left
// whose end releases the client's record, so the timer looks at it. Its locks and its
// grant are gone by then, so the timer finds what else the client holds.
func (t *Table) dropOpen(e *entry, o *open) {
	t.unowe(o, o.Client)
	delete(e.opens, o.Ref.Token)
	// The create ID goes before the reference it names, so a replay that
	// finds the ID finds the file too.
	t.idx.Lock()
	if ci := (createKey{o.Client, o.Durable.Create}); t.creates[ci] == (refKey{o.Ref.Shard, o.Ref.Token}) {
		delete(t.creates, ci)
	}
	t.idx.Unlock()
	t.release(e, o.Ref)
	if o.adopted {
		defer t.unadopt(o.Client)
	}
	t.idx.Lock()
	defer t.idx.Unlock()
	t.byID.drop(o.ID)
	if o.parked != 0 {
		t.unparked[o.Client] = struct{}{}
	}
	_ = t.chargeLocked(o.Client, cappedOpens, -1, false)
	if o.lease != (LeaseKey{}) {
		ck := clientKey{o.Client, o.lease}
		if u := t.keys[ck]; u.opens <= 1 {
			delete(t.keys, ck)
		} else {
			u.opens--
			if u.by[o.Principal]--; u.by[o.Principal] <= 0 {
				delete(u.by, o.Principal)
			}
			t.keys[ck] = u
		}
	}
	if !o.Via.IsZero() {
		if t.via[o.Via]--; t.via[o.Via] <= 0 {
			delete(t.via, o.Via)
		}
	}
}

// neverRecovers reports whether client c is one session's, whose state ends
// with it.
func (t *Table) neverRecovers(c entity.ClientID) bool {
	t.cmu.Lock()
	defer t.cmu.Unlock()
	return t.known[c].recovery == entity.RecoverNever
}

// markShard lists shard s in client c's record, once: it commits before the
// answer granting c its first state there. A client added to a shard takes
// its grace instance as Done, so it owes no reclaim there.
func (t *Table) markShard(ctx context.Context, c entity.ClientID, s ShardID) error {
	t.cmu.Lock()
	k, ok := t.known[c]
	listed := slices.ContainsFunc(k.shards, func(m entity.ShardMark) bool { return m.Shard == s })
	t.cmu.Unlock()
	switch {
	case !ok:
		return ErrStaleClient
	case listed:
		return nil
	}
	rec, err := t.d.Clients.Get(ctx, c)
	if err != nil {
		return staleIfGone(err)
	}
	inst, _ := t.instance(s)
	m := entity.ShardMark{Shard: s, Done: inst}
	if i := slices.IndexFunc(rec.Shards, func(m entity.ShardMark) bool { return m.Shard == s }); i >= 0 {
		m = rec.Shards[i] // the record's own mark: one Done at this instance would forgive a reclaim the client still owes here
	} else if err := t.d.Clients.MarkShard(ctx, c, m); err != nil {
		return staleIfGone(err)
	}
	t.cmu.Lock()
	defer t.cmu.Unlock()
	t.noteMarkLocked(c, m)
	return nil
}

// findOpen finds the open ref names for who: its file and its reference's
// key. A reference is judged as resolve judges it; an ID that names no open
// is ErrBadState.
func (t *Table) findOpen(who Caller, ref OpenRef) (entity.FileID, refKey, error) {
	if ref.Kind != RefOpened {
		return entity.FileID{}, refKey{}, ErrBadState
	}
	f, err := fileOf(ref)
	if err != nil {
		return entity.FileID{}, refKey{}, err
	}
	if ref.Open == 0 {
		h, err := t.resolve(who, f, ref.State)
		return h.file, refKey{ref.State.Shard, ref.State.Token}, err
	}
	k, h, ok := t.opened(ref.Open)
	if !ok || !f.IsZero() && h.file != f {
		return entity.FileID{}, refKey{}, ErrBadState
	}
	return h.file, k, mine(who, h.client, h.sessioned)
}

// withOpen runs fn under the step of the file of the open ref names, once
// the open is found again there, as the request of the open's owner numbered
// q (nil: unnumbered), of kind req. The reference's
// sequence is judged in the owner's sequence, and who must be able to use the
// open: its opener, or its client's owner where the client protects its state.
func (t *Table) withOpen(who Caller, ref OpenRef, q *uint32, req seqReq, fn func(e *entry, o *open) error) error {
	presented := ref.State.Seq
	ref.State.Seq = 0
	f, _, err := t.findOpen(who, ref)
	if err != nil {
		return t.answerRevoked(who, ref, sequence.Opens, q, err)
	}
	return t.step(f, func(e *entry) error {
		// Found again under the step, so the sequence judged is the one the
		// change applies to.
		_, k, err := t.findOpen(who, ref)
		if err != nil {
			return t.answerRevoked(who, ref, sequence.Opens, q, err)
		}
		o := e.opens[k.token]
		if o == nil || o.parked != 0 || o.Clone != nil {
			return ErrBadState // a disconnected open is used again only once reconnected; a clone's hold, never
		}
		return t.sequenced(opensOwner(o.Owner), q, req, func(bool) error {
			if err := seqErr(o.Ref.Seq, presented); err != nil {
				return err
			}
			if !t.mayUse(o, who) {
				return ErrNotYours
			}
			return fn(e, o)
		})
	})
}

// seqReq is what a numbered request is to its owner's sequence.
type seqReq uint8

const (
	seqOther   seqReq = iota // any request but these two
	seqConfirm               // the owner's confirm
	seqOpen                  // an open, which replaces an unconfirmed owner's
)

func opensOwner(o LockOwner) sequence.Owner {
	return sequence.Owner{Client: o.Client, Kind: sequence.Opens, Name: string(o.Name)}
}

// numberedBy is the owner that numbers the requests on the state ref names
// on e, under its step: an open's owner of opens, a lock state's owner of
// locks, and none for other state.
func (e *entry) numberedBy(ref StateRef) sequence.Owner {
	switch {
	case ref.Type == StateOpen && e.opens[ref.Token] != nil:
		return opensOwner(e.opens[ref.Token].Owner)
	case ref.Type == StateLock && e.lstates[ref.Token] != nil:
		return locksOwner(e.lstates[ref.Token].owner)
	}
	return sequence.Owner{}
}

// sequenced runs fn as owner o's request numbered n, or as an unnumbered one
// for a nil n: a number other than the one o's sequence expects is
// ErrBadSeqID and runs nothing, and fn's answer then advances the sequence
// unless it is exempt. The owner is marked in flight from its check to its
// answer, so a second numbered request of the owner arriving between them is
// ErrDelay, and its retry is judged once the first has advanced the
// sequence: a check and the change it admits never separate.
//
// Until an owner of opens is confirmed, its open is usable by its confirm
// alone: any other request naming its state is ErrBadState and advances
// nothing, and a new open of the owner replaces it, taken as the owner's
// first whatever its number; fn is told it replaces, and releases the
// unconfirmed open first.
func (t *Table) sequenced(o sequence.Owner, n *uint32, req seqReq, fn func(replaces bool) error) error {
	if n == nil {
		return fn(false)
	}
	t.smu.Lock()
	if _, busy := t.inflight[o]; busy {
		t.smu.Unlock()
		return &DelayError{DelayConflict}
	}
	replaces := false
	if t.seqs.Unconfirmed(o) {
		switch req {
		case seqOpen:
			delete(t.seqs, o)
			replaces = true
		case seqOther:
			t.smu.Unlock()
			return ErrBadState
		}
	}
	if !t.seqs.Check(o, *n) {
		t.smu.Unlock()
		return ErrBadSeqID
	}
	t.inflight[o] = struct{}{}
	t.smu.Unlock()
	if t.checked != nil {
		t.checked()
	}
	err := fn(replaces)
	a := sequence.Granted
	switch {
	case exempt(err):
		a = sequence.Exempt
	case err != nil:
		a = sequence.Refused
	}
	t.smu.Lock()
	t.seqs.Answer(o, *n, a)
	delete(t.inflight, o)
	t.smu.Unlock()
	return err
}

// exempt reports whether a numbered request answered err keeps its owner's
// sequence where it was: it named no record of the owner's, as the client
// counts it, or state another client or principal holds (RFC 14 §2.8).
func exempt(err error) bool {
	return errors.Is(err, ErrStaleClient) || errors.Is(err, ErrStaleState) || errors.Is(err, ErrBadState) ||
		errors.Is(err, ErrNotYours) || errors.Is(err, ErrBadSeqID)
}

// decision: a refusal that reaches no table, the service or the table
// stopping, advances nothing, though RFC 21 §4.2's exempt list does not name
// one: no owner's sequence is reachable to move. Withdraw it if a client is
// seen looping on NFS4ERR_BAD_SEQID after a drain.
func (v opens) Refused(ctx context.Context, who Caller, ref OpenRef, o LockOwner, q Seqs, cause error) error {
	t := v.t
	if _, err := t.running(); err != nil {
		return err
	}
	if q.Owner == nil || exempt(cause) {
		return nil
	}
	if len(o.Name) > 0 {
		if o.Client != who.Client {
			return nil // another client's owner, as Open refuses it
		}
		return t.refused(opensOwner(o), *q.Owner, true)
	}
	if ref.Kind != RefOpened && ref.Kind != RefLocked {
		return nil
	}
	f, err := fileOf(ref)
	if err != nil {
		return nil
	}
	ref.State.Seq = 0
	h, err := t.resolve(who, f, ref.State)
	if errors.Is(err, ErrRevoked) {
		k := sequence.Opens
		if ref.Kind == RefLocked {
			k = sequence.Locks
		}
		return t.refusedRevoked(who, ref.State, k, *q.Owner)
	}
	if err != nil {
		return nil // a refused reference names no owner the request may move
	}
	who = who.as(h.client)
	var owner sequence.Owner
	found := false
	_ = t.step(h.file, func(e *entry) error {
		switch op, ls := e.opens[ref.State.Token], e.lstates[ref.State.Token]; {
		case ref.Kind == RefOpened && op != nil && t.mayUse(op, who):
			owner, found = opensOwner(op.Owner), true
		case ref.Kind == RefLocked && ls != nil && (ls.open == nil || t.mayUse(ls.open, who)):
			owner, found = locksOwner(ls.owner), true
		}
		return nil
	})
	if !found {
		return nil
	}
	return t.refused(owner, *q.Owner, false)
}

// refused answers owner o's request numbered n, refused before its step for
// a cause that advances: ErrBadSeqID out of sequence, ErrDelay while another
// request of o is between its check and its answer, and otherwise the
// owner's Next moved past n, as the step's own refusal moves it. An owner
// with no sequence stays new. An open of an owner whose first open is
// unconfirmed would replace that open, taken as the owner's first whatever
// its number, so a refused one leaves the owner as it stands.
//
// decision: a refusal naming the state of an owner of opens not yet
// confirmed advances it as the confirm's would, though the step answers any
// other request on such state ErrBadState, advancing nothing: the confirm is
// the only request a client sends there, and a request naming state carries
// no kind this call could tell apart. Answer ErrBadState there too if a
// client is seen sending another request before its confirm.
func (t *Table) refused(o sequence.Owner, n uint32, open bool) error {
	t.smu.Lock()
	defer t.smu.Unlock()
	switch _, busy := t.inflight[o]; {
	case busy:
		return &DelayError{DelayConflict}
	case open && t.seqs.Unconfirmed(o):
		return nil
	case !t.seqs.Check(o, n):
		return ErrBadSeqID
	}
	t.seqs.Answer(o, n, sequence.Refused)
	return nil
}

// refusedRevoked is refused for the request numbered n presenting s, a
// revoked reference: it moves the owner of kind k its revoked entry keeps,
// the one that numbers the requests on its state (RFC 14 §2.8 and §5.3). An
// entry keeping no such owner moves nothing, nor does a request from a
// principal who may not act on the state, as one on held state is
// ErrNotYours.
func (t *Table) refusedRevoked(who Caller, s StateRef, k sequence.Kind, n uint32) error {
	t.idx.Lock()
	r, ok := t.revoked[refKey{s.Shard, s.Token}]
	ok = ok && r.owner.Kind == k && t.mayAct(r.client, r.principal, who)
	t.idx.Unlock()
	if !ok {
		return nil
	}
	return t.refused(r.owner, n, false)
}

// answerRevoked is err, a refusal of the request numbered n (nil:
// unnumbered) presenting ref, made where the reference is resolved, before
// its owner's check: a revoked ref first moves the owner of kind k its
// revoked entry keeps (refusedRevoked), and that sequence's own refusal,
// ErrBadSeqID or ErrDelay, is answered in err's place.
func (t *Table) answerRevoked(who Caller, ref OpenRef, k sequence.Kind, n *uint32, err error) error {
	if n == nil || !errors.Is(err, ErrRevoked) {
		return err
	}
	if serr := t.refusedRevoked(who, ref.State, k, *n); serr != nil {
		return serr
	}
	return err
}

// confirmed reports whether o's owner has confirmed itself, or numbers no
// requests and has nothing to confirm.
func (t *Table) confirmed(o *open) bool {
	if !o.numbered {
		return true
	}
	t.smu.Lock()
	defer t.smu.Unlock()
	return !t.seqs.Unconfirmed(opensOwner(o.Owner))
}

// ownerConfirmed reports whether r's owner of opens numbers no requests or has
// confirmed itself: an open that will ask a confirm is offered no grant. Under
// the open's step a new owner has no slot yet, and one being replaced has had
// its slot dropped, so both read as unconfirmed.
func (t *Table) ownerConfirmed(r OpenRequest) bool {
	if r.Seqs.Owner == nil {
		return true
	}
	t.smu.Lock()
	defer t.smu.Unlock()
	o := opensOwner(r.Owner)
	_, ok := t.seqs[o]
	return ok && !t.seqs.Unconfirmed(o)
}

func (v opens) Holder(ctx context.Context, who Caller, o OpenRef) (entity.ClientID, error) {
	who, err := v.t.judge(who, o)
	return who.Client, err
}

// mayUse reports whether who may act through o.
func (t *Table) mayUse(o *open, who Caller) bool { return t.mayAct(o.Client, o.Principal, who) }

// mayAct reports whether who may act on state client c holds for principal
// p: as p, or as c's owner where c protects its state. The caller may hold
// idx.
func (t *Table) mayAct(c entity.ClientID, p entity.Principal, who Caller) bool {
	if who.Principal == p {
		return true
	}
	t.cmu.Lock()
	defer t.cmu.Unlock()
	owner := t.known[c].owner
	return !owner.IsZero() && who.Principal == owner
}

func (v opens) Downgrade(ctx context.Context, who Caller, ref OpenRef, q Seqs, access, deny entity.AccessMask) (uint32, error) {
	t := v.t
	if _, err := t.running(); err != nil {
		return 0, err
	}
	who, err := t.judge(who, ref)
	if err != nil {
		return 0, t.answerRevoked(who, ref, sequence.Opens, q.Owner, err)
	}
	var seq uint32
	err = t.withOpen(who, ref, q.Owner, seqOther, func(e *entry, o *open) (err error) {
		if err := t.active(who); err != nil {
			return err
		}
		if access&^o.Mode.Access != 0 || deny&^o.Mode.Deny != 0 || !o.mayDowngrade(access, deny) {
			return ErrInvalid
		}
		if seq, err = t.advance(e, o.Ref); err != nil {
			return err
		}
		o.Mode.Access, o.Mode.Deny = access, deny
		if o.asks != nil {
			o.asks = slices.DeleteFunc(o.asks, func(k shareAsk) bool { return k.access&^access != 0 || k.deny&^deny != 0 })
		}
		o.Ref.Seq = seq
		return nil
	})
	return seq, err
}

func (v opens) Update(ctx context.Context, who Caller, id entity.OpenID, u OpenUpdate) error {
	t := v.t
	sink, err := t.running()
	if err != nil {
		return err
	}
	var out outbox
	err = t.withOpen(who, OpenRef{Kind: RefOpened, Open: id}, nil, seqOther, func(e *entry, o *open) error {
		if u.Delete != nil && o.Mode.Access&entity.Delete == 0 {
			return ErrAccess
		}
		if u.Delete != nil && !o.Stream.IsZero() {
			return ErrInvalid // a stream's disposition, as its delete on close: see grantOpen
		}
		if u.Delete != nil && *u.Delete {
			switch held, err := t.d.Entries.HasEntries(ctx, o.share, e.file); {
			case err != nil:
				return err
			case held:
				return ErrNotEmpty
			}
		}
		was := o.Suspended
		o.Suspended = was&^u.Resume | u.Suspend
		wrote := o.Suspended != was && o.persistent()
		if wrote {
			if err := t.persist(ctx, e, o); err != nil {
				o.Suspended = was
				return err
			}
		}
		if err := t.keepPending(ctx, e, o, who, u.Delete); err != nil {
			o.Suspended = was
			if wrote {
				t.save(ctx, e, o) // the update is refused: the record goes back
			}
			return err
		}
		if u.Delete != nil {
			switch {
			case !*u.Delete:
				e.pending = nil
			case e.pending == nil:
				e.pending = pendingFrom(o, who.Principal)
				t.endWatches(e, &out)
			}
		}
		if u.WriteThrough != nil {
			o.WriteThrough = *u.WriteThrough || o.persistent()
		}
		return nil
	})
	out.raise(t, sink)
	return err
}

func (v opens) DeletePending(_ context.Context, f FileKey) (pending bool, err error) {
	t := v.t
	if _, err := t.running(); err != nil {
		return false, err
	}
	err = t.step(f.ID, func(e *entry) error {
		pending = e.pending != nil
		return nil
	})
	return pending, err
}

func (v opens) ConfirmOpen(ctx context.Context, who Caller, ref OpenRef, q Seqs) (uint32, error) {
	t := v.t
	if _, err := t.running(); err != nil {
		return 0, err
	}
	who, err := t.judge(who, ref)
	if err != nil {
		return 0, t.answerRevoked(who, ref, sequence.Opens, q.Owner, err)
	}
	var seq uint32
	err = t.withOpen(who, ref, q.Owner, seqConfirm, func(e *entry, o *open) error {
		k := opensOwner(o.Owner)
		t.smu.Lock()
		unconfirmed := t.seqs.Unconfirmed(k)
		t.smu.Unlock()
		if !unconfirmed {
			return ErrBadState // an owner with nothing to confirm
		}
		if err := t.active(who); err != nil {
			return err
		}
		n, err := t.advance(e, o.Ref)
		if err != nil {
			return err
		}
		o.Ref.Seq, seq = n, n
		t.smu.Lock()
		t.seqs.Confirm(k)
		t.smu.Unlock()
		return nil
	})
	return seq, err
}

func (v opens) Close(ctx context.Context, who Caller, ref OpenRef, q Seqs) (CloseResult, error) {
	t := v.t
	sink, err := t.running()
	if err != nil {
		return CloseResult{}, err
	}
	if who, err = t.judge(who, ref); err != nil {
		return CloseResult{}, t.answerRevoked(who, ref, sequence.Opens, q.Owner, err)
	}
	var res CloseResult
	var out outbox
	err = t.withOpen(who, ref, q.Owner, seqOther, func(e *entry, o *open) (err error) {
		if err := t.active(who); err != nil {
			return err
		}
		p, err := t.closePending(ctx, e, o)
		if err != nil {
			return err
		}
		if res.Orphan, err = t.unrecord(ctx, e, o); err != nil {
			if p != nil {
				t.savePending(ctx, e) // the close is refused: its delete pending goes back
			}
			return err
		}
		res.Unlink = t.closeOpen(ctx, e, o, p, &out)
		return nil
	})
	out.raise(t, sink)
	t.dropIdle(ctx, who.Client) // a notice client's last open closed leaves no record
	return res, err
}

func (v opens) Abandon(ctx context.Context, who Caller, ref OpenRef, prior *OpenPrior) (CloseResult, error) {
	t := v.t
	sink, err := t.running()
	if err != nil {
		return CloseResult{}, err
	}
	var res CloseResult
	var out outbox
	err = t.withOpen(who, ref, nil, seqOther, func(e *entry, o *open) (err error) {
		if prior != nil {
			// An upgrade is not written to the open's record, so the
			// record already holds prior.
			o.Mode.Access, o.Mode.Deny, o.Delete = prior.Access, prior.Deny, prior.Delete
			o.Ref.Seq = t.rewind(e, o.Ref, prior.Seq)
			return nil
		}
		if res.Orphan, err = t.unrecord(ctx, e, o); err != nil {
			return err
		}
		res.Unlink = t.closeOpen(ctx, e, o, nil, &out)
		return nil
	})
	out.raise(t, sink)
	return res, err
}

// unrecord deletes the durable record of o, of e, if it has one, and reports whether
// that left its file orphaned.
func (t *Table) unrecord(ctx context.Context, e *entry, o *open) (bool, error) {
	if !o.durable {
		return false, nil
	}
	if err := e.unsettled(); err != nil {
		return false, err
	}
	orphaned, err := t.d.Opens.Delete(ctx, o.share, o.opened(), o.ID)
	if merrs.IsNotFoundError(err) {
		return false, nil // an earlier delete answered an error landed
	}
	return orphaned.File != entity.FileID{}, err
}

// closeOpen drops o from e, its file's entry, under its step, with the lock
// states under it, their locks and their waiters, and the grant covering it
// if it was the last open covered; the waiters either frees go to out. A
// mark, which closePending answers, makes the file delete pending, which ends a
// directory's watches, and the last close of a delete-pending file returns the
// pending unlink.
func (t *Table) closeOpen(ctx context.Context, e *entry, o *open, mark *entity.DeleteRecord, out *outbox) *entity.DeleteRecord {
	if mark != nil {
		e.pending = mark
		t.endWatches(e, out)
	}
	freed := false
	for _, ls := range e.lstates {
		if ls.open == o {
			t.dropLockState(e, ls)
			freed = true
		}
	}
	freed = t.uncover(e, o) || freed
	t.dropOpen(e, o)
	if freed {
		t.serve(ctx, e, out)
	}
	return e.unlinkDue()
}

// decision: the step is released between the records' snapshot and the
// commit. The service keeps the file's admission lock from Durable to
// commit, so no call's open or close lands there; a timer step's close,
// which takes no admission lock, can, and commit deletes that open's record
// and raises what the close left in the file's one Closed.
// Run the unlink under the step, as a callback, if a caller is found that
// unlinks without that lock.
func (v opens) Durable(ctx context.Context, f FileKey) ([]entity.OpenRecord, func(bool), error) {
	t := v.t
	if _, err := t.running(); err != nil {
		return nil, nil, err
	}
	var recs []entity.OpenRecord
	var held []*open
	err := t.step(f.ID, func(e *entry) error {
		if err := e.unsettled(); err != nil {
			return err
		}
		for _, o := range e.opens {
			if o.Clone != nil {
				continue // the clone wrote its hold's record, and only its last batch deletes it
			}
			rec := t.recordOf(e, o)
			if rec.ID == 0 {
				// An NFS open's record is keyed by an ID it takes now; an
				// aborted unlink leaves the ID unused.
				id, err := t.nextOpenID(ctx)
				if err != nil {
					return err
				}
				rec.ID = id
			}
			recs, held = append(recs, rec), append(held, o)
		}
		for _, o := range held {
			o.unlinking = true
		}
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	commit := func(committed bool) {
		// One Closed for the file: what a timer step's close since the
		// snapshot left it, or, once the unlink took the last entry, the
		// orphan alone, as the name a pending unlink would remove is gone.
		var late CloseResult
		_ = t.step(f.ID, func(e *entry) error {
			for i, o := range held {
				o.unlinking = false
				if e.opens[o.Ref.Token] != o {
					// Closed by a timer step since the snapshot, which takes
					// no admission lock: its record is deleted here.
					late.Orphan = late.Orphan || o.late.Orphan
					if o.late.Unlink != nil {
						late.Unlink = o.late.Unlink
					}
					if committed {
						// decision: a failed delete is dropped, as releaseClient
						// drops it: the record stays a holder of its file until
						// the next start's grace end closes the records nobody
						// reclaimed. Report it to the service if a store outage
						// is shown to strand files.
						out, _ := t.d.Opens.Delete(ctx, f.Share, recs[i].File, recs[i].ID)
						late.Orphan = late.Orphan || !out.File.IsZero()
					}
					continue
				}
				if committed {
					if o.ID == 0 {
						o.ID = recs[i].ID
						t.nameByID(o)
					}
					o.durable = true
					if o.persistent() {
						// The unlink wrote the snapshot, over any change a call
						// with no admission lock made since, as an acknowledgement:
						// it is written again as it now stands.
						t.save(ctx, e, o)
					}
				}
			}
			if committed {
				e.unlinked = true
				late.Unlink = nil
			}
			return nil
		})
		if sink, err := t.running(); err == nil && (late.Orphan || late.Unlink != nil) {
			sink.Closed(f.ID, late)
		}
	}
	return recs, commit, nil
}

// decision: a second Releasing of a marked file is refused rather than
// answered as the first, so the two never share one mark that either's done
// would end under the other. Answer it idempotently if the service is found
// to call it twice for one release.
func (v opens) Releasing(ctx context.Context, f FileKey) (func(bool), error) {
	t := v.t
	if _, err := t.running(); err != nil {
		return nil, err
	}
	if _, begun := t.instance(f.Shard); !begun {
		return nil, &DelayError{DelayFrozen} // its durable opens are not yet held
	}
	err := t.step(f.ID, func(e *entry) error {
		switch {
		case e.releasing:
			return ErrReleasing
		case len(e.opens) > 0:
			return ErrFileOpen
		}
		e.releasing = true
		e.states++ // the mark keeps the entry
		return nil
	})
	if err != nil {
		return nil, err
	}
	// A committed release drops the file from the table: a delegation or a
	// lock state held with no open names a file that is gone, and a callback
	// waiter is told its wait ended, not granted. done ends its own mark
	// once: a second call never ends a later Releasing's.
	end := func(released bool) {
		var out outbox
		_ = t.step(f.ID, func(e *entry) error {
			if !e.releasing {
				return nil
			}
			e.releasing = false
			e.states--
			if released {
				for _, w := range e.waiters {
					if w.Wait == WaitCallback {
						out.over = append(out.over, waitOver{*w, false})
					}
				}
				for _, g := range e.grants {
					t.dropGrant(e, g)
				}
				for _, ls := range e.lstates {
					t.dropLockState(e, ls)
				}
			}
			return nil
		})
		if sink, err := t.running(); err == nil {
			out.raise(t, sink)
		}
	}
	var once sync.Once
	return func(released bool) { once.Do(func() { end(released) }) }, nil
}

// nameByID indexes o by the ID it took for its record, so the record is
// known held: grace's end closes only records no open holds.
func (t *Table) nameByID(o *open) {
	t.byID.set(o.ID, refKey{o.Ref.Shard, o.Ref.Token})
}

// nextOpenID issues an open's ID, unique across the installation and never
// reused.
func (t *Table) nextOpenID(ctx context.Context) (entity.OpenID, error) {
	n, err := t.d.Records.NextID(ctx, entity.IDOpen)
	return entity.OpenID(n), err
}

// closeOpensOf closes owner's opens here, as the table closes an open itself:
// what each close leaves the service to run goes to out.
func (t *Table) closeOpensOf(ctx context.Context, owner LockOwner, out *outbox) {
	for _, h := range t.heldBy(owner.Client) {
		if h.ref.Type != StateOpen {
			continue
		}
		_ = t.step(h.file, func(e *entry) error {
			if o := e.opens[h.ref.Token]; o != nil && sameOwner(o.Owner, owner) {
				t.closeByTable(ctx, e, o, out)
			}
			return nil
		})
	}
}

// closeByTable closes o, of e's file, under its step, with no Close to
// answer, and reports whether it did: what the close leaves the service to
// run goes to out. Its delete pending is written before its record is
// deleted, as Close writes them. A persistent open whose record's delete is
// refused stays, its delete pending taken back, for the timer to close at the
// next sweep: dropped here, it would be installed again at the next start,
// with its deny modes and locks. A live one is parked as already timed out,
// so no reconnect takes it back meanwhile.
func (t *Table) closeByTable(ctx context.Context, e *entry, o *open, out *outbox) bool {
	p, perr := t.closePending(ctx, e, o)
	orphan, err := t.unrecord(ctx, e, o)
	if err != nil && o.persistent() {
		if p != nil {
			t.savePending(ctx, e)
		}
		if o.parked == 0 {
			t.park(ctx, e, o, out)
			o.parked = max(t.d.Clock.Elapsed(), 1)
		}
		return false
	}
	if perr != nil {
		defer t.savePending(ctx, e) // the close is the table's, with no caller to refuse
	}
	r := CloseResult{Orphan: orphan}
	r.Unlink = t.closeOpen(ctx, e, o, p, out)
	if o.unlinking {
		o.late = r // the unlink's commit raises it, in its one Closed for the file
		return true
	}
	out.close(e.file, r)
	return true
}
