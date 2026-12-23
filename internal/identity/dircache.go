package identity

import (
	"bytes"
	"container/list"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"

	"github.com/cubbit/dittofs/internal/identity/directory"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metrics"
	"github.com/cubbit/dittofs/pkg/vfs/vfserr"
)

// ponytail: the TTLs and the slot wait are constants. Make them settings
// when an operator shows a directory that needs others.
const (
	dirFound    = 5 * time.Minute  // how long a positive answer is fresh
	dirNotFound = 30 * time.Second // how long a "no such entry" answer is fresh
	dirSlotWait = 5 * time.Second  // how long a query waits for a slot, the client's query timeout
)

// ponytail: the cache holds 65 536 entries and lets 64 queries run at once,
// fixed bounds rather than a share of RFC 24's connection-state pool. An
// entry is one answer, but a closure's entry holds its every group, up to the
// client's 1 024, so the answers held reach 65 536 times the closure size:
// about 20 million for users in 300 groups. Charge both to that pool when it
// is built, counting a closure's groups toward it, or size them from a
// measured directory's load.
const (
	dirEntries  = 1 << 16
	dirInFlight = 64
)

// dirLookupsSpec counts directory lookups by question and by how each was
// answered.
var dirLookupsSpec = metrics.Spec{
	Name:   "identity_directory_lookups_total",
	Help:   "Directory lookups, by question and result.",
	Labels: []string{"question", "result"},
}

// dirSecondsSpec times each query sent to the directory.
var dirSecondsSpec = metrics.Spec{
	Name:    "identity_directory_seconds",
	Help:    "Directory query latency.",
	Buckets: metrics.Request,
}

// dirEvictionsSpec counts the entries the cache evicted at its bound.
var dirEvictionsSpec = metrics.Spec{
	Name: "identity_directory_evictions_total",
	Help: "Directory cache entries evicted, least recently used first, at the cache's bound.",
}

// dirKey is a question: what a lookup is by and the value it asks, a name
// folded as principal names compare, a SID or an entry ID as its bytes. A
// closure's key asks "what are this user's groups", by is zero and value is
// the user's entry ID, never its name, so two principals never share one
// closure.
type dirKey struct {
	by      directory.Key
	closure bool
	value   string
}

// dirEntry is the directory's last answer to one question, positive or "no
// such entry", and when it was given. A closure's answer is positive and
// holds its groups.
type dirEntry struct {
	key    dirKey
	ans    directory.Answer
	groups []directory.Answer
	found  bool
	at     time.Time
}

// asker asks the directory one question: the entry that answers it, a
// closure's groups, and whether any entry answered.
type asker func(context.Context) (directory.Answer, []directory.Answer, bool, error)

// fresh reports whether e may answer at now without asking the directory.
func (e *dirEntry) fresh(now time.Time) bool {
	ttl := dirFound
	if !e.found {
		ttl = dirNotFound
	}
	return now.Sub(e.at) < ttl
}

// servable reports whether e may answer at now, past its TTL, once a query
// for it has failed: a positive answer no older than the TTL plus grace. A nil
// e, never answered, is not servable.
func (e *dirEntry) servable(now time.Time, grace time.Duration) bool {
	return e != nil && e.found && now.Sub(e.at) <= dirFound+grace
}

// dirCache is the server's cache of one directory client's answers, built
// with the client and dropped with it, so a changed record starts empty.
//
// ponytail: one directory cache per node, so N nodes ask the directory N
// times. Share answers through the metadata store when the directory's query
// rate shows it.
type dirCache struct {
	client  *directory.Client
	clock   Clock
	tracer  trace.Tracer
	lookups *prometheus.CounterVec
	seconds prometheus.Observer
	evicted prometheus.Counter

	slots   chan struct{}   // the queries running, dirInFlight at most
	waiting atomic.Int32    // the queries waiting for a slot
	out     outage          // directory_unreachable
	life    context.Context // the probe loop's, ended by Close
	end     context.CancelFunc

	mu      sync.Mutex
	entries map[dirKey]*list.Element // of *dirEntry
	asking  map[string]*sidQuery     // the SID queries in flight, by SID
	flights map[string]*lookupCall   // the other queries in flight, by key
	calls   map[*call]struct{}       // every query running
	settled *sync.Cond               // on mu, broadcast as a query returns
	closed  bool                     // Close ran
	recent  *list.List               // most recently used first
	sid     []byte                   // the domain SID, once read
	reading atomic.Bool              // an apply's domain SID read runs
	wake    chan struct{}            // an apply asking a read in backoff to read now
}

