package node

import (
	"context"
	"log/slog"
	"time"

	"github.com/cubbit/dittofs/pkg/health/monitor"
	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metrics"
	"github.com/prometheus/client_golang/prometheus"
)

var foldSecondsSpec = metrics.Spec{Name: "metadata_fold_seconds", Buckets: metrics.Background,
	Help: "Time one fold turn took to fold every delta it found, its FoldDeltas calls until one answered no more."}

const (
	// foldInterval is the fold's wait between turns, counted from the start
	// of the turn before. A second keeps a busy directory's unfolded deltas to
	// about a second of its writes, and is well inside the watchdog's idle
	// period, so the wait itself keeps the loop live.
	foldInterval = time.Second
	// stepFold names the fold's loop.
	stepFold = "fold"
	// The unfolded gauge's kinds.
	kindDirTime = "dirtime"
	kindUsage   = "usage"
)

// folder is the fold's series and the state only its loop touches.
type folder struct {
	fault storeFault
	// unfolded is the deltas the last turn that finished its work left, by
	// kind: dirtime, a directory's time deltas, and usage.
	unfolded *prometheus.GaugeVec
	// seconds is the time of each turn that folded everything it found.
	seconds prometheus.Observer
	// running, when set, answers a FoldDeltas call a turn stopped waiting on
	// past storeBound, which may still commit.
	running <-chan error
	// turned, when set, is called at the end of each turn with what each of
	// its FoldDeltas calls that answered within storeBound folded.
	turned func([]metadata.Folded)
}

func newFolder() folder {
	return folder{unfolded: prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "dittofs_metadata_unfolded_deltas",
		Help: "Deltas the metadata fold left unfolded at the end of its last finished turn, by kind: " +
			"usage, every share's usage deltas; dirtime, the time deltas of the directories written since the node started. " +
			"A directory's time deltas from before the start are not counted until it is written again.",
	}, []string{"kind"})}
}

// The fold is the shard primary's background work over the store's deltas
// (RFC 16 §4.4). A create, link, unlink or rename writes a time delta under
// its directory, and every change to usage writes a usage delta under its
// shard, rather than rewriting one record every writer would conflict on;
// a read of a directory's attributes and a share's Usage then read every delta
// not yet folded. The fold adds them into the directory's record and the shard's
// totals, so those reads stay short. On one node the node is every shard's
// primary.
//
// foldLoop runs a fold turn at once and then one every foldInterval on the
// node's clock until ctx ends, reporting each to loop.
func (n *Node) foldLoop(ctx context.Context, loop *monitor.Loop) {
	for {
		next := n.cfg.Clock.After(foldInterval)
		n.foldTurn(ctx, loop)
		select {
		case <-ctx.Done():
			return
		case <-next:
		}
		loop.Idle()
	}
}

// foldTurn calls the store's FoldDeltas, again at once while it answers
// More, so a backlog is cleared within one turn, and sets the unfolded
// gauge from the call that finds no more. Each call is one batch, bounded by
// storeBound on the node's clock and reported to loop as a turn, as the
// sweep's are, and as there, at most one call is outstanding however long
// the store hangs.
//
// ponytail: a stopped fold is visible in its incident logs and in the gauge
// that stops falling. Raise a health condition once an operator must see a
// stuck fold from the health call.
func (n *Node) foldTurn(ctx context.Context, loop *monitor.Loop) {
	w := &n.fold
	var calls []metadata.Folded
	if w.turned != nil {
		defer func() { w.turned(calls) }()
	}
	if w.running != nil {
		select {
		case err := <-w.running:
			n.cfg.Logger.Debug("fold: a call past its bound settled", "error", err)
			w.running = nil
		default:
			w.fault.summarize(ctx, n, stepFold)
			return
		}
	}
	start := n.cfg.Clock.Elapsed()
	for ctx.Err() == nil {
		var fd metadata.Folded
		running, err := n.bounded(ctx, func(ctx context.Context) error {
			got, err := n.meta.Nodes().FoldDeltas(ctx)
			fd = got
			return err
		})
		loop.Turn()
		w.running = running
		if err != nil {
			w.fault.observed(ctx, n, stepFold, err, slog.Attr{})
			return
		}
		calls = append(calls, fd)
		for _, f := range fd.Failed {
			n.cfg.Logger.Warn("fold: a directory's deltas did not fold", "share", f.Share, "dir", f.Dir, "error", f.Err)
		}
		if !fd.More {
			w.unfolded.WithLabelValues(kindDirTime).Set(float64(fd.UnfoldedTimes))
			w.unfolded.WithLabelValues(kindUsage).Set(float64(fd.UnfoldedUsage))
		}
		if fd.Recounted > 0 {
			n.cfg.Logger.Warn("fold: repaired directories whose subdirectory count fell below zero", "directories", fd.Recounted)
		}
		if !fd.More {
			w.seconds.Observe((n.cfg.Clock.Elapsed() - start).Seconds())
			w.fault.observed(ctx, n, stepFold, nil, slog.Attr{})
			return
		}
	}
}
