package node_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	iidentity "github.com/cubbit/dittofs/internal/identity"
	"github.com/cubbit/dittofs/internal/node"
	"github.com/cubbit/dittofs/internal/node/nodetest"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv/keys"
	"github.com/cubbit/dittofs/pkg/node/apiv1"
	"github.com/cubbit/dittofs/pkg/settings"
)

// RFC 13 section 6's row, "refused, never replaced" and "checked twice": for
// every key the node's table declares, a value out of range and one of the
// wrong type are refused through the API and again by the reconcile, naming
// the key and a stable fragment of the rule, and the effective value never
// changes: no component runs a default in the place of what the operator
// asked (RFC 13 section 6). A key whose type admits every
// value holds its reason here instead of a silent skip, and a key that joins
// the table without an entry fails the coverage test below.

// rowFixture is one value the row checks a key with: its raw JSON as the API
// states it and as the row stores it, and the stable substring of the rule
// the status refusal's detail must hold, never the body's full wording.
type rowFixture struct {
	value    string
	fragment string
	field    string // the field the API's refusal names instead of the key
	named    string // the text naming the field in the status detail, where it is not the key
	none     string // why no value of this kind exists, when value is empty
	applied  bool   // refused by identity's own apply: its kept value is the component's
	detail   string // text the API's detail holds, where the field alone does not tell the refusal
	differs  string // why the status detail does not end with the API's rule, when it does not
}

// rowValue is one key of the row's table, with its two values.
type rowValue struct {
	section string
	key     string
	node    bool
	at      entity.ScopeKind // the seeded store's or namespace's scope, for a key of one
	out     rowFixture
	wrong   rowFixture
}

// byRoute and bySeal are why the API answers no rule for a value the node's
// status refuses with one: the API refuses it before the table judges it.
const (
	byRoute = "the API refuses the key by the route that owns it, before the table judges the value"
	bySeal  = "the API's seal refuses a value that is no JSON string before the table judges it"
)

// validationStore and validationNamespace are the remote store and the
// namespace on it the row seeds whole, whose keys it writes, and
// validationShare the share in that namespace.
var (
	validationStore     = [16]byte{0: 'v', 15: 1}
	validationNamespace = [16]byte{0: 'v', 15: 2}
	validationShare     = entity.ShareID{0: 'v', 15: 3}
)

// path is the API path e's key is written through: the installation's
// settings, the node's own for a key of its scope, or the seeded store's,
// namespace's or share's.
func (e rowValue) path(h *nodetest.Harness) string {
	switch {
	case e.node:
		return "/api/v1/nodes/" + uuid.UUID(h.NodeID()).String() + "/settings/" + e.key
	case e.at == entity.ScopeRemote:
		return "/api/v1/stores/" + uuid.UUID(validationStore).String() + "/settings/" + e.key
	case e.at == entity.ScopeNamespace:
		return "/api/v1/namespaces/" + uuid.UUID(validationNamespace).String() + "/settings/" + e.key
	case e.at == entity.ScopeShare:
		return "/api/v1/shares/" + validationShare.String() + "/settings/" + e.key
	}

	return "/api/v1/settings/" + e.key
}

// scope is the scope e's key is written at.
func (e rowValue) scope(h *nodetest.Harness) entity.SettingScope {
	switch {
	case e.node:
		return entity.SettingScope{Kind: entity.ScopeNode, ID: h.NodeID()}
	case e.at == entity.ScopeRemote:
		return entity.SettingScope{Kind: entity.ScopeRemote, ID: validationStore}
	case e.at == entity.ScopeNamespace:
		return entity.SettingScope{Kind: entity.ScopeNamespace, ID: validationNamespace}
	case e.at == entity.ScopeShare:
		return entity.SettingScope{Kind: entity.ScopeShare, ID: validationShare}
	}

	return installationScope
}

// is a rowFixture with its value and the fragment, and the two names left
// empty for the key's own.
func is(value, fragment string) rowFixture {
	return rowFixture{value: value, fragment: fragment}
}

