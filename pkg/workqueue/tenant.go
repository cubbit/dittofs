package workqueue

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"time"
)

// errAdding is SetTenant's answer while the same tenant's Rebuild still runs.
var errAdding = errors.New("workqueue: SetTenant: the tenant's Rebuild is running")

// source is one registration.
type source struct {
	src     Source
	limits  Limits
	tenants map[TenantID]*tenant
	staging map[TenantID]*tenant // added, their Rebuild still running, cancelled or not
	runs    map[*run]struct{}    // in flight, a cancelled tenant's too
	held    map[Key]*run         // keys a cancelled tenant's run still has
	turn    turn                 // among the instance's sources
	floor   float64              // the highest pass picked among its tenants
	working float64              // the weights of its tenants with work, as of this pass

	lastLaunch time.Duration // on the clock's Elapsed
	stallAt    time.Duration // when its entries waiting now make it stalled; 0: none waits
	stalled    *tenant       // while it is stalled, the tenant whose entry has waited longest
}

// tenant returns id's tenant, or nil for one absent or cancelled, and whether
// it is live: its Rebuild has returned.
func (so *source) tenant(id TenantID) (t *tenant, live bool) {
	if t := so.tenants[id]; t != nil {
		return t, true
	}

	if t := so.staging[id]; t != nil && !t.cancelled {
		return t, false
	}

	return nil, false
}

// all returns the tenants that share the total, one whose Rebuild still runs
// included, since what it stages counts too.
func (so *source) all() []*tenant {
	out := make([]*tenant, 0, len(so.tenants)+len(so.staging))

	for _, t := range so.tenants {
		out = append(out, t)
	}

	for _, t := range so.staging {
		if !t.cancelled {
			out = append(out, t)
		}
	}

	return out
}

// reserve gives each tenant its reservation, its weight's share of the total
// rounded down and at least one entry, and drops what a smaller one no longer
// has room for. It changes nothing and reports false when the reservations
// would add up to more than the total, which that least one entry can do.
//
// decision: a tenant never borrows the room another leaves empty, so a flood
// in one takes no other's room, and the source's own scan brings back what the
// flood lost (RFC 8 §6.1.1). Withdraw this if a tenant's drops are shown
// delaying its offload past the age bound while the instance has free entries.
//
// decision: the reservations never exceed the total. SetTenant refuses what
// would exceed it, and a smaller reservation drops its excess at once: kept,
// each tenant added after the others filled theirs would grow the entries past
// the total. A cancel or a failed Rebuild has no caller to refuse, so when the
// reservations without that tenant would exceed the total, they stay as they
// were. Withdraw this if a consumer needs more tenants than the shares fit.
//
// ponytail: each add, weight change or cancel walks every tenant under the
// scheduler's lock, about 0.5 to 1 ms at 10,000 of one weight and 4 to 9 ms at
// 10,000 weights, so adding 10,000 of one weight takes 2 to 3 s in all. Add a
// batch call if a node's start is shown waiting on it.
func (so *source) reserve(now time.Duration) bool {
	all := so.all()

	// Tenants of one weight share one division.
	count := map[int]int{}
	for _, t := range all {
		count[t.conf.Weight]++
	}

	// The weights come from the consumer, so their sum can pass an int.
	sum := new(big.Int)

	for w, n := range count {
		weights := big.NewInt(int64(w))
		sum.Add(sum, weights.Mul(weights, big.NewInt(int64(n))))
	}

	rooms := make(map[int]int, len(count))
	left := so.limits.Total

	for w, n := range count {
		share := big.NewInt(int64(so.limits.Total))
		share.Mul(share, big.NewInt(int64(w))).Quo(share, sum)
		rooms[w] = max(1, int(share.Int64()))

		if rooms[w] > left/n {
			return false
		}

		left -= n * rooms[w]
	}

	for _, t := range all {
		t.room = rooms[t.conf.Weight]
		t.evict(now)
	}

	return true
}

// free frees the keys r, a returned run of a cancelled tenant, still had.
func (so *source) free(r *run) {
	for _, e := range r.entries {
		k := e.item.Key
		if so.held[k] != r {
			continue
		}

		delete(so.held, k)

		if t, _ := so.tenant(k.Tenant); t != nil {
			t.free(k)
		}
	}
}