// newDirCache is a cache of c's answers, observed through d's clock,
// registry and tracer.
func newDirCache(c *directory.Client, d Deps) *dirCache {
	tracer := d.Tracer
	if tracer == nil {
		tracer = noop.NewTracerProvider().Tracer("")
	}
	life, end := context.WithCancel(context.Background())
	dc := &dirCache{
		life:    life,
		end:     end,
		client:  c,
		clock:   d.Clock,
		tracer:  tracer,
		lookups: counter(d.Metrics, dirLookupsSpec),
		seconds: histogram(d.Metrics, dirSecondsSpec).WithLabelValues(),
		evicted: counter(d.Metrics, dirEvictionsSpec).WithLabelValues(),
		slots:   make(chan struct{}, dirInFlight),
		entries: map[dirKey]*list.Element{},
		asking:  map[string]*sidQuery{},
		flights: map[string]*lookupCall{},
		calls:   map[*call]struct{}{},
		recent:  list.New(),
		wake:    make(chan struct{}, 1),
	}
	dc.settled = sync.NewCond(&dc.mu)
	return dc
}

// histogram is spec registered on reg, or an unregistered one for a nil reg.
func histogram(reg *metrics.Registry, spec metrics.Spec) *prometheus.HistogramVec {
	if reg != nil {
		return reg.Histogram(spec)
	}
	return prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: spec.Name, Help: spec.Help}, spec.Labels)
}

// Close ends each query no lookup waits for any more and the probe loop,
// and waits for them, then closes the client once the lookups running on it
// return. A query a lookup still waits for runs on, as the client's
// questions do, and is ended at once if every lookup leaves it.
func (c *dirCache) Close() {
	c.mu.Lock()
	c.closed = true
	for w := range c.calls {
		if w.waiters == 0 {
			w.cancel()
		}
	}
	for c.abandoned() {
		c.settled.Wait()
	}
	c.mu.Unlock()
	c.end()
	c.out.close()
	c.client.Close()
}

// abandoned reports whether a query no lookup waits for is running; under mu.
func (c *dirCache) abandoned() bool {
	for w := range c.calls {
		if w.waiters == 0 {
			return true
		}
	}
	return false
}

// call is one query the cache runs for the lookups waiting on it, which
// count themselves in waiters, under the cache's mu; done closes once its
// result is set. It runs on its opener's context without the cancellation,
// so a lookup that stops waiting leaves it to the others; the client's query
// timeout ends it, or Close once no lookup waits for it.
type call struct {
	done    chan struct{}
	waiters int
	cancel  context.CancelFunc
}

// spawn runs f, the query w, on a goroutine of its own, on ctx without its
// cancellation.
func (c *dirCache) spawn(ctx context.Context, w *call, f func(context.Context)) {
	ctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	c.mu.Lock()
	w.cancel = cancel
	c.calls[w] = struct{}{}
	if c.closed && w.waiters == 0 {
		cancel()
	}
	c.mu.Unlock()
	go func() {
		defer cancel()
		f(ctx)
		c.mu.Lock()
		delete(c.calls, w)
		c.settled.Broadcast()
		c.mu.Unlock()
	}()
}

// await is nil once w is done, or ErrUnavailable once ctx ends first; the
// query runs on for the lookups still waiting.
func await(ctx context.Context, w *call) error {
	select {
	case <-w.done:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("%w: identity: directory lookup: %w", vfserr.ErrUnavailable, ctx.Err())
	}
}

// leave is a lookup no longer waiting for w: after Close, the last one to
// leave ends it.
func (c *dirCache) leave(w *call) {
	c.mu.Lock()
	defer c.mu.Unlock()
	w.waiters--
	if w.waiters == 0 && c.closed && w.cancel != nil {
		w.cancel()
	}
}

// lookupCall is a query answer shares: its entry, or err.
type lookupCall struct {
	call
	e   *dirEntry
	err error
}