// validationRows is the row's table: every key the node's table declares,
// the ten sections of newTable (internal/node/settings.go), 60 keys. The
// keytab's out-of-range value is a reference naming no secret, so its refusal
// is the node's own line for a secret that does not open, not the secret
// provider's error. directory_stale_grace holds no own Validate fragment: the
// duration decode itself refuses a leading minus (pkg/settings/decode.go,
// durationRule), so the negative never reaches the section's rule and the
// record names the row. bind_credential's out-of-range value is a reference
// naming no secret: the API's seal refuses it as no JSON string, and the
// reconcile's secrets pass refuses the stored row, since its version does not
// open. The remote store's credential holds no such entry: no client holds it,
// so no pass reads it, and the API cannot build a reference naming no secret.
// Its endpoint and credential are refused at the API by the setting route
// itself, which leaves both to the store's own routes, as the keytab's is.
// Every other key of the remote store is refused by its section's Validate,
// whose rule opens with the field's json name, so the detail is asked for
// that name; the bucket's and the prefix's rules are judged before
// the gates that refuse a change of a location key.
var validationRows = []rowValue{
	{
		section: "api", key: "api.session_lifetime",
		out: is(`"0s"`, "is not positive"), wrong: is(`1`, "must be a duration with a unit"),
	},
	{
		section: "api", key: "api.token_max_lifetime",
		out: is(`"0s"`, "is not positive"), wrong: is(`1`, "must be a duration with a unit"),
	},
	{
		section: "audit", key: "audit.retention",
		out: is(`"1h"`, "is under"), wrong: is(`1`, "must be a duration with a unit"),
	},
	{
		section: "open_state", key: "open_state.lease",
		out: is(`"5s"`, "a client lease is whole seconds from 10s to 1h0m0s, got 5s"), wrong: is(`1`, "must be a duration with a unit"),
	},
	{
		section: "open_state", key: "open_state.proposals_per_source",
		out: is(`0`, "proposals per source must be from 1 to 4096, got 0"), wrong: is(`"1"`, "must be a number"),
	},
	{
		section: "identity", key: "identity.id_range",
		out:   is(`{"lo":200,"hi":100}`, "low end 200 above high end 100"),
		wrong: is(`7`, "must be an object"),
	},
	{
		section: "identity", key: "identity.ntlm",
		out:   rowFixture{none: "a bool admits every value and the section holds no rule for it"},
		wrong: is(`7`, "must be true or false"),
	},
	{
		section: "identity", key: "identity.netbios_name",
		out:   is(`"THIS-NETBIOS-NAME-IS-TOO-LONG"`, "is longer than 15 bytes"),
		wrong: is(`7`, "must be a string"),
	},
	{
		section: "identity", key: "identity.keytab",
		out: rowFixture{
			value: `[26,0,0,0,0,0,0,0,0,0,0,0,0,0,0,26]`, differs: byRoute,
			fragment: "names a secret of kind keytab that could not be read or opened",
			named:    "identity.keytab: ",
		},
		wrong: rowFixture{value: `7`, fragment: "must be a secret reference", differs: byRoute},
	},
	{
		section: "identity", key: "identity.directory_stale_grace",
		out: is(
			`"-1s"`,
			"must start with a number",
		), wrong: is(`1`, "must be a duration with a unit"),
	},
	{
		section: "identity", key: "identity.nfs4_domain",
		out:   is(`"has@at"`, "outside [A-Za-z0-9.-]"),
		wrong: is(`7`, "must be a string"),
	},
	{
		section: "identity", key: "identity.id_source",
		out:   is(`{"source":"none"}`, `source: "none" is neither attributes nor sssd`),
		wrong: is(`7`, "must be an object"),
	},
	{
		section: "identity.directory", key: "identity.directory.schema",
		out:   is(`"notad"`, "is neither"),
		wrong: is(`7`, "must be a string"),
	},
	{
		section: "identity.directory", key: "identity.directory.address",
		out:   is(`"https://directory.invalid"`, "is not ldaps:// or ldap://"),
		wrong: is(`7`, "must be a string"),
	},
	{
		section: "identity.directory", key: "identity.directory.base",
		out:   rowFixture{none: "no rule on any string"},
		wrong: is(`7`, "must be a string"),
	},
	{
		section: "identity.directory", key: "identity.directory.bind_name",
		out:   rowFixture{none: "no rule on any string"},
		wrong: is(`7`, "must be a string"),
	},
	{
		section: "identity.directory", key: "identity.directory.bind_credential",
		out: rowFixture{
			value: `[26,0,0,0,0,0,0,0,0,0,0,0,0,0,0,26]`, field: "spec.value",
			detail: "as a JSON string", differs: bySeal,
			fragment: "names a secret of kind directory credential " +
				"that could not be read or opened",
			named: "identity.directory.bind_credential: ",
		},
		wrong: rowFixture{
			value: `7`, fragment: "must be a secret reference", field: "spec.value",
			detail: "as a JSON string", differs: bySeal,
		},
	},
	{
		section: "identity.directory", key: "identity.directory.trust_roots",
		out:   is(`"not-a-pem"`, "not a list of PEM certificates"),
		wrong: is(`7`, "must be a string"),
	},
	{
		section: "identity.directory", key: "identity.directory.realm",
		out:   is(`"realm"`, "holds the lower-case letter"),
		wrong: is(`7`, "must be a string"),
	},
	{
		section: "identity.directory", key: "identity.directory.netbios_domain",
		out: rowFixture{
			value: `"testname"`, fragment: "netbios_domain", applied: true,
			differs: "the clash is judged by identity's own apply, which words it apart " +
				"from the table's rule the API runs",
		},
		wrong: is(`7`, "must be a string"),
	},
	{
		section: "identity.directory", key: "identity.directory.user_name_attr",
		out:   is(`"bad name!"`, "is neither an attribute name nor a numeric OID"),
		wrong: is(`7`, "must be a string"),
	},
	{
		section: "identity.directory", key: "identity.directory.group_name_attr",
		out:   is(`"bad name!"`, "is neither an attribute name nor a numeric OID"),
		wrong: is(`7`, "must be a string"),
	},
	{
		section: "identity.directory", key: "identity.directory.dc_address",
		out:   rowFixture{none: "no rule on any string"},
		wrong: is(`7`, "must be a string"),
	},
	{
		section: "identity.directory", key: "identity.directory.dns_server",
		out:   rowFixture{none: "no rule on any string"},
		wrong: is(`7`, "must be a string"),
	},
	{
		section: "identity.directory", key: "identity.directory.require_pac",
		out:   rowFixture{none: "a bool admits every value, nil the unset default"},
		wrong: is(`7`, "must be true or false"),
	},
	{
		section: "adapters.nfs", key: "adapters.nfs.port",
		out: is(`70000`, "must be between 0 and 65535"), wrong: is(`"1"`, "must be a number"),
	},
	{
		section: "adapters.nfs", key: "adapters.nfs.drain_timeout",
		out: is(`"1s"`, "is below"), wrong: is(`1`, "must be a duration with a unit"),
	},
	{
		section: "adapters.nfs", key: "adapters.nfs.idle_timeout",
		out: is(`"0s"`, "is not positive"), wrong: is(`1`, "must be a duration with a unit"),
	},
	{
		section: "adapters.nfs", key: "adapters.nfs.write_timeout",
		out: is(`"0s"`, "is not positive"), wrong: is(`1`, "must be a duration with a unit"),
	},
	{
		section: "adapters.nfs", key: "adapters.nfs.handshake_timeout",
		out: is(`"0s"`, "is not positive"), wrong: is(`1`, "must be a duration with a unit"),
	},
	{
		section: "adapters.nfs", key: "adapters.nfs.read_timeout",
		out: is(`"0s"`, "is not positive"), wrong: is(`1`, "must be a duration with a unit"),
	},
	{
		section: "adapters.nfs", key: "adapters.nfs.disabled_operations",
		out: is(`[""]`, "empty operation name"), wrong: is(`7`, "must be a list"),
	},
	{
		section: "adapters.nfs", key: "adapters.nfs.tls",
		out: is(`{"mode":"strict"}`, "is not one of"), wrong: is(`7`, "must be an object"),
	},
	{
		section: "adapters.nfs", key: "adapters.nfs.versions",
		out: is(`{"min":"2.0","max":"4.2"}`, "is not one of"), wrong: is(`7`, "must be an object"),
	},
	{
		section: "adapters.nfs", key: "adapters.nfs.impl_id",
		out:   is(`{"date":{"nseconds":1000000000}}`, "is above 999999999"),
		wrong: is(`7`, "must be an object"),
	},
	{
		section: "adapters.nfs", key: "adapters.nfs.enabled",
		out:   rowFixture{none: "a bool admits every value"},
		wrong: is(`7`, "must be true or false"),
	},
	{
		section: "adapters.smb", key: "adapters.smb.port",
		out: is(`70000`, "must be between 0 and 65535"), wrong: is(`"1"`, "must be a number"),
	},
	{
		section: "adapters.smb", key: "adapters.smb.drain_timeout",
		out: is(`"1s"`, "is below"), wrong: is(`1`, "must be a duration with a unit"),
	},
	{
		section: "adapters.smb", key: "adapters.smb.idle_timeout",
		out: is(`"0s"`, "is not positive"), wrong: is(`1`, "must be a duration with a unit"),
	},
	{
		section: "adapters.smb", key: "adapters.smb.write_timeout",
		out: is(`"0s"`, "is not positive"), wrong: is(`1`, "must be a duration with a unit"),
	},
	{
		section: "adapters.smb", key: "adapters.smb.handshake_timeout",
		out: is(`"0s"`, "is not positive"), wrong: is(`1`, "must be a duration with a unit"),
	},
	{
		section: "adapters.smb", key: "adapters.smb.read_timeout",
		out: is(`"0s"`, "is not positive"), wrong: is(`1`, "must be a duration with a unit"),
	},
	{
		section: "adapters.smb", key: "adapters.smb.disabled_operations",
		out: is(`[""]`, "empty operation name"), wrong: is(`7`, "must be a list"),
	},
	{
		section: "adapters.smb", key: "adapters.smb.dialects",
		out: is(
			`{"min":"2.0","max":"3.0.2"}`,
			"is not one of",
		), wrong: is(`7`, "must be an object"),
	},
	{
		section: "adapters.smb", key: "adapters.smb.pending_timeout",
		out: is(`"0s"`, "is not positive"), wrong: is(`1`, "must be a duration with a unit"),
	},
	{
		section: "adapters.smb", key: "adapters.smb.recall_timeout",
		out: is(
			`"30s"`,
			"does not exceed the break deadline",
		), wrong: is(`1`, "must be a duration with a unit"),
	},
	{
		section: "adapters.smb", key: "adapters.smb.enabled",
		out:   rowFixture{none: "a bool admits every value"},
		wrong: is(`7`, "must be true or false"),
	},
	{
		section: "connection_limit", key: "connection_limit", node: true,
		out: is(`0`, "must be at least 1, got 0"), wrong: is(`"1"`, "must be a number"),
	},
	{
		section: "remote", key: "remote.endpoint", at: entity.ScopeRemote,
		out: rowFixture{
			value: `"http://store.invalid"`, fragment: "is not https", named: "endpoint: ",
			differs: byRoute,
		},
		wrong: rowFixture{value: `7`, fragment: "must be a string", differs: byRoute},
	},
	{
		section: "remote", key: "remote.region", at: entity.ScopeRemote,
		out:   rowFixture{value: `""`, fragment: "is empty", named: "region: "},
		wrong: is(`7`, "must be a string"),
	},
	{
		section: "remote", key: "remote.trust_roots", at: entity.ScopeRemote,
		out:   rowFixture{value: `"not-a-pem"`, fragment: "is not a PEM block", named: "trust_roots: "},
		wrong: is(`7`, "must be a string"),
	},
	{
		section: "remote", key: "remote.bucket", at: entity.ScopeRemote,
		out:   rowFixture{value: `""`, fragment: "is empty", named: "bucket: "},
		wrong: is(`7`, "must be a string"),
	},
	{
		section: "remote", key: "remote.storage_class", at: entity.ScopeRemote,
		out: rowFixture{
			value: `"GLACIER"`, fragment: "is not a class whose gets need no restore",
			named: "storage_class: ",
		},
		wrong: is(`7`, "must be a string"),
	},
	{
		section: "remote", key: "remote.credential", at: entity.ScopeRemote,
		out: rowFixture{none: "a reference naming no secret passes the reconcile today " +
			"(no client holds a store's credential, so no pass reads it, and the API cannot build one)"},
		wrong: rowFixture{value: `7`, fragment: "must be a secret reference", differs: byRoute},
	},
	{
		section: "remote", key: "remote.block_target", at: entity.ScopeRemote,
		out:   rowFixture{value: `"512KiB"`, fragment: "is outside", named: "block_target: "},
		wrong: is(`true`, "must be a size"),
	},
	{
		section: "remote", key: "remote.transforms", at: entity.ScopeRemote,
		out:   rowFixture{value: `[{"name":"rot13"}]`, fragment: "is not registered", named: "transforms: "},
		wrong: is(`7`, "must be a list"),
	},
	{
		section: "remote", key: "remote.require", at: entity.ScopeRemote,
		out:   rowFixture{value: `["rot13"]`, fragment: "is not registered", named: "require: "},
		wrong: is(`7`, "must be a list"),
	},
	{
		section: "remote", key: "remote.materials", at: entity.ScopeRemote,
		out: rowFixture{
			value: `{"key_file":""}`, fragment: "no key file", named: "materials: ", differs: byRoute,
		},
		wrong: rowFixture{value: `7`, fragment: "must be an object", differs: byRoute},
	},
	{
		section: "remote", key: "remote.escrowed", at: entity.ScopeRemote,
		out: rowFixture{
			value: `[{"master_key_id":"x","fingerprint":"","proof":""}]`, fragment: "is not 64 hex digits",
			named: "escrowed: ", differs: byRoute,
		},
		wrong: rowFixture{value: `7`, fragment: "must be a list", differs: byRoute},
	},
	{
		section: "remote", key: "remote.kmip_client_key", at: entity.ScopeRemote,
		out: rowFixture{
			value: `[26,0,0,0,0,0,0,0,0,0,0,0,0,0,0,26]`, fragment: "set without materials.kmip",
			named: "kmip_client_key: ", field: "spec.value", detail: "as a JSON string", differs: bySeal,
		},
		wrong: rowFixture{
			value: `7`, fragment: "must be a secret reference", field: "spec.value",
			detail: "as a JSON string", differs: bySeal,
		},
	},
	{
		section: "remote.prefix", key: "remote.prefix", at: entity.ScopeNamespace,
		out:   rowFixture{value: `"x"`, fragment: `does not end in "/"`},
		wrong: is(`7`, "must be a string"),
	},
	{
		section: "remote.block_format_version", key: "remote.block_format_version", at: entity.ScopeNamespace,
		out: is(`0`, "is not one any codec reads"), wrong: is(`"1"`, "must be a number"),
	},
	{
		section: "encrypts", key: "encrypts", at: entity.ScopeNamespace,
		out:   rowFixture{none: "a bool admits every value; the create judges it against the store's chain"},
		wrong: is(`7`, "must be true or false"),
	},
	{
		section: "journal_limit", key: "journal_limit", at: entity.ScopeShare,
		out:   is(`9223372036854775808`, "is above the largest limit a journal takes"),
		wrong: is(`true`, "must be a size"),
	},
	{
		section: "atime", key: "atime", at: entity.ScopeShare,
		out:   is(`"strict"`, `is "relative" or "off"`),
		wrong: is(`7`, "must be a string"),
	},
}

