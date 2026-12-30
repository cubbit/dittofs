package adaptertest

import (
	"encoding/binary"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"os"
	"runtime"
	"runtime/metrics"
	"slices"
	"strconv"
	"strings"
	"testing"

	"go.opentelemetry.io/otel/trace"

	"github.com/cubbit/dittofs/pkg/adapter"
)

// The allocation gate every pipeline's benchmark ends in (RFC 20 §6.10): a record's
// allocations and goroutines counted over many runs, held to a number checked in.

// gateRuns is how many times AllocsPerRecord runs a case, past AllocsPerRun's warm-up.
const gateRuns = 1000

// AllocsPerRecord is the allocations of one run, averaged over gateRuns of them. run
// sends one record of the case called name, reads what answers it, allocates nothing
// itself, and returns once the record's requests have ended on the server, so that the
// last run's tail is counted. Over the same runs, the warm-up's included, each record
// starts one goroutine, its request's or its chain's, by the runtime's count of
// goroutines created, and leaves none running; t fails otherwise (RFC 20 §6.9, §6.10; RFC
// 24 §6.1).
//
// decision: both goroutine counts are the process's, averaged over the runs and rounded
// down as AllocsPerRun rounds its count, so a goroutine the process starts elsewhere
// meanwhile, a timer's, or the last run's own still returning, is not charged to a
// record, and a goroutine a request starts or leaves on fewer than every run passes.
// Overturned if a request is seen to start or leave one on some runs only.
func AllocsPerRecord(t *testing.T, name string, run func() error) float64 {
	t.Helper()
	before, live := goroutinesStarted(), runtime.NumGoroutine()
	n := testing.AllocsPerRun(gateRuns, func() {
		if err := run(); err != nil {
			t.Fatal(err)
		}
	})
	if g := (goroutinesStarted() - before) / (gateRuns + 1); g != 1 {
		t.Errorf("%s starts %d goroutines per record, want one: its request's or its chain's", name, g)
	}
	if g := (runtime.NumGoroutine() - live) / (gateRuns + 1); g > 0 {
		t.Errorf("%s leaves %d goroutines running per record once its requests have ended, want none", name, g)
	}
	return n
}

// goroutinesStarted is the runtime's count of the goroutines the process has started.
func goroutinesStarted() uint64 {
	s := []metrics.Sample{{Name: "/sched/goroutines-created:goroutines"}}
	metrics.Read(s)
	return s[0].Value.Uint64()
}

// Unsampled is the tracing of a server that samples one request in a hundred with tr
// and rejects each one it is sent, a connection's setup included: every trace ID has bit
// 63 of its low eight bytes set, which the ratio rule rejects (RFC 20 §6.10).
func Unsampled(tr trace.Tracer) adapter.Deps {
	return adapter.Deps{Tracer: tr, SampleRatio: 0.01, TraceIDs: func() (id trace.TraceID) {
		binary.BigEndian.PutUint64(id[:8], rand.Uint64())
		binary.BigEndian.PutUint64(id[8:], rand.Uint64()|1<<63)
		return id
	}}
}

// CheckAllocs fails t unless counted, the allocations per record of each case by its
// name, is what file has checked in: a line for each case, its name and its number, and
// lines that start with "#". A number may only fall, so a case below its own fails too,
// until the number is lowered.
func CheckAllocs(t *testing.T, file string, counted map[string]float64) {
	t.Helper()
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if err := differ(string(b), counted); err != nil {
		t.Errorf("against %s:\n%v", file, err)
	}
}

// differ names each case whose count is not the one text checks in, and each of
// text's that was not counted. It is nil when there is none.
func differ(text string, counted map[string]float64) error {
	var errs []error
	want := map[string]float64{}
	for line := range strings.Lines(text) {
		if strings.HasPrefix(line, "#") {
			continue
		}
		name, number, _ := strings.Cut(strings.TrimSpace(line), " ")
		n, err := strconv.ParseFloat(number, 64)
		if err != nil {
			errs = append(errs, fmt.Errorf("%q is no case and its number", line))
			continue
		}
		want[name] = n
	}
	for _, name := range slices.Sorted(maps.Keys(counted)) {
		n := counted[name]
		switch w, ok := want[name]; {
		case !ok:
			errs = append(errs, fmt.Errorf("%s allocates %v times per record, and has no number", name, n))
		case n > w:
			errs = append(errs, fmt.Errorf("%s allocates %v times per record, past the %v checked in", name, n, w))
		case n < w:
			errs = append(errs, fmt.Errorf("%s allocates %v times per record, below the %v checked in: lower it", name, n, w))
		}
		delete(want, name)
	}
	for _, name := range slices.Sorted(maps.Keys(want)) {
		errs = append(errs, fmt.Errorf("%s has a number and is no case: remove it", name))
	}
	return errors.Join(errs...)
}