// question is k's question label.
func question(k dirKey) string {
	if k.closure {
		return "groups"
	}
	switch k.by {
	case directory.ByUserName:
		return "name"
	case directory.ByGroupName:
		return "group"
	case directory.BySID:
		return "sid"
	case directory.ByEntryID:
		return "entry_id"
	case directory.ByUID:
		return "uid"
	case directory.ByGID:
		return "gid"
	}
	return "unknown"
}

// dirLookup answers "who holds this" through st's directory cache, under its
// stale grace: ErrUnavailable with no State, no record or no
// Deps.Directory. fresh asks for a fresh answer only (a query's, or an entry
// within its TTL), never one served stale.
func (st *State) dirLookup(ctx context.Context, by directory.Key, value []byte, fresh bool) (directory.Answer, bool, error) {
	if st == nil || st.dir == nil {
		return directory.Answer{}, false, fmt.Errorf("%w: identity: no directory", vfserr.ErrUnavailable)
	}
	return st.dir.lookup(ctx, by, value, st.Settings.DirectoryStaleGrace, fresh)
}

// lookup answers from a fresh entry, else from one query, shared by every
// concurrent lookup of the key. A query that fails, or a caller that stops
// waiting for it, leaves the entry as it was and answers from a positive one whose last answer is no older than the
// TTL plus grace, counted stale, unless fresh is set; any other failure is
// ErrUnavailable, counted refused, or ambiguous for an answer more than one
// entry gave. No failure is stored. While directory_unreachable is raised
// only the probe queries; every other lookup is answered as a failed query is.
func (c *dirCache) lookup(ctx context.Context, by directory.Key, value []byte, grace time.Duration, fresh bool) (directory.Answer, bool, error) {
	e, _, err := c.lookupEntry(ctx, by, value, grace, fresh)
	if err != nil {
		return directory.Answer{}, false, err
	}
	return e.ans, e.found, nil
}

// lookupEntry is lookup's entry, which also says when its answer was given,
// and whether a query this call sent or joined gave it.
func (c *dirCache) lookupEntry(ctx context.Context, by directory.Key, value []byte, grace time.Duration, fresh bool) (*dirEntry, bool, error) {
	return c.lookupCharged(ctx, by, value, grace, fresh, nil)
}

// lookupCharged is lookupEntry, calling charge, when it is set, just before
// the lookup sends or joins a query: an answer the cache holds fresh, or an
// outage that sends nothing, costs nothing. charge's error fails the lookup
// unsent and is not counted as the directory's.
func (c *dirCache) lookupCharged(ctx context.Context, by directory.Key, value []byte, grace time.Duration, fresh bool, charge func() error) (*dirEntry, bool, error) {
	// The client answers an empty value without the directory, since LDAP
	// holds none, so it is answered here, before the outage is consulted: it
	// is no probe and neither raises nor clears directory_unreachable.
	if len(value) == 0 {
		return &dirEntry{at: c.clock.Now()}, false, nil
	}
	k := dirKey{by: by, value: string(value)}
	if by == directory.ByUserName || by == directory.ByGroupName {
		k.value = entity.FoldPrincipalName(k.value)
	}
	return c.answer(ctx, k, grace, fresh, charge, c.lookupAsk(by, value))
}

// lookupAsk asks the directory who holds value by by, on a copy of value of
// its own: a probe asks it again after the caller's buffer is gone.
func (c *dirCache) lookupAsk(by directory.Key, value []byte) asker {
	value = bytes.Clone(value)
	return func(ctx context.Context) (directory.Answer, []directory.Answer, bool, error) {
		a, found, err := c.client.Lookup(ctx, by, value)
		return a, nil, found, err
	}
}

// groupsOf is user's closure, under a closure's key, its entry ID, answered as lookup answers: fresh for the positive TTL, then from one
// query shared by every concurrent caller, a failed one served stale within
// the grace and otherwise ErrUnavailable. A closure the directory cannot
// finish fails whole, never as a shorter one. charge is called as
// lookupCharged calls it.
func (c *dirCache) groupsOf(ctx context.Context, user directory.Answer, grace time.Duration, charge func() error) (*dirEntry, bool, error) {
	if len(user.EntryID) == 0 {
		return nil, false, fmt.Errorf("%w: identity: the directory answered an entry with no ID", vfserr.ErrUnavailable)
	}
	k := dirKey{closure: true, value: string(user.EntryID)}
	return c.answer(ctx, k, grace, false, charge, func(ctx context.Context) (directory.Answer, []directory.Answer, bool, error) {
		groups, err := c.client.Groups(ctx, user)
		return directory.Answer{}, groups, true, err
	})
}