// validationSeeds are the two valid rows the row needs in place first, and
// the values every erased seed row returns to: the directory's address, so
// its required key holds and the section's keys are listed and the NetBIOS
// domain's clash judged, and the NetBIOS name the clash is judged against.
var validationSeeds = map[string]string{
	"identity.directory.address": `"ldaps://directory.invalid"`,
	"identity.netbios_name":      `"TESTNAME"`,
}

// seedValidationRows writes the seed rows through the API, where both stay
// for the whole run until a planted refusal replaces and is erased, and,
// through the store, a remote store whole and a namespace on it with its
// prefix, its block format version and encrypts, so the remote tier's four sections
// list their keys, and a share in that namespace with its journal_limit and
// atime, so the share's sections list their keys: the rows' IDs are the table's own, which
// a create through the API would mint. It returns every seed row, for the
// write that puts a replaced or erased one back.
func seedValidationRows(t *testing.T, w *wired) []entity.Setting {
	t.Helper()

	var seeds []entity.Setting

	for key, value := range validationSeeds {
		r := w.putSetting(t, w.admin, "/api/v1/settings/"+key, value)

		if r.status != http.StatusOK {
			t.Fatalf("seed %s %s: answered %d %s, want 200", key, value, r.status, r.body)
		}

		seeds = append(seeds, entity.Setting{Scope: installationScope, Key: key, Value: []byte(value)})
	}

	ns := entity.SettingScope{Kind: entity.ScopeNamespace, ID: validationNamespace}
	remote := append(wholeStore(t, w.h, validationStore),
		entity.Setting{Scope: ns, Key: "remote.prefix", Value: []byte(`"p/"`)},
		entity.Setting{Scope: ns, Key: "remote.block_format_version", Value: []byte(`1`)},
		entity.Setting{Scope: ns, Key: "encrypts", Value: []byte(`false`)},
		entity.Setting{Scope: entity.SettingScope{Kind: entity.ScopeShare, ID: validationShare}, Key: "journal_limit", Value: []byte(`"1GiB"`)},
		entity.Setting{Scope: entity.SettingScope{Kind: entity.ScopeShare, ID: validationShare}, Key: "atime", Value: []byte(`"off"`)},
	)

	// decision: the store, namespace and share are written through the store,
	// as the API mints their IDs and this row's paths name fixed ones.
	// Withdrawn if the paths are built from what the API's creates answer.
	err := w.h.Store().ControlPlane().Write(t.Context(), entity.WriteMeta{}, func(tx entity.ControlPlaneTx) error {
		if _, err := tx.PutNamespace(entity.Namespace{ID: validationNamespace, Store: validationStore}, 0); err != nil {
			return err
		}
		_, err := tx.PutShare(entity.Share{ID: validationShare, Name: "validation", Path: "/validation", Root: entity.NewFileID(),
			Namespaces: []entity.NamespaceGen{{Generation: 1, Namespace: validationNamespace}}}, 0)
		return err
	})
	if err != nil {
		t.Fatalf("seed the namespace and its share: %v", err)
	}

	for _, row := range remote {
		putRowGen(t, w.h, row.Scope, row.Key, row.Value)
	}

	return append(seeds, remote...)
}

