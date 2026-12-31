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
	mu       sync.Mutex
	carver   map[entity.NamespaceID]CarverStats
	pipeline PipelineStats
}

// The pipeline's states, as engine_pipeline_state_seconds and
// engine_pipeline_retries_total label them.
const (
	stateCapture  = "capture"
	stateCarve    = "carve"
	stateAssemble = "assemble"
	stateIntent   = "intent"
	statePut      = "put"
	stateCommit   = "commit"
	stateMark     = "mark"
)

// A pass's results, as engine_offload_passes_total labels them.
const (
	resultDone      = "done"
	resultThrottled = "throttled"
	resultRetry     = "retry"
)

// PipelineStats is RFC 8 §14's pipeline series of one binding, each field
// named for the engine's Stats field it is copied into.
type PipelineStats struct {
	// OffloadPasses is engine_offload_passes_total by result: done when every
	// file was Done, retry when any was Retry, throttled otherwise.
	OffloadPasses map[string]int64
	// PipelineStateSeconds is engine_pipeline_state_seconds by state: each
	// pass's capture, carve and assemble time, and each block's intent, put,
	// commit and mark time, on the binding's clock.
	PipelineStateSeconds map[string]StateTime
	// PipelineRetries is engine_pipeline_retries_total by state: each failed
	// try of a step, whether it was tried again or ended its block or pass.
	PipelineRetries map[string]int64
	// AttemptsAbandoned is engine_attempts_abandoned_total: the attempts given
	// up once their intent was tried. IntentsAbandoned is
	// engine_intents_abandoned_total: those whose abandonment transaction the
	// pipeline then ran to its end, an intent never recorded or one a commit
	// with its reply lost consumed included, as the store answers both alike.
	AttemptsAbandoned, IntentsAbandoned int64
	// FailingFiles is engine_failing_files: the files with a failed pass that
	// no Done has reset since, each offered in passes of its own; a Throttled
	// pass or a Retry with no error leaves a file counted.
	FailingFiles int64
	// IntentMissing is engine_intent_missing_total: the commits that found
	// their intent gone.
	IntentMissing int64
}

// StageBusy is each stage's busy time so far, carve, assemble, put and
// commit, the time its state's series sums: engine_stage_busy_ratio is its
// growth over the reader's window, which the reader divides by.
//
// decision: only tests read it until a binding's offload source copies it
// into the engine's Stats, so nothing else holds its signature until then.
func (t PipelineStats) StageBusy() map[string]time.Duration {
	out := map[string]time.Duration{}
	for _, s := range []string{stateCarve, stateAssemble, statePut, stateCommit} {
		out[s] = t.PipelineStateSeconds[s].Total
	}
	return out
}

// StateTime is one state's time, as a histogram's count and sum.
type StateTime struct {
	Count int64
	Total time.Duration
}

// observe adds one stay of d in state.
func (t *PipelineStats) observe(state string, d time.Duration) {
	if t.PipelineStateSeconds == nil {
		t.PipelineStateSeconds = map[string]StateTime{}
	}
	st := t.PipelineStateSeconds[state]
	st.Count++
	st.Total += d
	t.PipelineStateSeconds[state] = st
}

// retry counts one failed try in state.
func (t *PipelineStats) retry(state string) {
	if t.PipelineRetries == nil {
		t.PipelineRetries = map[string]int64{}
	}
	t.PipelineRetries[state]++
}

// add sums b into t, field by field.
func (t *PipelineStats) add(b PipelineStats) {
	for k, n := range b.OffloadPasses {
		if t.OffloadPasses == nil {
			t.OffloadPasses = map[string]int64{}
		}
		t.OffloadPasses[k] += n
	}
	for k, st := range b.PipelineStateSeconds {
		if t.PipelineStateSeconds == nil {
			t.PipelineStateSeconds = map[string]StateTime{}
		}
		sum := t.PipelineStateSeconds[k]
		sum.Count += st.Count
		sum.Total += st.Total
		t.PipelineStateSeconds[k] = sum
	}
	for k, n := range b.PipelineRetries {
		if t.PipelineRetries == nil {
			t.PipelineRetries = map[string]int64{}
		}
		t.PipelineRetries[k] += n
	}
	t.AttemptsAbandoned += b.AttemptsAbandoned
	t.IntentsAbandoned += b.IntentsAbandoned
	t.FailingFiles = b.FailingFiles // a gauge: copied, not summed; addPipeline sets it
	t.IntentMissing += b.IntentMissing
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
	// error Cut makes itself, such as a short buffer, counts as the reader's,
	// and a put the pass's end cut in the syncer's queue, which ends the
	// carve, counts as the emit's.
	ReaderErrors, EmitErrors int64
	// UpToMin and UpToTarget are carver_chunk_size_bytes' buckets at Min and
	// Target: the chunks of at most that many bytes. Its bucket at Max is
	// Chunks, as no chunk is larger, and its sum Bytes.
	UpToMin, UpToTarget int64
	// Duration is carver_duration_seconds' sum, Stretches its count: the
	// engine reports a duration histogram as a count and a sum. It times
	// each Cut less the time its emit took, where the pass folds each chunk.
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

// Pipeline is a copy of the pipeline's series.
//
// decision: only tests read it until a binding's offload source copies it
// into the engine's Stats, so nothing else holds its signature until then.
func (s *Stats) Pipeline() PipelineStats {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out PipelineStats
	out.add(s.pipeline)
	return out
}

// addPipeline adds one pass's pipeline series, and sets the failing files'
// gauge from fs, read under the series' lock so the last pass to add sets it.
func (s *Stats) addPipeline(t PipelineStats, fs *Failures) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pipeline.add(t)
	s.pipeline.FailingFiles = fs.failing()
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
