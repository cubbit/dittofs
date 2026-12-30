package offload

import (
	"context"
	"io"
	"iter"
	"log/slog"
	"time"

	"github.com/cubbit/dittofs/pkg/carver"
	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/syncer"
	"github.com/cubbit/dittofs/pkg/transform"
	"github.com/cubbit/dittofs/pkg/transform/keys"
)

// Offers is a share's journal handle, as the pass calls it: one call offers
// every captured file's dirty content, one Capture or many (RFC 1 §3.3).
type Offers interface {
	OffloadMany(ctx context.Context, files []journal.Capture, limit, widen int64,
		fn func(ctx context.Context, offers []journal.Offer, report func(id journal.FileID, offloaded []journal.Extent) error) error) error
}

// Store is the metadata store's content view, as the pass calls it: what a
// run's bytes cover now, the put intent recorded before each block's put,
// each block's commit and the abandonment of an attempt's intent, and the key
// budget a commit is planned within.
type Store interface {
	CoveringRecords(ctx context.Context, share entity.ShareID, file entity.FileID, off, n int64) iter.Seq2[entity.Span, error]
	Intend(ctx context.Context, ns entity.NamespaceID, name entity.BlockName, i entity.Intent) error
	Commit(ctx context.Context, bc entity.BlockCommit) (entity.CommitResult, error)
	Abandon(ctx context.Context, ns entity.NamespaceID, names []entity.BlockName) error
	Budget() entity.Budget
}

// Carver is the carver, as the pass calls it: one Cut per stretch, one fold
// per pass, a chunk's ID recomputed as its put reads it, and a block's name
// minted per put attempt.
type Carver interface {
	Cut(r io.Reader, base int64, s carver.Settings, buf []byte, realEnd bool,
		emit func(carver.Chunk, []byte) error) (consumed int64, err error)
	ChunkID(s carver.Settings, p []byte) entity.ChunkHash
	BlockName(scope entity.NamespaceID, nonce [nonceLen]byte, chain [32]byte, ids []entity.ChunkHash) entity.BlockName
	NewFold(c carver.AssemblerConfig) (Fold, error)
}

// Fold is the block assembler's fold, as the pass calls it (RFC 2 §5): each
// chunk added in file order, file after file, and the pass finished once.
type Fold interface {
	Add(c carver.ChunkInfo) ([]carver.BlockPlan, carver.Disposition)
	Finish(now time.Time) (last *carver.BlockPlan, held bool)
}

// Material is the key provider's Current, as the pass calls it: the
// namespace's current material of one kind, read from its store
// configuration's provider (RFC 5 §2.5).
type Material interface {
	Current(ctx context.Context, ns entity.NamespaceID, kind string) (keys.MaterialID, error)
}

// Chain is the transform chain of a namespace's store configuration, as the
// pass calls it: pinned once per put attempt (RFC 5 §3.1).
type Chain interface {
	Pin(ctx context.Context, ns entity.NamespaceID) (transform.Attempt, error)
}

// Puts builds a block's put into one of its namespace's configuration's
// stores, refusing a store that is not one of them (RFC 4 §4.3, RFC 5 §3.2).
type Puts interface {
	NewPut(ns entity.NamespaceID, store syncer.StoreID, name remote.Name, nonce [nonceLen]byte,
		pin transform.Attempt, src iter.Seq2[remote.Chunk, error]) (Put, error)
}

// Put is one block's put across the syncer's tries: its Attempt is what the
// flow's Upload runs, and once one has stored the block, Stored is each
// chunk's range in it and the census its header carries (RFC 4 §4.3).
type Put interface {
	Attempt(ctx context.Context, m remote.Meter) error
	Stored() (ranges []remote.ChunkRange, census []transform.Encoded)
}

// Flow is the share's syncer flow, as the pass calls it: one Upload per put
// attempt, which retries within the syncer's own bound (RFC 3 §1.3).
type Flow interface {
	Upload(ctx context.Context, name remote.Name, size int64, attempt func(ctx context.Context, m remote.Meter) error) error
}

// Clock is the node's time, which a tail's age and each state's deadline are
// measured on.
type Clock interface {
	Now() time.Time
	After(d time.Duration) <-chan struct{}
}