// refusedRecordAt is the record of key refused at scope, if any, matching the
// ref as the node stores it.
func refusedRecordAt(
	refused []entity.RefusedRecord,
	scope entity.SettingScope,
	key string,
) (entity.RefusedRecord, bool) {
	want := entity.SettingRef(scope, key)

	i := slices.IndexFunc(refused, func(r entity.RefusedRecord) bool {
		return r.Record.Kind == want.Kind && string(r.Record.ID) == string(want.ID)
	})

	if i < 0 {
		return entity.RefusedRecord{}, false
	}

	return refused[i], true
}

// Every fixture value is refused by the write through the API, naming the
// field, and it changes nothing: no setting row moves and the snapshot the
// node published still holds the default or the earlier value of the section.
// Catches a validator that drifts into accepting what the table's rules
// refuse, or into clamping or replacing it: a value the operator never asked
// for would run in the place of the refused one (RFC 13 section 6).
func TestSettingsValidationFixtureRefusesEveryValue(t *testing.T) {
	w := newWired(t, true, nil)
	seedValidationRows(t, w)
	caughtUp(t, w.h)

	// The settings row space is compared as the node's own raw store sees
	// it, and the published snapshot against its baseline, after every
	// refused write of the loop.
	before := rawRows(t, w.fault, []byte{keys.KindCFG})

	base := w.h.Node().Settings()

	for _, e := range validationRows {
		for _, f := range [2]rowFixture{e.out, e.wrong} {
			if f.value == "" {
				if f.none == "" {
					t.Errorf("%s: the entry holds neither a value nor a reason", e.key)
				}

				continue
			}

			r := w.putSetting(t, w.admin, e.path(w.h), f.value)

			if r.status != http.StatusBadRequest {
				t.Errorf(
					"PUT %s %s: answered %d %s, want 400: the write was judged by the "+
						"settings table and never planted", e.key, f.value, r.status, r.body)

				continue
			}

			p := r.problem(t)

			if p.Code != "invalid" {
				t.Errorf("PUT %s %s: answered code %q, want %q",
					e.key, f.value, p.Code, "invalid")
			}

			want := e.key

			if f.field != "" {
				want = f.field
			}

			if f.detail != "" && !strings.Contains(p.Detail, f.detail) {
				t.Errorf("PUT %s %s: the refusal's detail %q holds no %q, the rule it broke",
					e.key, f.value, p.Detail, f.detail)
			}

			if p.Field != want {
				t.Errorf("PUT %s %s: the refusal names field %q, want %q",
					e.key, f.value, p.Field, want)
			} else if d := changedKeys(
				before, rawRows(t, w.fault, []byte{keys.KindCFG}),
			); len(d) != 0 {
				t.Errorf("PUT %s %s: rows a refused write added, removed or rewrote: %v, want none",
					e.key, f.value, d)
			}
		}
	}

	caughtUp(t, w.h)

	if d := settings.Diff(base, w.h.Node().Settings()); len(d) != 0 {
		t.Errorf("the keys a refused write made effective: %v, want none, the snapshot "+
			"holding the default or the earlier value of every section", d)
	}
}