// answer is lookup's rule for the question k, which ask puts to the
// directory, charge, when set, called before a query is sent or joined.
// queried says the entry came from a query this call sent or joined, not
// from the cache, fresh or stale.
func (c *dirCache) answer(ctx context.Context, k dirKey, grace time.Duration, fresh bool, charge func() error, ask asker) (e *dirEntry, queried bool, err error) {
	q := question(k)
	e = c.get(k)
	now := c.clock.Now()
	if e != nil && e.fresh(now) {
		c.lookups.WithLabelValues(q, "fresh").Inc()
		return e, false, nil
	}
	var n *dirEntry
	// decision: while directory_unreachable is raised, the probe is a
	// lookup, not a goroutine: the first lookup dirProbeEvery after the last
	// probe asks the directory and every other is answered from the grace or
	// refused at once, so an outage costs one query's timeout per 10 seconds
	// rather than one per expired entry or cold sign-in (RFC 18 §5.3). A
	// node no lookup probes on is probed by the cache's own loop instead,
	// dirQuietProbe after the last probe, twice the lookups' interval so it
	// sends only the probes no lookup sent, and the condition, which RFC 25
	// derives and never latches, clears once the directory is back with no
	// sign-in to notice it. Close ends the loop and waits for it. Overturned
	// if a quiet node's 20 seconds to clear ever delays a recovery an
	// operator watches for.
	if skip, _ := c.out.skip(now); skip {
		err = errDirUnreachable
	} else if charge != nil {
		if err := charge(); err != nil {
			return nil, false, err
		}
	}
	if err == nil {
		n, err = c.share(ctx, k, q, ask)
	}
	if err == nil {
		c.answered(q, n.found)
		return n, true, nil
	}
	if errors.Is(err, directory.ErrAmbiguous) {
		c.lookups.WithLabelValues(q, "ambiguous").Inc()
		return nil, false, err
	}
	// decision: serve stale for a bounded grace, then fail closed. Failing
	// closed at once turns every directory blip into a sign-in storm of
	// refusals for users the server knew a minute ago; serving stale without
	// bound lets a fired user in for as long as the directory is down. Only a
	// positive answer is served stale, never "no such entry" (RFC 18 §5.4),
	// and a grace of zero serves none past the TTL. Overturned if an operator
	// needs a disabled directory account stopped sooner than the grace they
	// set, which a shorter grace already gives.
	if !fresh && e.servable(c.clock.Now(), grace) {
		c.lookups.WithLabelValues(q, "stale").Inc()
		return e, false, nil
	}
	c.lookups.WithLabelValues(q, "refused").Inc()
	c.out.refuse()
	return nil, false, err
}

// share is the entry of one query of k, shared by every concurrent lookup
// of it, or ErrUnavailable once ctx ends first.
func (c *dirCache) share(ctx context.Context, k dirKey, q string, ask asker) (*dirEntry, error) {
	key := strconv.Itoa(int(k.by)) + ":" + strconv.FormatBool(k.closure) + ":" + k.value
	c.mu.Lock()
	f := c.flights[key]
	open := f == nil
	if open {
		f = &lookupCall{call: call{done: make(chan struct{})}}
		c.flights[key] = f
	}
	f.waiters++
	c.mu.Unlock()
	defer c.leave(&f.call)
	if open {
		c.spawn(ctx, &f.call, func(ctx context.Context) {
			e, err := c.query(ctx, k, q, ask)
			c.mu.Lock()
			delete(c.flights, key)
			c.mu.Unlock()
			f.e, f.err = e, err
			close(f.done)
		})
	}
	if err := await(ctx, &f.call); err != nil {
		return nil, err
	}
	return f.e, f.err
}

