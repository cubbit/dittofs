package workqueue

import (
	"context"
	"errors"
	"fmt"
)

// errAdding is SetTenant's answer while the same tenant's Rebuild still runs.
var errAdding = errors.New("workqueue: SetTenant: the tenant's Rebuild is running")

// source is one registration.
type source struct {
	src     Source
	limits  Limits
	tenants map[TenantID]*tenant
	staging map[TenantID]*tenant // added, their Rebuild still running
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
// error and changes nothing, so the caller retries once the first returns.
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
		so.tenants[t].change(c, s.clk.Elapsed())
		s.wakeUp()
		s.mu.Unlock()

		return nil
	case so.staging[t] != nil:
		s.mu.Unlock()

		return errAdding
	}

	staged := newTenant(c, so.limits.Deadline)
	so.staging[t] = staged
	s.mu.Unlock()

	err := so.src.Rebuild(ctx, t, func(it Item) { s.Post(src, it) })

	s.mu.Lock()
	defer s.mu.Unlock()

	delete(so.staging, t)

	if err != nil {
		return err
	}

	so.tenants[t] = staged

	s.wakeUp()

	return nil
}
