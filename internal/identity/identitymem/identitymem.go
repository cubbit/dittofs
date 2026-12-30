// Package identitymem is the real identity server over a store a test hands
// it, for pkg/vfs/vfstest/memory, which may not import internal/identity
// itself. No other non-test package imports it.
package identitymem

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/identity"
	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/secrets"
	"github.com/cubbit/dittofs/pkg/settings"
	"github.com/cubbit/dittofs/pkg/sim"
)

// New is the identity server over st, its first State applied from the
// identity settings st holds, started, and stopped when the test ends. Its
// clock is a test clock nothing advances, reading time.Unix(0, 0).
// It holds no keytab and no secret provider, so every SignIn answers
// ErrUnavailable.
func New(t testing.TB, st *metadata.Store) *identity.Server {
	t.Helper()
	return With(t, st, nil, nil, time.Unix(0, 0))
}

// With is New whose SignIn accepts what it is given the secrets for: with
// keytab, in MIT's keytab format and the State's only keytab version, the
// tickets of the realm the keytab is for, issued for the clock's time; with sp,
// the passwords whose NT hashes sp sealed in st. Either may be nil. Its clock
// reads now. Each attempt's logon event is dropped.
func With(t testing.TB, st *metadata.Store, keytab []byte, sp *secrets.Provider, now time.Time) *identity.Server {
	t.Helper()
	srv, err := identity.New(identity.Deps{Store: st, Clock: sim.NewTestClock(now), Secrets: sp,
		Logons: identity.LogLines(slog.New(slog.DiscardHandler))})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	Reapply(t, srv, st, keytab)
	if err := srv.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Stop(context.Background()) })
	return srv
}

// Reapply applies srv a State read again from the identity settings and the
// principals generation st holds, with keytab as With takes it, as a
// node applies one after a principal changes: a caller admission cached
// under the State before is no longer served.
func Reapply(t testing.TB, srv *identity.Server, st *metadata.Store, keytab []byte) {
	t.Helper()
	snap, _, err := settings.Read(context.Background(), st.Nodes(), settings.Table{identity.Section()}, entity.NodeID{})
	if err != nil {
		t.Fatal(err)
	}
	ids, err := identity.SettingsOf(snap, entity.NodeID{})
	if err != nil {
		t.Fatal(err)
	}
	c, err := st.Nodes().Counters(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	state := identity.State{Generation: c.Principals, Settings: ids}
	if keytab != nil {
		state.Keytab = []secrets.Version{{Number: 1, Value: keytab}}
	}
	if err := srv.Apply(state); err != nil {
		t.Fatal(err)
	}
}