// query asks the directory k once, through ask, in a slot of its own, and
// stores the answer. Its failure raises the outage, and its answer clears it.
func (c *dirCache) query(ctx context.Context, k dirKey, q string, ask asker) (*dirEntry, error) {
	var e *dirEntry
	err := c.run(ctx, q, func(ctx context.Context) error {
		start := c.clock.Now()
		ans, groups, found, err := ask(ctx)
		c.settle(start, err, k, q, ask)
		if err != nil {
			return err
		}
		e = &dirEntry{key: k, ans: ans, groups: groups, found: found, at: c.clock.Now()}
		c.put(e)
		return nil
	})
	return e, err
}

// settle updates directory_unreachable after a query of k sent at start: a
// failure raises it and starts the probe loop; an answer, ambiguous or not,
// is the directory's and clears it.
func (c *dirCache) settle(start time.Time, err error, k dirKey, q string, ask asker) {
	if err != nil && !errors.Is(err, directory.ErrAmbiguous) {
		if c.out.raise(start, err) {
			go c.probe(k, q, ask)
		}
		return
	}
	c.out.clear(c.clock.Now())
}

// answered counts a lookup a query answered: queried, or not_found.
func (c *dirCache) answered(q string, found bool) {
	result := "queried"
	if !found {
		result = "not_found"
	}
	c.lookups.WithLabelValues(q, result).Inc()
}

// sidQuery is one SID batch query, shared by every concurrent lookup that
// asks one of its SIDs: done closes once got, an entry per SID, or err is set.
type sidQuery struct {
	call
	batch [][]byte
	got   map[string]*dirEntry
	err   error
}

// lookupSIDs answers "who holds this SID" for each of sids: from fresh
// entries where held, each other SID from the query already asking it, if
// one is in flight, and the rest asked of the directory directory.SIDBatch at
// a time, one query per batch, so a ticket's 1 024 SIDs cost 16 queries rather
// than one each, and concurrent lookups whose sets overlap ask a shared SID
// once. It returns the answers found, in the order of sids, a SID no entry
// holds left out. A SID whose query fails is answered as a failed lookup is:
// from a positive entry within the TTL plus grace, counted stale; any other
// such SID fails the whole lookup ErrUnavailable, counted refused, so a
// caller never takes a set with holes for a whole one. A query of its own in
// which two entries hold one SID fails the lookup ErrUnavailable, counted
// ambiguous once, never served stale; a lookup that joined such a query asks
// its SIDs again in a query of its own, so another lookup's ambiguous SID
// refuses none of its own. Resolution asks a ticket's unminted SIDs
// through it. oldest is when the oldest answer it returns was given.
func (c *dirCache) lookupSIDs(ctx context.Context, sids [][]byte, grace time.Duration) (out []directory.Answer, oldest time.Time, err error) {
	const q = "sid"
	held := map[string]*dirEntry{}
	from := map[string]*sidQuery{} // each SID not fresh, and the query answering it
	var asked, miss [][]byte
	joined := map[*sidQuery]bool{} // the queries this lookup waits for
	fresh, stale := 0, 0
	now := c.clock.Now()
	// The entries and the queries in flight are read, and this lookup's own
	// queries registered, under one hold of mu, so a SID is either fresh,
	// asked by a query in flight, or asked by a query of this lookup's.
	c.mu.Lock()
	for _, s := range sids {
		if _, ok := held[string(s)]; ok || len(s) == 0 {
			continue
		}
		e := c.getLocked(dirKey{by: directory.BySID, value: string(s)})
		held[string(s)] = e
		if e != nil && e.fresh(now) {
			fresh++
			continue
		}
		// The cache keeps its own copy of each SID it asks: a query and its
		// registration outlive a caller that stops waiting.
		s = bytes.Clone(s)
		asked = append(asked, s)
		if f := c.asking[string(s)]; f != nil {
			from[string(s)] = f
			if !joined[f] {
				joined[f] = true
				f.waiters++
			}
		} else {
			miss = append(miss, s)
		}
	}
	var mine []*sidQuery
	for batch := range slices.Chunk(miss, directory.SIDBatch) {
		f := &sidQuery{batch: batch, call: call{done: make(chan struct{}), waiters: 1}}
		for _, s := range batch {
			c.asking[string(s)] = f
			from[string(s)] = f
		}
		mine = append(mine, f)
		joined[f] = true
	}
	c.mu.Unlock()
	defer func() {
		for f := range joined {
			c.leave(&f.call)
		}
	}()
	if fresh > 0 {
		c.lookups.WithLabelValues(q, "fresh").Add(float64(fresh))
	}
	// This lookup's queries start before it waits on any, and none waits on
	// another, so two lookups waiting on each other's queries both finish.
	// A query runs without the opener's cancellation, so a caller that stops
	// waiting leaves it to the others; the client's timeout bounds it, or
	// Close once none waits.
	c.startSIDs(ctx, mine)
	own := map[*sidQuery]bool{}
	for _, f := range mine {
		own[f] = true
	}
	for i := 0; i < len(asked); i++ {
		s := asked[i]
		f := from[string(s)]
		err := await(ctx, &f.call)
		if err == nil {
			err = f.err
		}
		if errors.Is(err, directory.ErrAmbiguous) && !own[f] {
			// A joined query's ambiguity is the SID its opener asked, which
			// may not be one of this lookup's: this lookup's SIDs it held are
			// asked again in a query of this lookup's own, unregistered.
			r := &sidQuery{call: call{done: make(chan struct{}), waiters: 1}}
			for _, t := range asked[i:] {
				if from[string(t)] == f {
					r.batch = append(r.batch, t)
					from[string(t)] = r
				}
			}
			own[r] = true
			joined[r] = true
			c.spawn(ctx, &r.call, func(ctx context.Context) { c.querySIDs(ctx, r) })
			i--
			continue
		}
		if errors.Is(err, directory.ErrAmbiguous) {
			c.lookups.WithLabelValues(q, "ambiguous").Inc()
			return nil, time.Time{}, err
		}
		if err == nil {
			n := f.got[string(s)]
			held[string(s)] = n
			c.answered(q, n.found)
			continue
		}
		if held[string(s)].servable(c.clock.Now(), grace) {
			stale++
			continue
		}
		c.lookups.WithLabelValues(q, "refused").Inc()
		c.out.refuse()
		return nil, time.Time{}, err
	}
	// Counted only now the set is answered: a refused set served nothing stale.
	if stale > 0 {
		c.lookups.WithLabelValues(q, "stale").Add(float64(stale))
	}
	for _, s := range sids {
		if e := held[string(s)]; e != nil && e.found {
			out = append(out, e.ans)
			if oldest.IsZero() || e.at.Before(oldest) {
				oldest = e.at
			}
			held[string(s)] = nil // each SID answered once
		}
	}
	return out, oldest, nil
}

