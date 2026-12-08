//go:build integration

package provider

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/gemalto/kmip-go/kmip14"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	tkeys "github.com/cubbit/dittofs/pkg/transform/keys"
)

// The check's rows against the harness's PyKMIP server (service:kmip): the
// primary version and the key states each check period reads, on the test
// clock, with no restart of the provider. The key records are metadata over
// Badger in memory and the keys objects an in-memory remote store. Every
// provider a row opens logs to its rig's leak watch, which searches the log,
// each error, each Status and each keys object put for every key the
// provider's records hold and for its client key when the row ends.

// kmipRig is a check rig over the metadata store on Badger.
func kmipRig(t *testing.T) *checkRig {
	t.Helper()
	records, _ := store(t)
	return newCheckRig(t, records)
}

// everyUnder fails t unless every wrapped record of each of nss names want,
// and each namespace opens and round-trips a body in a provider opened now.
func (r *checkRig) everyUnder(t *testing.T, cfg Config, want string, nss ...entity.NamespaceID) {
	t.Helper()
	ctx := context.Background()
	fresh, _ := r.open(t, cfg, nil)
	for _, ns := range nss {
		ids := wrappedUnder(t, r.records, ns)
		if len(ids) == 0 {
			t.Errorf("namespace %s holds no wrapped record", ns)
		}
		for name, id := range ids {
			if string(id) != want {
				t.Errorf("namespace %s: %s wrapped under %q, want %q", ns, name, id, want)
			}
		}
		if err := r.leaks.err(roundTrip(ctx, encrypting(t, fresh), ns)); err != nil {
			t.Errorf("a body of namespace %s through a fresh provider: %v", ns, err)
		}
	}
}

// The Name retargeted to a second key while nothing is written: at the next
// period RotationNeeded names the second key, `<endpoint>/<uid>`, as a
// provider opened then does at its open, and RotateMasterKey re-wraps every
// record under it; the records open under the first key's ID before and the
// second's after, and the period after the rotation reports nothing. A rotation seen only at a write fails here.
func TestKMIPRetargetedNameIsRotatedWithNothingWritten(t *testing.T) {
	prof.Watch(t, prof.Options{})
	l := liveKMIP(t)
	ctx := context.Background()
	name := keyName(t)
	first := l.newKey(t, name)
	r := kmipRig(t)
	cfg := Config{KMIP: l.config(name)}
	p, _ := r.open(t, cfg, nil)
	nss := []entity.NamespaceID{entity.NewNamespaceID(), entity.NewNamespaceID()}
	for _, ns := range nss {
		r.create(t, p, ns, true)
	}
	g := r.run(t, p)
	g.period()
	if got := r.takeRotations(); len(got) != 0 {
		t.Fatalf("rotations reported with every record under the primary = %q, want none", got)
	}

	second := l.newKey(t, name)
	if _, err := l.admin.Do(ctx, kmip14.OperationDeleteAttribute, deleteAttributeRequest{UniqueIdentifier: first, AttributeName: "Name"}); err != nil {
		t.Fatalf("DeleteAttribute Name of key %s: %v", first, err)
	}
	want := l.endpoint + "/" + second
	r.everyUnder(t, cfg, l.endpoint+"/"+first, nss...)
	if got := r.takeRotations(); len(got) != 1 || string(got[0]) != want {
		t.Fatalf("rotations reported at a fresh provider's open after the retarget = %q, want [%q]", got, want)
	}

	g.period()
	if got := r.takeRotations(); len(got) != 1 || string(got[0]) != want {
		t.Fatalf("rotations reported at the period after the retarget = %q, want [%q]", got, want)
	}
	if err := r.leaks.err(p.RotateMasterKey(ctx)); err != nil {
		t.Fatalf("RotateMasterKey: %v", err)
	}
	r.everyUnder(t, cfg, want, nss...)

	g.period()
	if got := r.takeRotations(); len(got) != 0 {
		t.Errorf("rotations reported after RotateMasterKey = %q, want none", got)
	}
}

