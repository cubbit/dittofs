package metadata

import (
	"errors"
	"strings"
	"time"

	"github.com/cubbit/dittofs/pkg/metadata/kv"
	"github.com/cubbit/dittofs/pkg/metadata/kv/codec"
	"github.com/cubbit/dittofs/pkg/metadata/kv/keys"
	"github.com/cubbit/dittofs/pkg/metrics"
	"github.com/prometheus/client_golang/prometheus"
)

// Metrics has the store export its series (RFC 16 §8.1) in reg and derive
// its health conditions (§8.3). A store opened without it exports nothing and
// measures nothing.
func Metrics(reg *metrics.Registry) Option {
	return func(s *Store) { s.reg = reg }
}

// The store's series. Their label values are closed sets: op is a key kind's
// name (kindOps), area a key layout group (kindAreas), call a kv.Call, and
// kind on codec errors one of codecKinds.
var (
	txnKeysSpec = metrics.Spec{Name: "metadata_txn_keys", Labels: []string{"op", "kind"}, Buckets: metrics.Count,
		Help: "Keys one transaction read (Get, GetMany, Versions, Before and the records a Scan yielded) and, for an update, wrote, " +
			"by op, the kind of the first key the transaction wrote, or read when it wrote none."}
	txnRetriesSpec = metrics.Spec{Name: "metadata_txn_retries_total", Labels: []string{"op"},
		Help: "Attempts run again after a conflict, by op, as metadata_txn_keys names it."}
	txnConflictsSpec = metrics.Spec{Name: "metadata_txn_conflicts_total", Labels: []string{"area"},
		Help: "Attempts that ended in a conflict, by the key layout group of the transaction's first key: file, share, namespace or server, or none when it touched no key."}
	kvSecondsSpec = metrics.Spec{Name: "metadata_kv_seconds", Labels: []string{"call"}, Buckets: metrics.Request,
		Help: "Time the store waited on one KV call, by call: a read, or the commit of an update's last attempt."}
	kvFailuresSpec = metrics.Spec{Name: "metadata_kv_failures_total",
		Help: "Transactions the KV failed, the count the store's health reads: ended on an error of the backend's rather than " +
			"the transaction's own, and not on a conflict, a cancelled context or a transaction past the backend's limits."}
	txnEntriesSpec = metrics.Spec{Name: "metadata_txn_entries", Buckets: metrics.Count,
		Help: "Keys one update's last attempt set or deleted, the count the backend's entries limit bounds."}
	txnBytesSpec = metrics.Spec{Name: "metadata_txn_bytes", Buckets: metrics.Size,
		Help: "Bytes one update's last attempt counted toward the backend's transaction size limit, conflict ranges included."}
	txnEntriesLimitSpec = metrics.Spec{Name: "metadata_txn_entries_limit",
		Help: "The keys one transaction may set or delete; 0 when the backend sets no limit."}
	txnBytesLimitSpec = metrics.Spec{Name: "metadata_txn_bytes_limit",
		Help: "The bytes one transaction may count, conflict ranges included."}
	formatVersionSpec = metrics.Spec{Name: "metadata_format_version",
		Help: "The store format the store was opened at."}
	codecErrorsSpec = metrics.Spec{Name: "metadata_codec_errors_total", Labels: []string{"kind"},
		Help: "Transactions that ended on a stored value that did not decode, by kind: version, truncated, trailing or malformed."}
)

// codecKinds is each codec refusal with its label, in the order they are
// tested.
var codecKinds = []struct {
	err   error
	label string
}{
	{codec.ErrVersion, "version"},
	{codec.ErrTruncated, "truncated"},
	{codec.ErrTrailing, "trailing"},
	{errMalformed, "malformed"},
}

// The labels of a transaction that touched no key, and of a byte that is no
// kind.
const (
	opNone  = "none"
	opOther = "other"
)

// kinds is the values a key's first byte takes.
const kinds = 1 << 8

// kindOps is each key kind's op label: its name, in lower case, indexed by
// kv.Done's Kind, the kind plus one.
var kindOps = func() (ops [1 + kinds]string) {
	ops[0] = opNone
	for b := range kinds {
		name, ok := keys.KindName(byte(b))
		switch {
		case !ok:
			name = opOther
		case name == "":
			name = "store"
		}
		ops[1+b] = strings.ToLower(name)
	}
	return ops
}()

