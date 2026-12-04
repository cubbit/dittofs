//go:build integration

package s3

import (
	"bytes"
	"context"
	"flag"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/cubbit/dittofs/pkg/remote"
)

// steadyFor is how long the steady-load row runs: RFC 4 §7.5's window of 10
// minutes by default, shorter for a hand run that only checks the row works.
var steadyFor = flag.Duration("remote.steady", 10*time.Minute, "how long BenchmarkSteadyLoad's row puts and gets")

const (
	steadyPool   = 8       // the row's limit, and its workers
	steadyBlock  = 1 << 20 // each worker's block
	steadyRounds = 6       // the planted twin's rounds
)

// At a fixed pool size, steadyPool workers each put and get a block of their
// own in a loop for the window, and the client opens no more connections than
// the pool size plus one per connection the service closed, both read from
// the client's own dialer and close counts. Its twin, idle=planted, keeps
// half the pool idle and runs in rounds, each worker holding a get's
// connection until every worker holds one, then all releasing at once: each
// round past the first reopens the half the client closed, so the bound is
// broken by construction, and the twin fails unless it sees it broken. Run it
// at -benchtime=1x: each sub-benchmark's body is one window, whatever b.N.
func BenchmarkSteadyLoad(b *testing.B) {
	b.Run(fmt.Sprintf("block=%s/workers=%d/idle=full", sizeName(steadyBlock), steadyPool), func(b *testing.B) {
		r := newBenchRig(b, steadyPool, 0)
		body := randomBytes(steadyBlock)
		sum := r.sum(body)

		// decision: the window is RFC 4 §7.5's measurement, not a wait for an
		// event: the bound must hold over the whole of a steady load, and no
		// event marks a load as steady.
		window, cancel := context.WithTimeout(b.Context(), *steadyFor)
		defer cancel()

		var ops atomic.Int64
		g, ctx := errgroup.WithContext(window)

		b.ResetTimer()

		for w := range steadyPool {
			g.Go(func() error {
				name := remote.Name{0: 3, 1: byte(w)}
				for {
					if err := r.s.Put(ctx, name, bytes.NewReader(body), steadyBlock, sum); err != nil {
						return steadyErr(window, "put", w, err)
					}
					if err := r.storeGet(ctx, name, remote.Range{}); err != nil {
						return steadyErr(window, "get", w, err)
					}
					ops.Add(1)
				}
			})
		}

		err := g.Wait()
		b.StopTimer()

		if err != nil {
			b.Fatal(err)
		}

		opened, closed := r.rec.opened.Load(), r.c.peerClosed.Load()
		b.ReportMetric(float64(opened), "conns-opened")
		b.ReportMetric(float64(closed), "service-closes")
		b.ReportMetric(float64(ops.Load()), "put-get-pairs")

		if opened > steadyPool+closed {
			b.Fatalf("over %v at %d workers, the client opened %d connections, want at most %d: the pool size %d plus the %d the service closed",
				*steadyFor, steadyPool, opened, steadyPool+closed, steadyPool, closed)
		}
	})

	b.Run(fmt.Sprintf("block=%s/workers=%d/idle=planted", sizeName(steadyBlock), steadyPool), func(b *testing.B) {
		r := newBenchRig(b, steadyPool, steadyPool/2)
		body := randomBytes(steadyBlock)
		sum := r.sum(body)
		ctx := b.Context()

		for w := range steadyPool {
			if err := r.s.Put(ctx, remote.Name{0: 4, 1: byte(w)}, bytes.NewReader(body), steadyBlock, sum); err != nil {
				b.Fatalf("putting worker %d's block: %v", w, err)
			}
		}

		b.ResetTimer()

		for round := range steadyRounds {
			var (
				held sync.WaitGroup // every worker's get holds its connection
				g    errgroup.Group
			)

			held.Add(steadyPool)

			for w := range steadyPool {
				g.Go(func() error {
					rc, _, err := r.s.Get(ctx, remote.Name{0: 4, 1: byte(w)}, remote.Range{})
					held.Done()

					if err == nil {
						// The body unread keeps the connection out of the
						// pool until every worker's is.
						held.Wait()
						_, err = io.Copy(io.Discard, rc)
						if cerr := rc.Close(); err == nil {
							err = cerr
						}
					}

					if err != nil {
						return fmt.Errorf("round %d: get by worker %d: %w", round, w, err)
					}

					return nil
				})
			}

			if err := g.Wait(); err != nil {
				b.Fatal(err)
			}
		}

		b.StopTimer()

		opened, closed := r.rec.opened.Load(), r.c.peerClosed.Load()
		b.ReportMetric(float64(opened), "conns-opened")
		b.ReportMetric(float64(closed), "service-closes")

		if opened <= steadyPool+closed {
			b.Fatalf("with %d of the %d connections kept idle, %d rounds opened %d connections, within the bound of %d (the pool size plus the %d the service closed): the bound cannot fail on an idle pool smaller than the limit",
				steadyPool/2, steadyPool, steadyRounds, opened, steadyPool+closed, closed)
		}
	})
}

// steadyErr is a worker's error from op, or nil once the window has ended,
// since every op in flight then fails on the window's context.
func steadyErr(window context.Context, op string, worker int, err error) error {
	if window.Err() != nil {
		return nil
	}

	return fmt.Errorf("%s by worker %d: %w", op, worker, err)
}
