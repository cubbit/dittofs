package identity

import (
	"bytes"
	"testing"

	"github.com/cubbit/dittofs/internal/identity/directory"
	"github.com/cubbit/dittofs/internal/identity/idmap"
	"github.com/cubbit/dittofs/pkg/auth/sid"
	"github.com/cubbit/dittofs/pkg/identity"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
)

// sssdState is a State under SSSD's defaults with dir as the stored domain
// SID, its plan built as Apply builds it.
func sssdState(dir string) *State {
	st := &State{Settings: defaultSettings()}
	st.Settings.IDSource.Source = identity.SourceSSSD
	st.idMap = entity.IDMap{DomainSID: dir}
	st.plan = idmap.SourcePlan(st.Settings.IDSource, st.idMap)
	return st
}

// Under sssd a SID SSSD maps no domain of, a builtin S-1-5-32 one, is
// allocated and not counted, as is any SID while no domain SID is stored; a
// held formula ID is allocated and counted held, and a RID past the helper
// slices counted past_table. Catches a builtin SID given a formula ID, and a
// mint before the domain SID is read given one.
func TestDirSpellingsUnderSSSD(t *testing.T) {
	free := func(entity.ProtocolID) (bool, error) { return false, nil }
	taken := func(entity.ProtocolID) (bool, error) { return true, nil }
	for _, tc := range []struct {
		name  string
		st    *State
		sid   string
		held  func(entity.ProtocolID) (bool, error)
		alloc bool
		why   remapReason
	}{
		{"builtin", sssdState("S-1-5-21-123-456-789"), "S-1-5-32-544", free, true, ""},
		{"no domain SID stored", sssdState(""), "S-1-5-21-123-456-789-1107", free, true, ""},
		{"formula ID free", sssdState("S-1-5-21-123-456-789"), "S-1-5-21-123-456-789-1107", free, false, ""},
		{"formula ID held", sssdState("S-1-5-21-123-456-789"), "S-1-5-21-123-456-789-1107", taken, true, remapHeld},
		{"past the helpers", sssdState("S-1-5-21-123-456-789"), "S-1-5-21-123-456-789-2200000", free, true, remapPastTable},
	} {
		a := directory.Answer{EntryID: []byte("e"), SID: encodeSIDString(t, tc.sid)}
		_, alloc, why, _, _, err := dirSpellings(a, tc.st, tc.held)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if alloc.UID != tc.alloc || why != tc.why {
			t.Errorf("%s: SID %s allocates a uid %v, reason %q; want %v, %q", tc.name, tc.sid, alloc.UID, why, tc.alloc, tc.why)
		}
	}
}

func encodeSIDString(t *testing.T, s string) []byte {
	t.Helper()
	d, err := sid.ParseSIDString(s)
	if err != nil {
		t.Fatal(err)
	}
	var b bytes.Buffer
	sid.EncodeSID(&b, d)
	return b.Bytes()
}