// decision: a transaction's op and area are read from its first key, since
// the store's operations do not name themselves to the KV, and naming each of
// its transactions would touch every view. The first key a transaction writes
// is its subject's record: a file's for a create, a client's for an open. The
// area is the key layout group the kind belongs to, which the kind's code
// already says. Overturned when the store's operations run under the profiler
// labels of RFC 16 §7.3, which name the operation: op takes that label then.
func kindArea(kind int) string {
	switch b := byte(kind - 1); {
	case kind == 0:
		return opNone
	case b == keys.KindF:
		return areaFile
	case b == keys.KindS:
		return areaShare
	case b >= keys.KindC && b <= keys.KindNS:
		return areaNamespace
	default:
		return areaServer
	}
}

// The key layout groups, as RFC 16 §4's key table sorts the kinds.
const (
	areaFile      = "file"
	areaShare     = "share"
	areaNamespace = "namespace"
	areaServer    = "server"
)

// kindSeries is one op's series.
type kindSeries struct {
	read, written prometheus.Observer
	retries       prometheus.Counter
	conflicts     prometheus.Counter // the area's, kindArea of the op's kind
}

// storeMetrics is a kv.Observer that records into the store's series. Every
// series a transaction records into is resolved at construction, so
// recording is an observe or an add, with no label lookup.
type storeMetrics struct {
	byKind   [1 + kinds]kindSeries // indexed by kv.Done's Kind
	calls    [kv.NumCalls]prometheus.Observer
	entries  prometheus.Observer
	bytes    prometheus.Observer
	codec    []prometheus.Counter // codecKinds' series, in its order
	failures prometheus.Counter
	health   *storeHealth
}

func newStoreMetrics(reg *metrics.Registry, lim kv.TxnLimits, format uint64, h *storeHealth) *storeMetrics {
	m := &storeMetrics{
		entries:  reg.Histogram(txnEntriesSpec).WithLabelValues(),
		bytes:    reg.Histogram(txnBytesSpec).WithLabelValues(),
		failures: reg.Counter(kvFailuresSpec).WithLabelValues(),
		health:   h,
	}
	keys, retries, conflicts := reg.Histogram(txnKeysSpec), reg.Counter(txnRetriesSpec), reg.Counter(txnConflictsSpec)
	// decision: every op's series is exported from the start, at zero: about
	// 60 kinds, so near 2,000 series of txn_keys, within RFC 25 §2.5's
	// budget, in exchange for no label lookup on a transaction.
	for kind := range m.byKind {
		op := kindOps[kind]
		m.byKind[kind] = kindSeries{
			read:      keys.WithLabelValues(op, "read"),
			written:   keys.WithLabelValues(op, "written"),
			retries:   retries.WithLabelValues(op),
			conflicts: conflicts.WithLabelValues(kindArea(kind)),
		}
	}
	secs := reg.Histogram(kvSecondsSpec)
	for c := range kv.NumCalls {
		m.calls[c] = secs.WithLabelValues(c.String())
	}
	codecs := reg.Counter(codecErrorsSpec)
	for _, k := range codecKinds {
		m.codec = append(m.codec, codecs.WithLabelValues(k.label))
	}
	reg.Gauge(txnEntriesLimitSpec).WithLabelValues().Set(float64(lim.TxnEntries))
	reg.Gauge(txnBytesLimitSpec).WithLabelValues().Set(float64(lim.TxnBytes))
	reg.Gauge(formatVersionSpec).WithLabelValues().Set(float64(format))
	return m
}

func (m *storeMetrics) Begin() { m.health.begin() }

func (m *storeMetrics) Call(c kv.Call, d time.Duration) { m.calls[c].Observe(d.Seconds()) }

func (m *storeMetrics) Done(d kv.Done) {
	if m.health.done(d) {
		m.failures.Inc()
	}
	k := &m.byKind[d.Kind]
	c := d.Counts
	k.read.Observe(float64(c.Gets + c.Versions + c.Befores + c.Scanned))
	if d.Update {
		written := c.Sets + c.Deletes
		k.written.Observe(float64(written))
		m.entries.Observe(float64(written))
		m.bytes.Observe(float64(d.Bytes))
	}
	if d.Attempts > 1 {
		k.retries.Add(float64(d.Attempts - 1))
	}
	if d.Conflicts > 0 {
		k.conflicts.Add(float64(d.Conflicts))
	}
	if d.Err != nil {
		for i, k := range codecKinds {
			if errors.Is(d.Err, k.err) {
				m.codec[i].Inc()
				break
			}
		}
	}
}
