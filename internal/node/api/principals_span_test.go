package api_test

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/internal/node/api"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/node/apiv1"
)

// Numbers the rows name: one inside SSSD's default span [200000, 2000200000),
// in the slice S-1-5-21-123-456-789's primary hashes to, and one above it,
// inside the default identity.id_range.
const (
	inSpan    = 1_842_609_999
	pastSpan  = 2_000_300_000
	spanEnd   = 2_000_200_000 // range_max, the first ID past the span
	sssdValue = `{"source":"sssd"}`
)

// sssd stores identity.id_source sssd at its defaults through the store, as a
// write the settings table admitted would leave it.
func (s *served) sssd(t *testing.T) {
	t.Helper()
	s.putSetting(t, entity.SettingScope{Kind: entity.ScopeInstallation}, "identity.id_source", sssdValue)
}

// numberIn is *n, 0 for none.
func numberIn(n *uint32) uint32 {
	if n == nil {
		return 0
	}
	return *n
}

// etag is the tag a record of generation gen answers with.
func etag(gen uint64) string { return fmt.Sprintf(`"%d"`, gen) }

// refusedField asserts r is 400 naming field and the number.
func refusedField(t *testing.T, what string, r reply, field string) {
	t.Helper()
	p := r.problem(t)
	if r.status != http.StatusBadRequest || p.Field != field || !strings.Contains(p.Detail, fmt.Sprint(inSpan)) {
		t.Errorf("%s: answered %d field %q detail %q, want 400 under %s naming %d", what, r.status, p.Field, p.Detail, field, inSpan)
	}
}

// Under sssd, a create or an edit moving a local user's uid or a local
// group's gid into the span is refused 400 naming the field, and changes
// nothing; a number past the span is accepted, range_max itself among them.
func TestLocalPrincipalInsideSpanRefused(t *testing.T) {
	s := serve(t, as(entity.RoleOperator, false))
	s.sssd(t)

	refusedField(t, "POST /users inside the span",
		s.do(t, http.MethodPost, "/api/v1/users", jsonOf(t, map[string]any{"spec": apiv1.UserSpec{Name: "in", UID: ptr(uint32(inSpan))}}), "Idempotency-Key", "c-in"),
		"spec.uid")
	past, pastTag := s.createUser(t, apiv1.UserSpec{Name: "past", UID: ptr(uint32(pastSpan))}, "c-past")
	s.createUser(t, apiv1.UserSpec{Name: "edge", UID: ptr(uint32(spanEnd))}, "c-edge")
	refusedField(t, "PATCH a user into the span",
		s.do(t, http.MethodPatch, "/api/v1/users/"+past.ID, fmt.Sprintf(`{"spec":{"uid":%d}}`, inSpan), "If-Match", pastTag),
		"spec.uid")
	if rec, _ := s.userRecord(t, past.ID); uidOf(rec) != fmt.Sprint(pastSpan) {
		t.Errorf("past's uid after its refused edit %q, want %d unchanged", uidOf(rec), pastSpan)
	}

	refusedField(t, "POST /groups inside the span",
		s.do(t, http.MethodPost, "/api/v1/groups", jsonOf(t, map[string]any{"spec": apiv1.GroupSpec{Name: "ingroup", GID: ptr(uint32(inSpan))}}), "Idempotency-Key", "c-ingroup"),
		"spec.gid")
	pastGroup := s.createGroup(t, apiv1.GroupSpec{Name: "pastgroup", GID: ptr(uint32(pastSpan))}, "c-pastgroup")
	refusedField(t, "PATCH a group into the span",
		s.do(t, http.MethodPatch, "/api/v1/groups/"+pastGroup.ID, fmt.Sprintf(`{"spec":{"gid":%d}}`, inSpan), "If-Match", etag(pastGroup.Generation)),
		"spec.gid")
}

// Under sssd, an edit of a local user's or group's name that keeps the
// number inside the span it took under attributes is accepted.
func TestLocalPrincipalKeepsItsNumberInsideSpan(t *testing.T) {
	k := serve(t, as(entity.RoleOperator, false))
	kept, keptTag := k.createUser(t, apiv1.UserSpec{Name: "kept", UID: ptr(uint32(inSpan))}, "c-kept")
	keptGroup := k.createGroup(t, apiv1.GroupSpec{Name: "keptgroup", GID: ptr(uint32(inSpan))}, "c-keptgroup")
	k.sssd(t)
	if r := k.do(t, http.MethodPatch, "/api/v1/users/"+kept.ID, `{"spec":{"name":"kept2"}}`, "If-Match", keptTag); r.status != http.StatusOK {
		t.Errorf("PATCH the name of a user holding %d: answered %d %s, want 200", inSpan, r.status, r.body)
	}
	if r := k.do(t, http.MethodPatch, "/api/v1/groups/"+keptGroup.ID, `{"spec":{"name":"keptgroup2"}}`, "If-Match", etag(keptGroup.Generation)); r.status != http.StatusOK {
		t.Errorf("PATCH the name of a group holding %d: answered %d %s, want 200", inSpan, r.status, r.body)
	}
}

// Under sssd, a provisioning apply naming a uid inside the span is refused
// naming the user and the field, and writes nothing.
func TestProvisionLocalInsideSpanRefused(t *testing.T) {
	p := planServe(t)
	p.sssd(t)
	before := p.userCount(t)
	file := fmt.Sprintf("source: test\nrevision: 1\nusers:\n  bob: {uid: %d}\n", inSpan)
	_, err := p.provision(t, file)
	if reason, item, ok := api.ProvisionRefusal(err); !ok || reason != "invalid" || item != "users.bob" || !strings.Contains(err.Error(), "spec.uid") {
		t.Errorf("an apply naming uid %d under sssd: %v (reason %q, item %q), want refused invalid naming users.bob and spec.uid", inSpan, err, reason, item)
	}
	if n := p.userCount(t); n != before {
		t.Errorf("users after the refused apply: %d, want %d", n, before)
	}
}

// On an empty installation a user created with no uid gets the default
// range's first, 2000200000; with the uid counter raised to 1000050 under the
// earlier default, the next still gets 2000200000, and the holder of 1000050
// keeps it.
func TestDefaultIDRangeLocal(t *testing.T) {
	const old = 1_000_050
	for _, raised := range []bool{false, true} {
		t.Run(fmt.Sprintf("raised=%t", raised), func(t *testing.T) {
			s := serve(t, as(entity.RoleOperator, false))
			var holder entity.User
			if raised {
				holder = entity.User{Principal: entity.NewUser(), Name: "holder"}
				if _, err := s.store.PutUser(t.Context(), holder, 0, entity.Alloc{UID: true, RID: true, Range: entity.IDRange{Lo: old, Hi: 1_999_999_999}}); err != nil {
					t.Fatal(err)
				}
			}
			u, _ := s.createUser(t, apiv1.UserSpec{Name: "fresh"}, "c-fresh")
			if got := numberIn(u.Spec.UID); got != entity.DefaultIDRange.Lo {
				t.Errorf("a user created with no uid: uid %d, want %d", got, entity.DefaultIDRange.Lo)
			}
			if raised {
				if rec, _ := s.userRecord(t, holder.Principal.ID.String()); uidOf(rec) != fmt.Sprint(old) {
					t.Errorf("the holder of %d after the new default: uid %q, want it kept", old, uidOf(rec))
				}
			}
		})
	}
}
