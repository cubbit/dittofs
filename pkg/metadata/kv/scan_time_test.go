package kv_test

import (
	"context"
	"iter"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cubbit/dittofs/pkg/metadata/kv"
)

// slowKV is a KV whose views scan rows records, each taking the backend as
// many milliseconds as the prefix's first byte. A real store does not serve
// here: its background goroutines live outside the test's clock, and a fault
// wrapper delays a scan once, not at each record.
type slowKV struct {
	kv.KV
	rows int
}

func (s slowKV) View(_ context.Context, fn func(kv.Reader) error) error {
	return fn(slowReader{rows: s.rows})
}

type slowReader struct {
	kv.Reader
	rows int
}

func (r slowReader) Scan(prefix, _ []byte) iter.Seq2[kv.KeyValue, error] {
	return func(yield func(kv.KeyValue, error) bool) {
		for range r.rows {
			time.Sleep(time.Duration(prefix[0]) * time.Millisecond)

			if !yield(kv.KeyValue{Key: prefix}, nil) {
				return
			}
		}
	}
}

// scanTimes is an Observer keeping the time of each scan.
type scanTimes struct{ times []time.Duration }

func (*scanTimes) Begin()       {}
func (*scanTimes) Done(kv.Done) {}

func (s *scanTimes) Call(c kv.Call, d time.Duration) {
	if c == kv.CallScan {
		s.times = append(s.times, d)
	}
}

// Each scan is timed for its own reads of the backend alone, not for its
// caller's work between two rows nor for the other scan of the transaction,
// whether the caller reads the two in turns or one in the other's loop body.
// The clock is the test's, so the times are exact.
func TestObservedTimesEachScanApart(t *testing.T) {
	const ms = time.Millisecond

	fast, slow := []byte{1}, []byte{10}

	for _, tc := range []struct {
		name string
		read func(kv.Reader) error
		want []time.Duration // by rising time
	}{
		{
			name: "in turns",
			read: func(r kv.Reader) error {
				nextFast, stopFast := iter.Pull2(r.Scan(fast, nil))
				defer stopFast()

				nextSlow, stopSlow := iter.Pull2(r.Scan(slow, nil))
				defer stopSlow()

				for range 3 {
					_, _, _ = nextFast()
					_, _, _ = nextSlow()

					time.Sleep(100 * ms)
				}

				return nil
			},
			want: []time.Duration{3 * ms, 30 * ms},
		},
		{
			name: "nested",
			read: func(r kv.Reader) error {
				for _, err := range r.Scan(fast, nil) {
					if err != nil {
						return err
					}

					for _, err := range r.Scan(slow, nil) {
						if err != nil {
							return err
						}

						time.Sleep(100 * ms)
					}
				}

				return nil
			},
			want: []time.Duration{3 * ms, 30 * ms, 30 * ms, 30 * ms},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				obs := &scanTimes{}
				o := &kv.Observed{KV: slowKV{rows: 3}, Observer: obs}

				if err := o.View(t.Context(), tc.read); err != nil {
					t.Fatal(err)
				}

				slices.Sort(obs.times)

				if !slices.Equal(obs.times, tc.want) {
					t.Errorf("scans timed %v, want %v", obs.times, tc.want)
				}
			})
		})
	}
}
