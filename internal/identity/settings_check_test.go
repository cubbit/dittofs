package identity_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/identity"
	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/settings"
	"github.com/cubbit/dittofs/pkg/sim"
)

// installationScope is the scope of every identity setting.
var installationScope = entity.SettingScope{Kind: entity.ScopeInstallation}

// identityTable is identity's two sections, as the node's table holds them.
func identityTable() settings.Table {
	return settings.Table{identity.Section(), identity.DirectorySection()}
}

// putSetting writes key = value for role as the API's route does: the
// table's Check, then the put, in one Write.
func putSetting(cp metadata.ControlPlane, role entity.APIRole, key, value string) error {
	_, err := putSettingWith(cp, role, key, value, func(int) error { return nil })
	return err
}

// putSettingWith is putSetting running between on each attempt the Check
// passes, before the put, and returning how many attempts the Write took.
func putSettingWith(cp metadata.ControlPlane, role entity.APIRole, key, value string,
	between func(attempt int) error,
) (attempts int, err error) {
	s := entity.Setting{Scope: installationScope, Key: key, Value: []byte(value)}
	err = cp.Write(context.Background(), entity.WriteMeta{}, func(tx entity.ControlPlaneTx) error {
		attempts++
		if err := identityTable().Check(tx, role, settings.Put(s), nil); err != nil {
			return err
		}
		if err := between(attempts); err != nil {
			return err
		}
		cur, _, err := tx.Setting(s.Scope, s.Key)
		if err != nil {
			return err
		}
		_, err = tx.PutSetting(s, cur.Generation)
		return err
	})
	return attempts, err
}

// idRange is an identity.id_range value.
func idRange(lo, hi uint32) string { return fmt.Sprintf(`{"lo":%d,"hi":%d}`, lo, hi) }

// allocate creates n users, each drawing a uid and a RID from r, or n groups
// drawing a gid when group is set, each under a name of its own.
func allocate(t *testing.T, st *metadata.Store, n int, group bool, r entity.IDRange) {
	t.Helper()
	ctx := context.Background()
	for i := range n {
		var err error
		if group {
			_, err = st.ControlPlane().PutGroup(ctx, entity.Group{Principal: entity.NewGroup(), Name: "g" + entity.NewPrincipalID().String()}, 0,
				entity.Alloc{GID: true, RID: true, Range: r})
		} else {
			_, err = st.ControlPlane().PutUser(ctx, entity.User{Principal: entity.NewUser(), Name: "u" + entity.NewPrincipalID().String()}, 0,
				entity.Alloc{UID: true, RID: true, Range: r})
		}
		if err != nil {
			t.Fatalf("create %d of %d drawing from %+v: %v", i+1, n, r, err)
		}
	}
}

// marks reads the uid and gid high-water marks through a Write.
func marks(t *testing.T, st *metadata.Store) (uid, gid uint32) {
	t.Helper()
	err := st.ControlPlane().Write(context.Background(), entity.WriteMeta{}, func(tx entity.ControlPlaneTx) (err error) {
		uid, gid, err = tx.IDHighWater()
		return err
	})
	if err != nil {
		t.Fatalf("IDHighWater: %v", err)
	}
	return uid, gid
}