// Every fixture value the API refuses, planted behind the check as the
// store's own write would bypass it (internal/node/settings_walk_test.go,
// putRowGen), is refused again by the reconcile: no row of the section
// publishes and the node's status, read from the node itself, reports the
// key the record names, at the generation the write raised, with a 422 whose
// detail holds the rule, and the component keeps its earlier value: the
// published snapshot and, for every entry, identity's own applied directory
// and settings, which it reads from the walk's raw snapshot. Erased, the row
// returns the section to its baseline and the refusal goes. Catches
// a walk or an apply that no longer re-checks a stored record, and a status
// the component never reported (RFC 13 section 6: checked twice).
func TestSettingsValidationFixtureRefusedAtReconcile(t *testing.T) {
	w := newWired(t, true, nil)
	seeds := seedValidationRows(t, w)
	caughtUp(t, w.h)

	base := w.h.Node().Settings()

	// The clash's kept value lives in the component, so its baseline is the
	// state identity last applied, read as the node's own status reads it.
	baseName, err := w.h.Node().ComputerName()
	if err != nil {
		t.Fatalf("the node's NetBIOS name: %v", err)
	}

	baseIdentity := w.h.Node().AppliedIdentity()

	for _, e := range validationRows {
		scope := e.scope(w.h)

		for _, f := range [2]rowFixture{e.out, e.wrong} {
			if f.value == "" {
				continue
			}

			// The API's answer to the same value, refused and writing
			// nothing, is the rule the node's status must print.
			r := w.putSetting(t, w.admin, e.path(w.h), f.value)

			if r.status != http.StatusBadRequest {
				t.Errorf("PUT %s %s: answered %d %s, want 400, the API's refusal the "+
					"status is held against", e.key, f.value, r.status, r.body)

				continue
			}

			api := r.problem(t)

			gen := putRowGen(t, w.h, scope, e.key, []byte(f.value))

			caughtUp(t, w.h)

			rec, ok := refusedRecordAt(w.h.Node().Refused(), scope, e.key)

			if !ok {
				t.Errorf("%s %s: no refused record names %s among %s, want one, the "+
					"reconcile re-checking the stored record", e.key, f.value, e.key,
					refusedIDs(w.h.Node().Refused()))
			} else {
				if rec.Generation != gen {
					t.Errorf("%s %s: the refused record's generation %d, want %d, the "+
						"generation the write raised", e.key, f.value, rec.Generation, gen)
				}

				var p apiv1.Problem

				if err := json.Unmarshal(rec.Error, &p); err != nil {
					t.Fatalf("the refusal of %s: %s is no problem: %v", e.key, rec.Error, err)
				}

				if p.Status != http.StatusUnprocessableEntity {
					t.Errorf("%s %s: the refusal's status %d, want %d",
						e.key, f.value, p.Status, http.StatusUnprocessableEntity)
				}

				if f.fragment != "" && !strings.Contains(p.Detail, f.fragment) {
					t.Errorf("%s %s: the refusal's detail %q holds no %q, the rule the "+
						"record was refused by", e.key, f.value, p.Detail, f.fragment)
				}

				if !strings.Contains(p.Detail, f.named) {
					t.Errorf("%s %s: the refusal's detail %q does not name the field by %q",
						e.key, f.value, p.Detail, f.named)
				}

				sameRule := api.Rule != "" && strings.HasSuffix(p.Detail, ": "+api.Rule)

				switch {
				case f.differs == "" && !sameRule:
					t.Errorf("%s %s: the refusal's detail %q does not end with the rule %q "+
						"the API answered for the same value", e.key, f.value, p.Detail, api.Rule)
				// A rule that opens with the member's name names the key and
				// drops the name; one that opens with none names the section
				// and holds the field itself.
				case f.differs == "" &&
					!strings.HasSuffix(p.Detail, e.key+": "+api.Rule) &&
					!strings.HasSuffix(p.Detail, e.section+": "+api.Rule):
					t.Errorf("%s %s: the refusal's detail %q ends with neither %q nor %q, "+
						"the key or the section once and then the API's rule", e.key, f.value,
						p.Detail, e.key+": "+api.Rule, e.section+": "+api.Rule)
				case f.differs != "" && sameRule:
					t.Errorf("%s %s: the refusal's detail %q ends with the API's rule %q, "+
						"want the exception gone: %s", e.key, f.value, p.Detail, api.Rule,
						f.differs)
				case f.differs != "" && !f.applied && api.Rule != "":
					t.Errorf("%s %s: the API answered the rule %q, want none, the value "+
						"refused before the table judges it: %s", e.key, f.value, api.Rule,
						f.differs)
				case f.differs != "" && f.applied && api.Rule == "":
					t.Errorf("%s %s: the API answered no rule, want the table's own, "+
						"the value judged by the table: %s", e.key, f.value, f.differs)
				}
			}

			// Identity reads its two sections from the walk's raw snapshot,
			// not the published one (applyIdentity), so a refused row there
			// can reach it as a default while the snapshot below still holds
			// the baseline: its applied directory and settings are compared
			// with the baseline for every entry, not only the ones its own
			// apply refuses. The NetBIOS clash is held by the component
			// alone (the walk read the section clean and publishes the row
			// the apply refused), so its kept name is read from the node too.
			gotIdentity := w.h.Node().AppliedIdentity()

			if !reflect.DeepEqual(gotIdentity.Directory, baseIdentity.Directory) {
				t.Errorf("%s %s: the directory identity applied %+v, want the baseline "+
					"%+v, the component keeping its earlier value",
					e.key, f.value, gotIdentity.Directory, baseIdentity.Directory)
			}

			if !reflect.DeepEqual(gotIdentity.Settings, baseIdentity.Settings) {
				t.Errorf("%s %s: the settings identity applied %+v, want the baseline "+
					"%+v, the component keeping its earlier value",
					e.key, f.value, gotIdentity.Settings, baseIdentity.Settings)
			}

			if f.applied {
				if got, err := w.h.Node().ComputerName(); err != nil || got != baseName {
					t.Errorf("%s %s: the NetBIOS name the node answers %q, %v; want the "+
						"baseline %q, the component keeping its earlier value",
						e.key, f.value, got, err, baseName)
				}
			} else if d := settings.Diff(base, w.h.Node().Settings()); len(d) != 0 {
				t.Errorf("%s %s: the keys a refused section made effective: %v, want none, "+
					"the component keeping its earlier value", e.key, f.value, d)
			}

			erase(t, w.fault, scope, e.key)

			// An erased row raises no generation, and a pass applies only
			// when the settings moved (internal/node/reconcile.go, due), so
			// the record stands until the next write makes a pass re-read
			// the rows. Write the seed rows again: their own baseline
			// values, they raise the generation the pass reads the erased
			// row's absence at, and a seed the planted value replaced is
			// back.
			for _, seed := range seeds {
				putRowGen(t, w.h, seed.Scope, seed.Key, seed.Value)
			}

			caughtUp(t, w.h)

			if _, ok := refusedRecordAt(w.h.Node().Refused(), scope, e.key); ok {
				t.Errorf("%s: the refusal stayed after the row was erased and the "+
					"settings read again, want it gone", e.key)
			}

			if d := settings.Diff(base, w.h.Node().Settings()); len(d) != 0 {
				t.Errorf("%s: the keys an erased row left changed: %v, want none, the "+
					"baseline value back", e.key, d)
			}
		}
	}
}