// A second key added under the Name: for two periods the primary-version
// read fails and is logged naming the Name, nothing is reported,
// RotateMasterKey is refused as unavailable and re-wraps nothing, and Status
// names the key last read as unavailable, where before it named none. A
// re-wrap on an ambiguous answer, or one period's condition lost at the
// next, fails here.
func TestKMIPAmbiguousNameRewrapsNothing(t *testing.T) {
	prof.Watch(t, prof.Options{})
	l := liveKMIP(t)
	ctx := context.Background()
	name := keyName(t)
	first := l.newKey(t, name)
	r := kmipRig(t)
	p, _ := r.open(t, Config{KMIP: l.config(name)}, nil)
	ns := entity.NewNamespaceID()
	r.create(t, p, ns, true)
	g := r.run(t, p)
	g.period()
	if got := r.leaks.status(p).MasterKeysUnavailable; len(got) != 0 {
		t.Fatalf("Status().MasterKeysUnavailable with one key under the Name = %q, want none", got)
	}
	if strings.Contains(r.leaks.text.String(), name) {
		t.Fatalf("the log names %q before the Name was ambiguous", name)
	}
	before := loadRows(t, r.records, ns)

	l.newKey(t, name)
	want := l.endpoint + "/" + first
	for period := 1; period <= 2; period++ {
		g.period()
		if got := r.takeRotations(); len(got) != 0 {
			t.Errorf("period %d: rotations reported on an ambiguous Name = %q, want none", period, got)
		}
		if err := r.leaks.err(p.RotateMasterKey(ctx)); !isOnly(err, tkeys.ErrMaterialUnavailable) {
			t.Errorf("period %d: RotateMasterKey on an ambiguous Name = %v, want ErrMaterialUnavailable alone", period, err)
		}
		if got := loadRows(t, r.records, ns); !sameRows(got, before) {
			t.Errorf("period %d: namespace %s's records changed on an ambiguous Name", period, ns)
		}
		if got := r.leaks.status(p).MasterKeysUnavailable; len(got) != 1 || string(got[0]) != want {
			t.Errorf("period %d: Status().MasterKeysUnavailable = %q, want [%q]", period, got, want)
		}
	}
	if !strings.Contains(r.leaks.text.String(), name) {
		t.Errorf("the log does not name %q after two periods of an ambiguous read", name)
	}
}

// The master key's state as the server holds it, read at each period: an
// Active key pins; one revoked, which PyKMIP leaves Deactivated, revoked for
// compromise, which it leaves Compromised, or destroyed, which it then
// answers Item Not Found, refuses Pin as unavailable after one period, while
// Get of the cached data key still serves, Status names the key unavailable,
// and no record is marked. A missing or compromised key taken for destroyed,
// or a refusal that waits for a restart, fails here.
func TestKMIPKeyStateReachesPin(t *testing.T) {
	prof.Watch(t, prof.Options{})
	l := liveKMIP(t)
	ctx := context.Background()
	for _, tc := range []struct {
		name   string
		change func(t *testing.T, uid string)
		active bool
	}{
		{"active", func(*testing.T, string) {}, true},
		{"revoked", func(t *testing.T, uid string) {
			if err := l.revokeFor(uid, kmip14.RevocationReasonCodeCessationOfOperation); err != nil {
				t.Fatalf("Revoke key %s: %v", uid, err)
			}
		}, false},
		{"revoked for compromise", func(t *testing.T, uid string) {
			if err := l.revokeFor(uid, kmip14.RevocationReasonCodeKeyCompromise); err != nil {
				t.Fatalf("Revoke key %s for compromise: %v", uid, err)
			}
		}, false},
		{"destroyed", func(t *testing.T, uid string) {
			if err := l.revoke(uid); err != nil {
				t.Fatalf("Revoke key %s: %v", uid, err)
			}
			if _, err := l.admin.Do(ctx, kmip14.OperationDestroy, uidPayload{UniqueIdentifier: uid}); err != nil {
				t.Fatalf("Destroy key %s: %v", uid, err)
			}
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			name := keyName(t)
			uid := l.newKey(t, name)
			r := kmipRig(t)
			p, _ := r.open(t, Config{KMIP: l.config(name)}, nil)
			ns := entity.NewNamespaceID()
			r.create(t, p, ns, true)
			g := r.run(t, p)
			if err := pinErr(t, p, ns); err != nil {
				t.Fatalf("Pin under an Active key: %v", err)
			}
			data := tkeys.MaterialID{Namespace: ns, Kind: tkeys.KindDataKey, ID: idOf(t, r.records, ns, tkeys.KindDataKey)}
			if _, err := p.Get(ctx, data); err != nil {
				t.Fatalf("Get of the current data key: %v", err)
			}

			tc.change(t, uid)
			g.period()
			id := l.endpoint + "/" + uid
			err := r.leaks.err(pinErr(t, p, ns))
			if tc.active {
				if err != nil {
					t.Errorf("Pin under an Active key after a period = %v, want nil", err)
				}
			} else if !isOnly(err, tkeys.ErrMaterialUnavailable) {
				t.Errorf("Pin under a key %s, a period later = %v, want ErrMaterialUnavailable alone", tc.name, err)
			}
			if _, err := p.Get(ctx, data); err != nil {
				t.Errorf("Get of the cached data key under a key %s = %v, want it served", tc.name, r.leaks.err(err))
			}
			st := r.leaks.status(p)
			if got := slices.ContainsFunc(st.MasterKeysUnavailable, func(b []byte) bool { return string(b) == id }); got == tc.active {
				t.Errorf("Status().MasterKeysUnavailable = %q under a key %s; want %q named: %v", st.MasterKeysUnavailable, tc.name, id, !tc.active)
			}
			if len(st.MasterKeysDestroyed) != 0 {
				t.Errorf("Status().MasterKeysDestroyed under a key %s = %q, want none", tc.name, st.MasterKeysDestroyed)
			}
			for _, row := range loadRows(t, r.records, ns) {
				if row.State == stateDestroyed {
					t.Errorf("namespace %s's %s %x marked destroyed under a key %s", ns, row.Kind, row.ID, tc.name)
				}
			}
		})
	}
}