// cfgGen is the settings generation every settings write raises.
func cfgGen(t *testing.T, st *metadata.Store) uint64 {
	t.Helper()
	c, err := st.Nodes().Counters(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return c.Settings
}

// A write of identity.id_range whose high end is at or below the uid
// counter's mark is refused ErrInvalid, as RFC 13 §6's line naming the key,
// and commits nothing; one above it commits; once that range is used up, a
// write of another identity key still commits, and the same range is refused.
func TestCheckRefusesDeadIDRange(t *testing.T) {
	prof.Watch(t, prof.Options{})
	st := newStore(t)
	cp := st.ControlPlane()
	allocate(t, st, 7, false, entity.DefaultIDRange)
	if uid, gid := marks(t, st); uid != 1_000_006 || gid != 0 {
		t.Fatalf("marks after 7 uids = uid %d, gid %d; want 1000006, 0", uid, gid)
	}
	gen := cfgGen(t, st)

	refused := func(name, value string) {
		t.Helper()
		err := putSetting(cp, entity.RoleAdmin, "identity.id_range", value)
		if !errors.Is(err, settings.ErrInvalid) {
			t.Errorf("%s: put of identity.id_range %s = %v, want ErrInvalid", name, value, err)
		} else if line := "setting (installation): identity.id_range: high end "; !strings.HasPrefix(err.Error(), line) {
			t.Errorf("%s: refusal %q, want it to start %q", name, err, line)
		}
	}

	refused("below the mark", idRange(1000, 2000))
	if got := cfgGen(t, st); got != gen {
		t.Errorf("settings generation after a refused range = %d, want %d unchanged", got, gen)
	}
	if uid, _ := marks(t, st); uid != 1_000_006 {
		t.Errorf("uid mark after a refused range = %d, want 1000006 unchanged", uid)
	}
	refused("at the mark", idRange(1_000_000, 1_000_006))

	if err := putSetting(cp, entity.RoleAdmin, "identity.id_range", idRange(1_000_000, 1_000_007)); err != nil {
		t.Fatalf("put of identity.id_range one above the mark: %v, want committed", err)
	}
	allocate(t, st, 1, false, entity.IDRange{Lo: 1_000_000, Hi: 1_000_007})

	if err := putSetting(cp, entity.RoleAdmin, "identity.ntlm", "false"); err != nil {
		t.Errorf("put of identity.ntlm with the range used up: %v, want committed", err)
	}
	refused("used up", idRange(1_000_000, 1_000_007))
}

// The identity keys Appendix B gives to admin alone are refused to an
// operator by the table itself, put and delete, first value included and a
// change over the stored row, while the section's other keys stay an
// operator's and an admin's put of identity.ntlm commits beside them.
func TestCheckRefusesOperatorOnAdminKeys(t *testing.T) {
	prof.Watch(t, prof.Options{})
	st := newStore(t)
	cp := st.ControlPlane()
	tb := identityTable()

	tabRef := "[" + strings.TrimSuffix(strings.Repeat("0, ", 16), ", ") + "]"

	checkPut := func(key, value string) error {
		return putSetting(cp, entity.RoleOperator, key, value)
	}

	for _, tc := range []struct {
		key, value string
	}{
		{"identity.ntlm", "false"},
		{"identity.keytab", tabRef},
	} {
		err := checkPut(tc.key, tc.value)
		if !errors.Is(err, settings.ErrForbidden) {
			t.Errorf("an operator's first put of %s: err = %v, want ErrForbidden", tc.key, err)
		}

		err = st.ControlPlane().Write(
			context.Background(), entity.WriteMeta{},
			func(tx entity.ControlPlaneTx) error {
				return tb.Check(tx, entity.RoleOperator,
					settings.Delete(installationScope, tc.key), nil)
			})
		if !errors.Is(err, settings.ErrForbidden) {
			t.Errorf("an operator's delete of %s: err = %v, want ErrForbidden", tc.key, err)
		}
	}

	// The change over the stored row, on identity.ntlm: its row, stored
	// beneath the check since the operator's own puts commit nothing, is
	// the one an operator's change and an admin's trusted replace both
	// meet. identity.keytab's row would need the sealed secret its
	// reference names beside it before the reference gate leaves the
	// section writable, which is the secrets tests' ground.
	//
	// decision: the keytab's change case is left to a test that can seal
	// one, since the role gate the case exercises is the same one either
	// way. Withdraw once a helper here can seal a keytab secret.
	store := func(value string) {
		t.Helper()

		err := st.ControlPlane().Write(
			context.Background(), entity.WriteMeta{},
			func(tx entity.ControlPlaneTx) error {
				cur, _, err := tx.Setting(installationScope, "identity.ntlm")
				if err == nil {
					_, err = tx.PutSetting(entity.Setting{
						Scope: installationScope, Key: "identity.ntlm",
						Value: []byte(value),
					}, cur.Generation)
				}

				return err
			})
		if err != nil {
			t.Fatalf("store identity.ntlm for the change case: %v", err)
		}
	}

	store("false")

	err := checkPut("identity.ntlm", "true")
	if !errors.Is(err, settings.ErrForbidden) {
		t.Errorf("an operator's change of identity.ntlm: err = %v, want ErrForbidden", err)
	}

	if err := putSetting(cp, entity.RoleAdmin, "identity.ntlm", "false"); err != nil {
		t.Errorf("an admin's put of identity.ntlm: err = %v, want committed", err)
	}

	if err := putSetting(cp, entity.RoleOperator, "identity.netbios_name", `"NAS"`); err != nil {
		t.Errorf("an operator's put of identity.netbios_name: err = %v, want committed", err)
	}
}

// The id_range check's read of the counters' marks is tracked: a uid drawn
// between a put of identity.id_range's check and its commit retries that put.
func TestCheckIDRangeReadTracked(t *testing.T) {
	prof.Watch(t, prof.Options{})
	st := newStore(t)
	attempts, err := putSettingWith(st.ControlPlane(), entity.RoleAdmin, "identity.id_range",
		idRange(1_000_000, 2_000_000), func(attempt int) error {
			if attempt == 1 {
				allocate(t, st, 1, false, entity.DefaultIDRange)
			}
			return nil
		})
	if err != nil {
		t.Fatalf("put of identity.id_range: %v, want committed", err)
	}
	if attempts != 2 {
		t.Errorf("attempts of the put of identity.id_range = %d, want 2: a uid drawn after its check must retry it", attempts)
	}
}

// The gid counter's mark refuses a range alone, the uid counter never drawn.
func TestCheckRefusesIDRangeBelowGIDMark(t *testing.T) {
	prof.Watch(t, prof.Options{})
	st := newStore(t)
	allocate(t, st, 3, true, entity.DefaultIDRange)
	if uid, gid := marks(t, st); uid != 0 || gid != 1_000_002 {
		t.Fatalf("marks after 3 gids = uid %d, gid %d; want 0, 1000002", uid, gid)
	}
	err := putSetting(st.ControlPlane(), entity.RoleAdmin, "identity.id_range", idRange(1_000_000, 1_000_002))
	if !errors.Is(err, settings.ErrInvalid) {
		t.Errorf("put of identity.id_range at the gid mark = %v, want ErrInvalid", err)
	}
}

// Apply never checks the range against the marks: a State whose range lies
// below them, over a store holding them, is applied.
func TestApplyKeepsRangeBelowMarks(t *testing.T) {
	prof.Watch(t, prof.Options{})
	st := newStore(t)
	allocate(t, st, 7, false, entity.DefaultIDRange)
	allocate(t, st, 7, true, entity.DefaultIDRange)
	s, err := identity.New(identity.Deps{Store: st, Clock: sim.NewTestClock(time.Unix(0, 0))})
	if err != nil {
		t.Fatal(err)
	}
	want := entity.IDRange{Lo: 1000, Hi: 2000}
	in := state(1)
	in.Settings.IDRange = want
	if err := s.Apply(in); err != nil {
		t.Fatalf("Apply of a range below the marks: %v, want applied", err)
	}
	if got := s.Applied().Settings.IDRange; got != want {
		t.Errorf("applied range = %+v, want %+v", got, want)
	}
}

// A value the section's Validate refuses reads as one line naming the
// field's own key, then the rule.
func TestCheckValidateLineNamesField(t *testing.T) {
	prof.Watch(t, prof.Options{})
	st := newStore(t)
	err := putSetting(st.ControlPlane(), entity.RoleAdmin, "identity.id_range", idRange(6, 5))
	want := "setting (installation): identity.id_range: low end 6 above high end 5"
	if err == nil || err.Error() != want {
		t.Errorf("put of identity.id_range lo 6, hi 5 = %v, want %q", err, want)
	}
}

// A write of identity.id_range whose high end reaches 4294967295, (uid_t)-1,
// is refused ErrInvalid naming the key; one ending just below it commits.
func TestCheckRefusesIDRangeReachingNoID(t *testing.T) {
	prof.Watch(t, prof.Options{})
	st := newStore(t)
	err := putSetting(st.ControlPlane(), entity.RoleAdmin, "identity.id_range", idRange(1, entity.NoID))
	if line := "setting (installation): identity.id_range: high end 4294967295"; !errors.Is(err, settings.ErrInvalid) || !strings.HasPrefix(err.Error(), line) {
		t.Errorf("put of identity.id_range ending at 4294967295 = %v, want ErrInvalid starting %q", err, line)
	}
	if err := putSetting(st.ControlPlane(), entity.RoleAdmin, "identity.id_range", idRange(1, entity.NoID-1)); err != nil {
		t.Errorf("put of identity.id_range ending at 4294967294 = %v, want committed", err)
	}
}

// A range ending at 4294967295 stored before writes refused it still reads,
// and the server applies it: refusing it at the read would stop the node
// applying every identity setting.
func TestStoredIDRangeReachingNoIDReads(t *testing.T) {
	prof.Watch(t, prof.Options{})
	st := newStore(t)
	want := entity.IDRange{Lo: 1_000_000, Hi: entity.NoID}
	err := st.ControlPlane().Write(context.Background(), entity.WriteMeta{}, func(tx entity.ControlPlaneTx) error {
		_, err := tx.PutSetting(entity.Setting{Scope: installationScope, Key: "identity.id_range", Value: []byte(idRange(want.Lo, want.Hi))}, 0)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	snap, refused, err := settings.Read(context.Background(), st.Nodes(), settings.Table{identity.Section()}, entity.NodeID{})
	if err != nil || len(refused) != 0 {
		t.Fatalf("read of a stored range ending at 4294967295: refused %v (%v), want read", refused, err)
	}
	got, err := identity.SettingsOf(snap, entity.NodeID{})
	if err != nil || got.IDRange != want {
		t.Fatalf("identity settings of the stored range: %+v (%v), want range %+v", got.IDRange, err, want)
	}
	s, err := identity.New(identity.Deps{Store: st, Clock: sim.NewTestClock(time.Unix(0, 0))})
	if err != nil {
		t.Fatal(err)
	}
	in := state(1)
	in.Settings = got
	if err := s.Apply(in); err != nil {
		t.Fatalf("Apply of the stored range ending at 4294967295: %v, want applied", err)
	}
}
