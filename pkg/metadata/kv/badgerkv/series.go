package badgerkv

import (
	"github.com/prometheus/client_golang/prometheus"

	"github.com/cubbit/dittofs/pkg/metrics"
)

var (
	syncsSpec = metrics.Spec{
		Name:   "metadata_badger_syncs_total",
		Help:   "Syncs the embedded store's group commit ran, by file: mem for a memtable WAL, vlog for a value-log file, dir for the store's directory. A file nothing wrote since its last sync is skipped and not counted.",
		Labels: []string{"file"},
	}
	syncSecondsSpec = metrics.Spec{
		Name:    "metadata_badger_sync_seconds",
		Help:    "Time the embedded store's group commit took to sync the files one group of commits wrote.",
		Buckets: metrics.Request,
	}
)

// syncSeries is the syncer's series, resolved once when the store opens.
type syncSeries struct {
	mem, vlog, dir prometheus.Counter
	seconds        prometheus.Observer
}

// newSyncSeries registers the syncer's series in reg, or keeps them
// unregistered when reg is nil.
func newSyncSeries(reg *metrics.Registry) syncSeries {
	var syncs *prometheus.CounterVec
	var seconds *prometheus.HistogramVec
	if reg != nil {
		syncs, seconds = reg.Counter(syncsSpec), reg.Histogram(syncSecondsSpec)
	} else {
		syncs = prometheus.NewCounterVec(prometheus.CounterOpts{Name: syncsSpec.Name, Help: syncsSpec.Help}, syncsSpec.Labels)
		seconds = prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: syncSecondsSpec.Name, Help: syncSecondsSpec.Help}, nil)
	}
	return syncSeries{
		mem:     syncs.WithLabelValues("mem"),
		vlog:    syncs.WithLabelValues("vlog"),
		dir:     syncs.WithLabelValues("dir"),
		seconds: seconds.WithLabelValues(),
	}
}

// file is the sync counter of a file of kind, one of fileKinds.
func (s syncSeries) file(kind string) prometheus.Counter {
	if kind == ".vlog" {
		return s.vlog
	}
	return s.mem
}