// clampTuning is a section whose validator does RFC 13 section 6's worst: it
// accepts an out-of-range value silently, running what it holds instead of
// refusing it and naming the rule.
type clampTuning struct {
	Level int `json:"level" class:"live"`
}

func (c clampTuning) Validate() error { return nil }

// refused is the row's check of one record's value, callable on its own: the
// value the record holds is one its section must refuse, and nil answers
// that both halves do. The write through the API is refused naming the
// field, and the same value, planted behind the check as the store's own
// write would, is refused again by the reconcile: the node's status reports
// the key, at the generation the write raised, with the rule. An error names
// the record's violation of section 6: the API answered 200 and the section
// runs the value, a default in the place of what was asked, or the reconcile
// left the stored record unreported.
func (w *wired) refused(t *testing.T, e rowValue, f rowFixture) error {
	t.Helper()

	scope := e.scope(w.h)

	r := w.putSetting(t, w.admin, e.path(w.h), f.value)

	if r.status != http.StatusBadRequest {
		err := fmt.Errorf("%s %s: the API answered %d %s, not a refusal: the section "+
			"runs what was asked of another rule", e.key, f.value, r.status, r.body)

		erase(t, w.fault, scope, e.key)

		caughtUp(t, w.h)

		return err
	}

	p := r.problem(t)

	want := e.key

	if f.field != "" {
		want = f.field
	}

	if p.Field != want {
		return fmt.Errorf("%s %s: the API's refusal names field %q, want %q",
			e.key, f.value, p.Field, want)
	}

	gen := putRowGen(t, w.h, scope, e.key, []byte(f.value))

	caughtUp(t, w.h)

	rec, ok := refusedRecordAt(w.h.Node().Refused(), scope, e.key)

	if !ok {
		err := fmt.Errorf("%s %s: the node reported no refusal naming %s among %s",
			e.key, f.value, e.key, refusedIDs(w.h.Node().Refused()))

		erase(t, w.fault, scope, e.key)

		caughtUp(t, w.h)

		return err
	}

	defer func() {
		erase(t, w.fault, scope, e.key)

		caughtUp(t, w.h)
	}()

	if rec.Generation != gen {
		return fmt.Errorf("%s %s: the refused record's generation %d, want %d",
			e.key, f.value, rec.Generation, gen)
	}

	var pr apiv1.Problem

	if err := json.Unmarshal(rec.Error, &pr); err != nil {
		return fmt.Errorf("%s %s: the refusal %s is no problem: %v", e.key, f.value, rec.Error, err)
	}

	if pr.Status != http.StatusUnprocessableEntity {
		return fmt.Errorf("%s %s: the refusal's status %d, want %d",
			e.key, f.value, pr.Status, http.StatusUnprocessableEntity)
	}

	if f.fragment != "" && !strings.Contains(pr.Detail, f.fragment) {
		return fmt.Errorf("%s %s: the refusal's detail %q holds no %q",
			e.key, f.value, pr.Detail, f.fragment)
	}

	if !strings.Contains(pr.Detail, f.named) {
		return fmt.Errorf("%s %s: the refusal's detail %q does not name the field by %q",
			e.key, f.value, pr.Detail, f.named)
	}

	return nil
}