// startSIDs starts the queries of fs, each batch asking the outage skip of
// its own: one skipped lands unasked. A batch that is the probe runs alone,
// and the batches after it start once it lands, so they go to the directory
// if it answered and land unasked if it failed, rather than being skipped
// while the probe is still out.
func (c *dirCache) startSIDs(ctx context.Context, fs []*sidQuery) {
	for i, f := range fs {
		skip, probe := c.out.skip(c.clock.Now())
		if skip {
			c.landSIDs(f, nil, errDirUnreachable)
			continue
		}
		if probe {
			c.spawn(ctx, &f.call, func(ctx context.Context) {
				c.querySIDs(ctx, f)
				c.startSIDs(ctx, fs[i+1:])
			})
			return
		}
		c.spawn(ctx, &f.call, func(ctx context.Context) { c.querySIDs(ctx, f) })
	}
}

// querySIDs asks the directory who holds each SID of f's batch in one query,
// in a slot of its own, stores an entry for each, "no such entry" for a SID
// none holds, and lands f. Its failure raises the outage, and its answer,
// ambiguous or not, clears it.
func (c *dirCache) querySIDs(ctx context.Context, f *sidQuery) {
	got := map[string]*dirEntry{}
	err := c.run(ctx, "sid", func(ctx context.Context) error {
		start := c.clock.Now()
		found, err := c.client.LookupSIDs(ctx, f.batch)
		c.settle(start, err, dirKey{by: directory.BySID, value: string(f.batch[0])}, "sid", c.lookupAsk(directory.BySID, f.batch[0]))
		if err != nil {
			return err
		}
		now := c.clock.Now()
		for _, s := range f.batch {
			got[string(s)] = &dirEntry{key: dirKey{by: directory.BySID, value: string(s)}, at: now}
		}
		for _, a := range found {
			if e := got[string(a.SID)]; e != nil {
				e.ans, e.found = a, true
			}
		}
		for _, e := range got {
			c.put(e)
		}
		return nil
	})
	c.landSIDs(f, got, err)
}

