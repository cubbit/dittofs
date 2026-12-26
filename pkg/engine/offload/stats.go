package offload

import (
	"maps"
	"sync"
	"time"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
)

// Stats is one binding's offload series, which every pass of the binding
// adds to and the engine will read (RFC 8 §14). Only NewStats makes one, and it
// is reached only through its methods, under its lock, since a binding's
// passes run concurrently.
type Stats struct {
	mu     sync.Mutex
	carver map[entity.NamespaceID]CarverStats
}

// CarverStats is RFC 2 §2.3's carver_ series of one namespace, each derived
// from what Cut handed back.
type CarverStats struct {
	Bytes       int64 // carver_bytes_total: bytes cut
	Chunks      int64 // carver_chunks_total: chunks emitted
	MaxChunks   int64 // carver_max_chunks_total: chunks cut at Max
	ShortChunks int64 // carver_short_chunks_total: chunks below Min, each at a real end
	HeldBytes   int64 // carver_held_bytes_total: bytes left uncut at an artificial end
	Stretches   int64 // carver_stretches_total: Cut calls
	// ReaderErrors and EmitErrors are carver_errors_total by source; an
	// error Cut makes itself, such as a short buffer, counts as the reader's.
	ReaderErrors, EmitErrors int64
	// UpToMin and UpToTarget are carver_chunk_size_bytes' buckets at Min and
	// Target: the chunks of at most that many bytes. Its bucket at Max is
	// Chunks, as no chunk is larger, and its sum Bytes.
	UpToMin, UpToTarget int64
	// Duration is carver_duration_seconds' sum, Stretches its count: the
	// engine reports a duration histogram as a count and a sum. It times
	// each Cut whole, emit included, which is carve time while emit only
	// hands a chunk on; take emit's time out once Assemble folds inside it.
	Duration time.Duration
}

// NewStats is a binding's series, empty.
func NewStats() *Stats {
	return &Stats{carver: map[entity.NamespaceID]CarverStats{}}
}

// Carver is a copy of the carver_ series, by namespace.
//
// decision: only tests read it until a binding's offload source copies it
// into the engine's Stats, so nothing else holds its signature until then.
func (s *Stats) Carver() map[entity.NamespaceID]CarverStats {
	s.mu.Lock()
	defer s.mu.Unlock()
	return maps.Clone(s.carver)
}

// addCarver adds one pass's carver_ series to namespace ns's.
func (s *Stats) addCarver(ns entity.NamespaceID, c CarverStats) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.carver[ns]
	t.add(c)
	s.carver[ns] = t
}

// add sums b into a, field by field.
func (a *CarverStats) add(b CarverStats) {
	a.Bytes += b.Bytes
	a.Chunks += b.Chunks
	a.MaxChunks += b.MaxChunks
	a.ShortChunks += b.ShortChunks
	a.HeldBytes += b.HeldBytes
	a.Stretches += b.Stretches
	a.ReaderErrors += b.ReaderErrors
	a.EmitErrors += b.EmitErrors
	a.UpToMin += b.UpToMin
	a.UpToTarget += b.UpToTarget
	a.Duration += b.Duration
}