// refused's two answers, on sections the test declares and on the table's own
// entries: a section whose validator accepts an out-of-range value silently is
// the one class neither half reports, since the API answers 200, so the row's
// own check sees it and answers an error naming the key (RFC 13 section 6: a
// component must not clamp, round or fall back to a default); a section whose
// validator really validates, and the table's real entries, are answered nil.
// Catches a check that cannot see a component running a default, and a check
// that answers an error whatever the section does.
func TestRefusedOnASectionThatClamps(t *testing.T) {
	w := newWiredThen(t, true, nil, func(h *nodetest.Harness) {
		h.Node().DeclareSections(
			node.Declared{
				Prefix: "clampy",
				Section: settings.Of(
					"clampy",
					settings.At(entity.ScopeInstallation),
					clampTuning{Level: 1},
				),
				AtUse: true,
			},
			node.Declared{
				Prefix: "honest",
				Section: settings.Of(
					"honest",
					settings.At(entity.ScopeInstallation),
					missTuning{Level: 1},
				),
				AtUse: true,
			},
		)
	})

	seedValidationRows(t, w)

	caughtUp(t, w.h)

	rec := rowValue{
		section: "clampy", key: "clampy.level",
		out: is("-1", "level must be between 0 and 100"),
	}

	err := w.refused(t, rec, rec.out)
	if err == nil {
		t.Fatal("refused on a section that clamps: returned nil, want an error")
	}

	if !strings.Contains(err.Error(), rec.key) {
		t.Errorf("refused on a section that clamps: %v, want it naming %s", err, rec.key)
	}

	honest := rowValue{
		section: "honest", key: "honest.level",
		out: is("-1", "level must be between 0 and 100"),
	}

	if err := w.refused(t, honest, honest.out); err != nil {
		t.Errorf("refused on a section that validates: %v, want nil", err)
	}

	for _, key := range []string{"api.session_lifetime", "identity.id_range", "adapters.smb.port"} {
		i := slices.IndexFunc(validationRows, func(e rowValue) bool { return e.key == key })

		if i < 0 {
			t.Fatalf("the table holds no entry %s", key)
		}

		e := validationRows[i]

		for _, f := range [2]rowFixture{e.out, e.wrong} {
			if err := w.refused(t, e, f); err != nil {
				t.Errorf("refused on %s %s: %v, want nil", e.key, f.value, err)
			}
		}
	}
}