// SetTenant adds t to src, running src's Rebuild for it, or changes its
// settings: its queue stays, a lower BackoffMax pulls its keys in backoff in,
// and lifting Paused dispatches what is due. It refuses settings a tenant cannot
// run with, before any change, with an error naming the field.
//
// Rebuild runs without the lock, so posts to other tenants never wait on it.
// The tenant's own posts meanwhile are staged as entries are held, merging
// repeated keys, and take effect when Rebuild returns nil. A Rebuild error
// leaves the tenant absent, its staged entries dropped, so a second call
// rebuilds it. A SetTenant for a tenant whose Rebuild still runs returns an
// error and changes nothing, so the caller retries once the first returns. A
// CancelTenant or a Stop during the Rebuild ends its ctx, as the end of
// SetTenant's own does, and wins over it: once Rebuild returns, SetTenant
// returns context.Canceled, whatever Rebuild returned, and the tenant is absent.
// After Stop a tenant not there yet is refused with context.Canceled, and nothing
// changes.
//
// It returns an error and changes nothing for a Weight that would take the
// source's reservations past its Total. A tenant whose reservation shrinks loses
// the entries past it at the call, before Rebuild runs: the pending ones, then
// those in backoff, each the latest due first, and none in a run. They are
// counted in Dropped, and the source re-derives them, as new work.
func (s *Scheduler) SetTenant(ctx context.Context, src SourceID, t TenantID, c Tenant) error {
	if err := c.check(); err != nil {
		return err
	}

	s.mu.Lock()

	so := s.source(src)

	switch {
	case so == nil:
		s.mu.Unlock()

		return fmt.Errorf("workqueue: SetTenant: no source %d", src)
	case so.tenants[t] != nil:
		defer s.mu.Unlock()

		now := s.clk.Elapsed()
		live := so.tenants[t]
		old := live.conf
		live.conf = c

		if c.Weight != old.Weight && !so.reserve(now) {
			live.conf = old

			return pastTotal(src, so)
		}

		live.change(c, now)

		if old.Paused && !c.Paused {
			live.resumedAt = now
		}

		// A new weight, the end of a pause or a lower BackoffMax may let an entry
		// run now.
		s.wakeUp()

		return nil
	case so.staging[t] != nil:
		s.mu.Unlock()

		return errAdding
	case s.stopped:
		s.mu.Unlock()

		return context.Canceled
	}

	staged := &tenant{
		row:      &row{},
		id:       t,
		conf:     c,
		deadline: so.limits.Deadline,
		entries:  map[Key]*entry{},
	}

	for r := range so.runs {
		if r.t.id == t {
			staged.row = r.t.row
		}
	}

	so.staging[t] = staged

	if !so.reserve(s.clk.Elapsed()) {
		delete(so.staging, t)
		s.mu.Unlock()

		return pastTotal(src, so)
	}

	staged.ctx, staged.stop = context.WithCancel(s.ctx)
	s.mu.Unlock()

	return s.rebuild(ctx, src, so, staged)
}

// rebuild runs the Rebuild of staged, a tenant in staging, and moves it to the
// live ones, or leaves it absent on an error. A Rebuild that panics leaves it
// absent too: a caller that recovers may add it again.
func (s *Scheduler) rebuild(
	ctx context.Context,
	src SourceID,
	so *source,
	staged *tenant,
) (err error) {
	returned := false

	defer func() {
		s.mu.Lock()
		defer s.mu.Unlock()

		delete(so.staging, staged.id)

		// Cancelled, or the scheduler stopped, during the Rebuild.
		if staged.ctx.Err() != nil {
			err = context.Canceled
		}

		if err != nil || !returned {
			staged.stop()
			so.reserve(s.clk.Elapsed())

			return
		}

		staged.resumedAt = s.clk.Elapsed()
		so.tenants[staged.id] = staged
		s.wakeUp()
	}()

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	detach := context.AfterFunc(staged.ctx, cancel)
	defer detach()

	err = so.src.Rebuild(ctx, staged.id, func(it Item) { s.Post(src, it) })
	returned = true

	return err
}

// pastTotal is SetTenant's refusal of a weight the total cannot take.
func pastTotal(src SourceID, so *source) error {
	return fmt.Errorf(
		"workqueue: SetTenant: source %d: the reservations would pass its total of %d",
		src,
		so.limits.Total,
	)
}

// CancelTenant drops t's entries in src and cancels its Runs; it refuses t's
// posts until SetTenant.
//
// It does not wait for the Runs: WaitTenant does. Each still counts for t in
// Stats until it returns, and a key one of them still has is not dispatched for
// the tenant added back before that.
func (s *Scheduler) CancelTenant(src SourceID, t TenantID) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if so := s.source(src); so != nil {
		so.cancelTenant(t, s.clk.Elapsed())

		// The tenants left share the source's runs, so one of them may run now.
		s.wakeUp()
	}
}

// cancelTenant ends id's tenant, if there is one. The caller holds the lock.
func (so *source) cancelTenant(id TenantID, now time.Duration) {
	t, _ := so.tenant(id)
	if t == nil {
		return
	}

	for r := range so.runs {
		if r.t != t {
			continue
		}

		for i, e := range r.entries {
			if !r.reported[i] {
				so.held[e.item.Key] = r
			}
		}
	}

	// A staged tenant stays in staging, cancelled, until its Rebuild returns.
	delete(so.tenants, id)

	t.cancelled = true
	t.entries, t.due, t.held, t.backoff = nil, nil, nil, nil
	t.stop()
	so.reserve(now)
}

// WaitTenant returns once every Run of t in src that was in flight at the call
// has returned, those of a cancelled t included. It returns ctx's error if ctx
// ends first, and an error for a src Register never gave.
//
// It does not wait for a Rebuild in progress: that one has returned once its
// SetTenant has.
func (s *Scheduler) WaitTenant(ctx context.Context, src SourceID, t TenantID) error {
	s.mu.Lock()

	so := s.source(src)
	if so == nil {
		s.mu.Unlock()

		return fmt.Errorf("workqueue: WaitTenant: no source %d", src)
	}

	var gone []chan struct{}

	for r := range so.runs {
		if r.t.id == t {
			gone = append(gone, r.gone)
		}
	}
	s.mu.Unlock()

	for _, ch := range gone {
		select {
		case <-ch:
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	return nil
}
