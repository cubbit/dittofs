package offload

import (
	"errors"
	"sync"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/workqueue"
)

// Failures is one binding's count of each file's consecutive failed passes
// (RFC 8 §6.3 O6), kept in the binding's policy state rather than on the work
// queue's entry, so it outlives the entry being dropped and re-derived. Only
// NewFailures makes one, and it is reached only through its methods, under its
// lock, since a binding's passes run concurrently and offloadDue reads the
// counts meanwhile.
//
// decision: the count is kept whole and never capped: the five-failures
// threshold, past which a file is a health condition naming it, is the
// condition's to apply when it reads Count. Five is fixed, not a setting, as
// it decides only when a file's failures are reported, never what is retried,
// and the backoff already spaces the passes (RFC 8 §6.3 O6). Lower it if a
// stuck file goes unreported for longer than the oldest-unoffloaded alert
// would catch it.
type Failures struct {
	mu sync.Mutex
	n  map[entity.FileID]int
}

// NewFailures is a binding's count, with no file failing.
func NewFailures() *Failures {
	return &Failures{n: map[entity.FileID]int{}}
}

// Failed counts one more failed pass of file, and answers its count.
func (f *Failures) Failed(file entity.FileID) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.n[file]++
	return f.n[file]
}

// Reset forgets file's failed passes, and answers the count it forgot: a pass
// that ends the file Done does, and the binding's offload source will for a
// file it removes, which no pass offers again; until it does, a removed
// failing file stays counted.
func (f *Failures) Reset(file entity.FileID) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := f.n[file]
	delete(f.n, file)
	return n
}

// Count is file's consecutive failed passes.
//
// decision: only tests read it until the binding's offload source hands the
// counts to offloadDue and the health condition; nothing else holds its
// signature until then.
func (f *Failures) Count(file entity.FileID) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.n[file]
}

// failing is how many files have a failed pass not yet reset.
func (f *Failures) failing() int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return int64(len(f.n))
}

// account records each file's result in fs: a Done resets the file's count,
// and a Retry that carries an error counts one more failed pass, unless the
// error is a put the pass's end cut in the syncer's queue.
//
// decision: a pass-wide error, a failed capture or a carve's, counts one
// failed pass against every file of the pass, as D11 of the offload plan
// asks: the pass cannot tell which file caused it. Answer it uncounted if a
// healthy file is seen to reach five through another's fault.
//
// decision: a put the pass's end cut while it waited for a worker is not
// counted: the wait is the store's and the other flows', no fault of the
// file's, like a throttled put; nor is a later state of that pass that
// failed on the ended context. A file whose put keeps waiting until the run's
// deadline is seen by the oldest-unoffloaded alert, not by the five. Any
// other failure counts, a pass the run's deadline cut included, so a file
// whose passes keep overrunning reaches five; so does one cut by a stop or a
// removal, whose count the process or the binding drops with it.
//
// decision: a Retry with no error is not counted: an offer the limit may have
// cut, a file the offer or a commit at K left out, each stays Dirty with no
// fault of its own, so it is no failed pass. A Throttled result never counts
// (RFC 8 §6.3 O6); Run answers a throttled put alone Throttled, never Retry. The work
// queue still backs every Retry off; only the count O6 reports by is spared.
// Count such a Retry if a file is seen to stay Dirty past its passes with no
// error to show for it.
func (fs *Failures) account(files []File, rs []workqueue.Result) {
	for i, f := range files {
		switch r := rs[i]; {
		case r.Outcome == workqueue.Done:
			fs.Reset(f.ID)
		case r.Outcome == workqueue.Retry && r.Err != nil && !errors.Is(r.Err, errQueued):
			fs.Failed(f.ID)
		}
	}
}

// passResult is the label engine_offload_passes_total counts a pass under: the
// worst of its files' outcomes, a Retry worse than a Throttled.
func passResult(rs []workqueue.Result) string {
	result := resultDone
	for _, r := range rs {
		switch r.Outcome {
		case workqueue.Done:
		case workqueue.Throttled:
			if result == resultDone {
				result = resultThrottled
			}
		default:
			return resultRetry
		}
	}
	return result
}

// queued reports whether a put of the assembly was cut while it waited in the
// syncer's queue.
func (a *assembly) queued() bool {
	for _, err := range a.failed {
		if errors.Is(err, errQueued) {
			return true
		}
	}
	return false
}