// missTuning is a test-declared section of the coverage case: one key, whose
// honest validator bounds it.
type missTuning struct {
	Level int `json:"level" class:"live"`
}

func (m missTuning) Validate() error {
	if m.Level < 0 || m.Level > 100 {
		return fmt.Errorf("level must be between 0 and 100, got %d", m.Level)
	}

	return nil
}

// uncovered names, rather than fails on, the keys the node's snapshot lists
// that rows holds no entry for, under the section the snapshot lists it in: a
// key that joined the table without its invalid values.
func uncovered(t *testing.T, h *nodetest.Harness, rows []rowValue) []string {
	t.Helper()

	held := make(map[string]string, len(rows))

	for _, e := range rows {
		held[e.key] = e.section
	}

	var miss []string

	for _, c := range settings.Diff(nil, h.Node().Settings()) {
		if section, ok := held[c.Key]; !ok || section != c.Section {
			miss = append(miss, c.Key)
		}
	}

	return miss
}

// Every section and key the node's table declares is covered by the row's
// table, the test-declared section's included, and a section or a key that
// joins the table without its invalid values fails the row: the sections the
// snapshot lists are counted against the table's, as rows_bound_test.go's
// row does, and the coverage helper names the keys. Catches a key
// or a section shipped untested, whose out-of-range values nobody refuses.
func TestSettingsValidationTableCoversEveryDeclaredKey(t *testing.T) {
	w := newWiredThen(t, true, nil, func(h *nodetest.Harness) {
		h.Node().DeclareSections(
			node.Declared{
				Prefix: "rowmiss",
				Section: settings.Of(
					"rowmiss",
					settings.At(entity.ScopeInstallation),
					missTuning{Level: 1},
				),
				AtUse: true,
			},
		)
	})

	seedValidationRows(t, w)

	caughtUp(t, w.h)

	changes := settings.Diff(nil, w.h.Node().Settings())

	// The directory's section lists no key until its required address row
	// exists, and a section Diff does not list holds no key to check, so the
	// seed must have made it live.
	listed := []string{}

	for _, c := range changes {
		if !slices.Contains(listed, c.Section) {
			listed = append(listed, c.Section)
		}
	}

	if !slices.Contains(listed, iidentity.DirectorySectionName) {
		t.Fatalf("the snapshot lists no key of section %q among %v: seed its address row",
			iidentity.DirectorySectionName, listed)
	}

	table := w.h.Node().Table()

	for _, name := range listed {
		if table.PrefixOf(name) != name {
			t.Fatalf(
				"the snapshot lists section %q, the node table declares none of that name",
				name,
			)
		}
	}

	if len(listed) != len(table) {
		t.Fatalf("the snapshot lists keys of %d sections %v, of the node table's %d",
			len(listed), listed, len(table))
	}

	missed := rowValue{
		section: "rowmiss", key: "rowmiss.level",
		out: is("-1", "level must be between 0 and 100"),
	}

	// Every listed key of the whole table is covered, the declared section's
	// own entry included.
	all := append(slices.Clone(validationRows), missed)

	if miss := uncovered(t, w.h, all); len(miss) != 0 {
		t.Errorf("keys the table lists that the row's table lacks: %v, want none; a key "+
			"or a section joined without its invalid values", miss)
	}

	// The copy with one entry left out names the one key.
	cut := slices.DeleteFunc(slices.Clone(all), func(e rowValue) bool {
		return e.key == missed.key
	})

	if miss := uncovered(t, w.h, cut); len(miss) != 1 || miss[0] != missed.key {
		t.Errorf("the copy with %s left out: uncovered %v, want exactly [%s]",
			missed.key, miss, missed.key)
	}
}