// Deps is what a pass runs over: the ports the binding's engine fills.
type Deps struct {
	Offers   Offers
	Store    Store
	Carver   Carver
	Material Material
	Chain    Chain
	Puts     Puts
	Clock    Clock
	// Rand is the cryptographic source each put attempt's nonce is read
	// from: crypto/rand.Reader, or a seeded source in a test. A short read
	// fails the attempt, never a weaker nonce.
	Rand io.Reader
	// Tracer opens each pass's root span, as the engine's Tracer does: the
	// span named op, with attrs, under the span ctx carries, which a pass's
	// ctx, the work scheduler's, never does. An unsampled pass's span must
	// allocate nothing (RFC 25 §6.3).
	Tracer func(ctx context.Context, op string, attrs ...slog.Attr) (context.Context, func(err error))
}

// File is one file of a pass, with its oldest dirty write, which every chunk
// the pass carves from it takes as its age and which ages each of its tails.
// The zero time is older than any maximum age, so every tail of the file is
// cut.
//
// ponytail: one time per file, so a fresh tail of a file with older dirty
// bytes elsewhere is cut early, and a short block holding a fresh chunk may go
// out before it must. Take a time per extent once the journal offers one.
type File struct {
	ID     entity.FileID
	Oldest time.Time
}

// Pass is one pass over one share's files, as its caller hands it to Run.
// Every exported field is set; Run checks none of them.
type Pass struct {
	Share        entity.ShareID
	Files        []File // the share's own: Capture commits them under its binding
	Limit, Widen int64  // the bounds handed to OffloadMany
	// Namespace is the share's write namespace and Settings its chunking
	// settings, both as the binding checked them: every chunk of the pass is
	// cut and named under them, whatever the share's records say meanwhile.
	Namespace entity.NamespaceID
	Settings  carver.Settings
	// WriteNamespace is the share's write namespace now, which each block's
	// intent compares with Namespace.
	WriteNamespace func() entity.NamespaceID
	Store          syncer.StoreID // the store the share's binding puts into
	Flow           Flow           // the binding's flow on Store
	// HeaderCap is the block format's largest header, which each put's
	// charge to the flow adds to its bodies' bound (RFC 3 §1.3).
	HeaderCap int64
	// Intent is the put intent each block records before its put: the
	// shard, the primary epoch and the node epoch the pass runs under.
	Intent entity.Intent
	MaxAge time.Duration // the share's offload.max_age: a tail this old is cut, a short last block this old put
	// BlockTarget is the carried bytes a block closes at: the remote
	// settings' block_target, which the binding fills. The fold refuses
	// one under carver.MinBlockTarget.
	BlockTarget int64
	Stats       *Stats // the binding's, which the pass adds its series to
	// Failures is the binding's count of each file's failed passes, which
	// the pass updates from each file's result (RFC 8 §6.3 O6).
	Failures *Failures

	// Capture takes the files' guards in file-identity order, syncs them and
	// commits their pending existence, and answers each file's Through, the
	// version that commit covered, with the function that releases the
	// guards. On an error it holds no guard.
	Capture func(ctx context.Context, files []entity.FileID) (throughs []journal.Capture, unlock func(), err error)
	// Guard takes the guards of files, sorted by identity and distinct, in
	// that order, for one block's commit, and answers the function that
	// releases them; on an error it holds none. A self-fenced node refuses
	// it, as it refuses the capture, so it commits nothing.
	Guard func(ctx context.Context, files []entity.FileID) (unlock func(), err error)
	// Register records the offers in the caller's pass registry. The pass
	// calls it while it still holds the files' guards, and calls the release
	// it answers once, when the pass returns.
	Register func(offers []journal.Offer) (release func())
	// Removed reports that every extent the pass was offered is covered by
	// a recorded removal of higher version: the pass, which asks it once
	// inside the offer before its first block's intent, then puts nothing
	// and ends each file Done (RFC 8 §8.3).
	Removed func() bool

	// carved, when a test sets it, is handed each chunk the pass carves.
	carved func(carver.ChunkInfo) error
	// planned, when a test sets it, is handed each plan the pass takes to
	// Intent, before its intent.
	planned func(carver.BlockPlan) error
}
