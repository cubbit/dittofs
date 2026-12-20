package badgerkv

import (
	"strconv"

	"github.com/prometheus/client_golang/prometheus"
)

// The store's own series, read from Badger at each scrape.
var (
	lsmBytesDesc = prometheus.NewDesc("dittofs_metadata_badger_lsm_bytes",
		"Bytes of the metadata store's LSM tables on disk: the sum of every level's tables.", nil, nil)
	levelTablesDesc = prometheus.NewDesc("dittofs_metadata_badger_level_tables",
		"Tables in each level of the metadata store's LSM tree.", []string{"level"}, nil)
	levelBytesDesc = prometheus.NewDesc("dittofs_metadata_badger_level_bytes",
		"Bytes of the tables in each level of the metadata store's LSM tree.", []string{"level"}, nil)
	levelLimitDesc = prometheus.NewDesc("dittofs_metadata_badger_level_bytes_limit",
		"The size Badger's compaction aims each level of the metadata store's LSM tree at, levels 1 to 6: level 0 is compacted on its table count.", []string{"level"}, nil)
	cacheHitsDesc = prometheus.NewDesc("dittofs_metadata_badger_cache_hits_total",
		"Lookups the metadata store's Badger cache answered, by cache: block, or index when Badger keeps an index cache.",
		[]string{"cache"}, nil)
	cacheMissesDesc = prometheus.NewDesc("dittofs_metadata_badger_cache_misses_total",
		"Lookups the metadata store's Badger cache did not answer, by cache: block, or index when Badger keeps an index cache.",
		[]string{"cache"}, nil)
	freeBytesDesc = prometheus.NewDesc("dittofs_metadata_badger_free_bytes",
		"Free space an unprivileged writer has on the filesystem holding the metadata store, as the store last read it for its floor.", nil, nil)
	freeLimitDesc = prometheus.NewDesc("dittofs_metadata_badger_free_bytes_limit",
		"The free space below which the metadata store refuses a commit that writes a key, by kind: write, or freeing for a commit marked as freeing space.",
		[]string{"kind"}, nil)
	commitRefusalsDesc = prometheus.NewDesc("dittofs_metadata_badger_commit_refusals_total",
		"Commits the metadata store refused, before Badger saw them, with free space below their floor, by kind: write, or freeing for a commit marked as freeing space.",
		[]string{"kind"}, nil)
)

// The kind label's values: a commit that writes a key, and one marked as
// freeing space.
const (
	kindWrite   = "write"
	kindFreeing = "freeing"
)

// Describe and Collect make the store a prometheus.Collector, which the node
// registers when its KV is a Store.
func (s *Store) Describe(ch chan<- *prometheus.Desc) {
	for _, d := range []*prometheus.Desc{lsmBytesDesc, levelTablesDesc, levelBytesDesc, levelLimitDesc, cacheHitsDesc, cacheMissesDesc,
		freeBytesDesc, freeLimitDesc, commitRefusalsDesc} {
		ch <- d
	}
}

// Collect reads Badger's per-database figures, its levels and its caches,
// and, for a store on disk, its free space against its floors and the
// commits they refused. A closed store yields none.
//
// decision: Badger's expvar figures are not read. Its reads, writes,
// compactions and memtable gets are process-wide counters, summed over every
// database the process opens, so they would not be this store's. The ones it
// keys by directory are the sizes Size reads: the LSM's, which the levels give
// fresher, and the value log's, which holds no value (Open caps every value
// below ValueThreshold) and reads the 2 GiB its open file is preallocated to.
// Collect the counters only if Badger keys them by database.
func (s *Store) Collect(ch chan<- prometheus.Metric) {
	if s.enter() != nil {
		return
	}
	defer s.leave()
	var lsm int64
	for _, l := range s.db.Levels() {
		level := strconv.Itoa(l.Level)
		lsm += l.Size
		ch <- prometheus.MustNewConstMetric(levelTablesDesc, prometheus.GaugeValue, float64(l.NumTables), level)
		ch <- prometheus.MustNewConstMetric(levelBytesDesc, prometheus.GaugeValue, float64(l.Size), level)
		// Badger compacts level 0 on its table count and sets it no byte target.
		if l.TargetSize > 0 {
			ch <- prometheus.MustNewConstMetric(levelLimitDesc, prometheus.GaugeValue, float64(l.TargetSize), level)
		}
	}
	// The levels' sum, not Size's, which Badger measures once a minute.
	ch <- prometheus.MustNewConstMetric(lsmBytesDesc, prometheus.GaugeValue, float64(lsm))
	if m := s.db.BlockCacheMetrics(); m != nil {
		cacheSeries(ch, "block", m.Hits(), m.Misses())
	}
	// Badger keeps an index cache only when IndexCacheSize is set.
	if m := s.db.IndexCacheMetrics(); m != nil {
		cacheSeries(ch, "index", m.Hits(), m.Misses())
	}
	if r := s.room; r != nil {
		ch <- prometheus.MustNewConstMetric(freeBytesDesc, prometheus.GaugeValue, float64(r.current()))
		ch <- prometheus.MustNewConstMetric(freeLimitDesc, prometheus.GaugeValue, float64(r.floor), kindWrite)
		ch <- prometheus.MustNewConstMetric(freeLimitDesc, prometheus.GaugeValue, float64(r.freeing), kindFreeing)
		ch <- prometheus.MustNewConstMetric(commitRefusalsDesc, prometheus.CounterValue, float64(r.refusedWrite.Load()), kindWrite)
		ch <- prometheus.MustNewConstMetric(commitRefusalsDesc, prometheus.CounterValue, float64(r.refusedFreeing.Load()), kindFreeing)
	}
}

func cacheSeries(ch chan<- prometheus.Metric, cache string, hits, misses uint64) {
	ch <- prometheus.MustNewConstMetric(cacheHitsDesc, prometheus.CounterValue, float64(hits), cache)
	ch <- prometheus.MustNewConstMetric(cacheMissesDesc, prometheus.CounterValue, float64(misses), cache)
}
