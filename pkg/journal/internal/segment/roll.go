package segment

import (
	"fmt"
	"math"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/lockorder"
)

// Streams is the journal's append streams: Len of them, the stream of a file
// chosen once by the room of each (placement.go). All of them share one ledger, one spare
// pool and one descriptor cache, each keeping its own active segment and
// sealing and rolling on its own.
//
// decision: the slice needs no lock domain because it is never written
// after NewStreams builds it: the stream count is fixed at construction, and
// every later access reads the same pointers. Withdrawn the day a stream is
// ever added or removed past the build, which would need a domain of its own
// over the slice.
type Streams struct {
	s []*Stream
	// placed is the placement table: the one owner of which stream a file's
	// records append on, chosen once per file (placement.go).
	placed placement
}

// NewStreams returns n append streams over the ledger set, taking their
// segments from the pool and reading and writing them through cache. It
// panics on a nil dependency, as NewStream does, and on a count below one or
// above MaxUint32, for no header could carry a stream number of the kind. Every
// stream shares the set, the pool and the cache, so a file's roll and every
// other's draw on the one spare pool and the one footprint. The sink is built
// once per stream, by calling sink with the stream's number, so a consumer
// registers functions that reach the one stream's own state and no other's. It
// panics on a nil sink function.
func NewStreams(n int, identity core.JournalID, set *Set, pool *Pool, cache *Descriptors, sink func(no uint32) Sink) *Streams {
	if n < 1 || uint64(n) > math.MaxUint32 {
		// Below 1 and above the 32-bit column the header carries are one
		// refusal: no stream number the format spells could name a stream
		// of that count, and on a 32-bit int the plain upper comparison
		// would overflow before it refused.
		panic(fmt.Sprintf("segment: the stream count %d is below 1 or above MaxUint32, so no header could carry its stream numbers", n))
	}
	if sink == nil {
		panic("segment: the streams need a function that builds each one's durability sink")
	}
	ss := &Streams{s: make([]*Stream, n), placed: placement{where: make(map[core.FileID]int)}}
	for i := range ss.s {
		ss.s[i] = NewStream(uint32(i), identity, set, pool, cache, sink(uint32(i)))
	}
	return ss
}

// SetRecorder installs the lock-order recorder on every stream's append lock.
// It runs before the streams are shared — before any append takes a lock —
// and a nil recorder leaves every lock a plain one.
func (ss *Streams) SetRecorder(rec *lockorder.Recorder) {
	for _, s := range ss.s {
		s.SetRecorder(rec)
	}
}

// For returns the stream the file's appends belong to, once per file: the
// placement's one answer (placement.go), first chosen from the streams' room
// and then kept for the file's life. A file's records stay ordered on the one
// stream, so the file's append serialisation needs no cross-stream order.
//
// ponytail: one stream per file, so one hot file cannot use more than one
// stream while others idle. Upgrade to a per-file stream choice that spreads
// a hot file, once a profile shows one stream saturated while others sit
// idle. The room choice looks at what is written now only through the
// streams' room, so files written at the same time can land on one stream and
// share its one segment file, whose buffered writes a filesystem may
// serialise per file; the hash placement before it showed the cost:
// on ext4, 16 writers into one file ran at under half the rate of 16 files
// raw, and the journal on one stream at 0.44 to 0.85 of four streams (no
// sync; with a sync per write one stream was faster). Many concurrent files
// spread about evenly over the hash, and one hot file keeps one stream under
// any policy, so a few concurrent files are where a collision costs; a sticky
// choice that balances the files each stream holds would not fix that, since
// it counts idle files beside busy ones. Upgrade to a placement that balances
// on recent write activity once traces show concurrent writers colliding on
// a stream while others idle.
func (ss *Streams) For(file core.FileID) *Stream {
	return ss.s[ss.IndexFor(file)]
}

// IndexFor returns the number of the stream the file's appends belong to:
// the same choice For draws, so a caller that keys its own per-stream state
// beside the stream — the admission's room grant among them — can never name
// a stream other than the one the appends land on. The choice is made here,
// once: the first interest the journal takes in a file places it, and the
// answer stands for the file's life.
func (ss *Streams) IndexFor(file core.FileID) int {
	return ss.place(file)
}

// StreamIndex is IndexFor's hash over a journal of streams streams, for a
// caller with no Streams in hand that must name the stream a file will land
// on.
func StreamIndex(file core.FileID, streams int) int {
	// FNV-1a 64 over the file's identifier, written inline: no allocation,
	// deterministic across processes, and the offset basis and the prime
	// are the function's own.
	id := file.Bytes()
	h := uint64(14695981039346656037)
	for _, b := range id {
		h ^= uint64(b)
		h *= 1099511628211
	}
	return int(h % uint64(streams))
}

// Stream returns stream i, for the callers that walk the streams rather than
// a file's own: 0 <= i < Len, and no other.
func (ss *Streams) Stream(i int) *Stream {
	return ss.s[i]
}

// Len returns how many streams the journal appends over.
func (ss *Streams) Len() int {
	return len(ss.s)
}

// OnEnd registers fn as the consumer of every stream's end events: each stream
// hands its own over, so fn can see events of any of them. It must be called
// before the first append of any stream, and panics past one, as Stream.OnEnd
// does. Events can arrive concurrently: a seal running behind a stream hands
// its event over from its own goroutine.
func (ss *Streams) OnEnd(fn func(EndEvent)) {
	for _, s := range ss.s {
		s.OnEnd(fn)
	}
}

// OnStop registers fn as the consumer of every stream's stop, as Stream.OnStop
// does: fn can see the stop of any stream, and the call panics past the first
// append of any.
func (ss *Streams) OnStop(fn func(error)) {
	for _, s := range ss.s {
		s.OnStop(fn)
	}
}

// OnRollSeal registers fn as the consumer of every stream's roll seal, as
// Stream.OnRollSeal does: fn can see the predecessor seal of any stream. It
// must be called before the first append of any stream, and panics past one.
func (ss *Streams) OnRollSeal(fn func(core.SegmentID)) {
	for _, s := range ss.s {
		s.OnRollSeal(fn)
	}
}

// Close closes every stream. It answers nil today, for a stream's close has no
// failure of its own; the error stays in the signature for the group's close
// to join.
func (ss *Streams) Close() error {
	// Two phases, so the set is never half closed: every stream stops
	// admitting appends and reads first, then each is drained.
	type begun struct {
		ref   Ref
		began bool
	}
	b := make([]begun, len(ss.s))
	for i, s := range ss.s {
		b[i].ref, b[i].began = s.beginClose()
	}
	for i, s := range ss.s {
		if b[i].began {
			s.finishClose(b[i].ref)
		}
	}
	return nil
}
