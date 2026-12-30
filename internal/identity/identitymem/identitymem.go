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
	"github.com/cubbit/dittofs/internal/identity/directory"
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
	return With(t, st, nil, nil, nil, time.Unix(0, 0))
}

// Domain is the Active Directory domain With's server is joined to: how its
// directory is reached, and the account that asks it, whose password the
// credential names. It is CORP, of the realm CORP.EXAMPLE.
type Domain struct {
	Dial       directory.Dialer
	Base       string
	BindName   string
	Credential entity.SecretRef
}

// With is New whose SignIn accepts what it is given the secrets for: with
// keytab, in MIT's keytab format and the State's only keytab version, the
// tickets of the realm the keytab is for, issued for the clock's time; with sp,
// the passwords whose NT hashes sp sealed in st. Either may be nil. Its clock
// reads now. Each attempt's logon event is dropped. With a domain, whose
// credential sp sealed, it finds that domain's accounts; it holds no machine
// password, so no sign-in is passed to a controller.
func With(t testing.TB, st *metadata.Store, keytab []byte, sp *secrets.Provider, d *Domain, now time.Time) *identity.Server {
	t.Helper()
	deps := identity.Deps{Store: st, Clock: sim.NewTestClock(now), Secrets: sp,
		Logons: identity.LogLines(slog.New(slog.DiscardHandler))}
	if d != nil {
		deps.Directory = d.Dial
	}
	srv, err := identity.New(deps)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	Reapply(t, srv, st, keytab, d)
	if err := srv.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Stop(context.Background()) })
	return srv
}

// Reapply applies srv a State read again from the identity settings and the
// principals generation st holds, with keytab and d as With takes them, as a
// node applies one after a principal changes: a caller admission cached
// under the State before is no longer served.
func Reapply(t testing.TB, srv *identity.Server, st *metadata.Store, keytab []byte, d *Domain) {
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
	if d != nil {
		state.Join = entity.MachineJoin{Joined: true, Account: ids.NetBIOSName + "$"}
		state.Directory = &directory.Record{Address: "ldaps://dc.corp.example", Base: d.Base,
			BindName: d.BindName, BindCredential: d.Credential, Realm: "CORP.EXAMPLE", NetBIOSDomain: "CORP"}
	}
	if err := srv.Apply(state); err != nil {
		t.Fatal(err)
	}
}