// landSIDs sets f's result and releases the SIDs registered to it, after
// their entries are stored, so a later lookup finds each SID's entry rather
// than f gone. A query asked again after a joined one's ambiguity is
// registered to no SID, so it releases none.
func (c *dirCache) landSIDs(f *sidQuery, got map[string]*dirEntry, err error) {
	c.mu.Lock()
	for _, s := range f.batch {
		if c.asking[string(s)] == f {
			delete(c.asking, string(s))
		}
	}
	c.mu.Unlock()
	f.got, f.err = got, err
	close(f.done)
}

// domainSID is the directory's domain SID, asked in a slot of its own the
// first time and held from then on: the client reads it once and never again.
func (c *dirCache) domainSID(ctx context.Context) ([]byte, error) {
	c.mu.Lock()
	sid := c.sid
	c.mu.Unlock()
	if sid != nil {
		return sid, nil
	}
	err := c.run(ctx, "domain_sid", func(ctx context.Context) (err error) {
		sid, err = c.client.DomainSID(ctx)
		return err
	})
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	c.sid = sid
	c.mu.Unlock()
	return sid, nil
}

// knownSID is the domain SID once read, nil before.
func (c *dirCache) knownSID() []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.sid
}

// run runs f, the question q, in one of the dirInFlight slots, under a span
// of ctx and timed in identity_directory_seconds. A question that waits
// dirSlotWait for a slot, or whose ctx ends first, fails ErrUnavailable
// unsent, so an outage of many distinct names neither parks a goroutine each
// without bound nor sends their queries after every caller has left. A
// closure's searches run one after another in its one slot, so the slots
// still bound the searches in flight.
func (c *dirCache) run(ctx context.Context, q string, f func(context.Context) error) error {
	select {
	case c.slots <- struct{}{}:
	default:
		c.waiting.Add(1)
		got := false
		select {
		case c.slots <- struct{}{}:
			got = true
		case <-c.clock.After(dirSlotWait):
		case <-ctx.Done():
		}
		c.waiting.Add(-1)
		if !got {
			return fmt.Errorf("%w: identity: no directory query slot within %v", vfserr.ErrUnavailable, dirSlotWait)
		}
	}
	defer func() { <-c.slots }()

	ctx, span := c.tracer.Start(ctx, "identity.directory.query", trace.WithAttributes(attribute.String("identity.question", q)))
	defer span.End()
	start := c.clock.Now()
	err := f(ctx)
	c.seconds.Observe(c.clock.Now().Sub(start).Seconds())
	if err != nil {
		span.SetStatus(codes.Error, "directory unavailable")
	}
	return err
}

// probe is the probe loop raise started: while the outage is raised it asks
// the directory k through ask, the question whose failure raised it, whenever
// no probe was sent for dirQuietProbe, and it ends when the outage clears or
// Close ends it.
func (c *dirCache) probe(k dirKey, q string, ask asker) {
	defer c.out.loops.Done()
	for {
		wait, ok := c.out.quietWait(c.clock.Now())
		if !ok {
			return
		}
		if wait > 0 {
			select {
			case <-c.clock.After(wait):
			case <-c.life.Done():
				return
			}
		}
		if c.out.quiet(c.clock.Now()) {
			_, _ = c.query(c.life, k, q, ask)
		}
	}
}

// get is k's entry, marked most recently used; nil when none is held.
func (c *dirCache) get(k dirKey) *dirEntry {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.getLocked(k)
}

// getLocked is get under mu, held by the caller.
func (c *dirCache) getLocked(k dirKey) *dirEntry {
	el, ok := c.entries[k]
	if !ok {
		return nil
	}
	c.recent.MoveToFront(el)
	return el.Value.(*dirEntry)
}

// put stores e in place of its key's entry, evicting the least recently used
// entry past the bound.
func (c *dirCache) put(e *dirEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.entries[e.key]; ok {
		el.Value = e
		c.recent.MoveToFront(el)
		return
	}
	c.entries[e.key] = c.recent.PushFront(e)
	if c.recent.Len() > dirEntries {
		old := c.recent.Back()
		c.recent.Remove(old)
		delete(c.entries, old.Value.(*dirEntry).key)
		c.evicted.Inc()
	}
}
