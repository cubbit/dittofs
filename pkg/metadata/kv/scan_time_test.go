package kv_test

import (
	"context"
	"iter"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cubbit/dittofs/pkg/metadata/kv"
	"github.com/cubbit/dittofs/pkg/metadata/kv/badgerkv"
)

// slowKV delays each record a scan of the KV under it yields by as many
// milliseconds as the prefix's first byte.
type slowKV struct{ kv.KV }

func (s slowKV) View(ctx context.Context, fn func(kv.Reader) error) error {
	return s.KV.View(ctx, func(r kv.Reader) error { return fn(slowReader{r}) })
}

type slowReader struct{ kv.Reader }

func (r slowReader) Scan(prefix, after []byte) iter.Seq2[kv.KeyValue, error] {
	return func(yield func(kv.KeyValue, error) bool) {
		for row, err := range r.Reader.Scan(prefix, after) {
			time.Sleep(time.Duration(prefix[0]) * time.Millisecond)

			if !yield(row, err) {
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
				// Opened on the test's clock: a goroutine of a store opened
				// outside it would close a channel a read here waits on,
				// which synctest refuses.
				s, err := badgerkv.Open(badgerkv.Options{})
				if err != nil {
					t.Fatal(err)
				}

				defer func() {
					if err := s.Close(); err != nil {
						t.Error(err)
					}
				}()

				if err := s.Update(t.Context(), func(tx kv.Txn) error {
					for _, prefix := range [][]byte{fast, slow} {
						for i := range byte(3) {
							if err := tx.Set([]byte{prefix[0], i}, []byte("v")); err != nil {
								return err
							}
						}
					}

					return nil
				}); err != nil {
					t.Fatal(err)
				}

				obs := &scanTimes{}
				o := &kv.Observed{KV: slowKV{s}, Observer: obs}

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
