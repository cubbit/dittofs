package api

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/internal/identity"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/node/apiv1"
	"github.com/cubbit/dittofs/pkg/settings"
	"github.com/cubbit/dittofs/pkg/vfs/vfserr"
)

// provisionSecrets is the identity sections' part of the settings table,
// which names identity.keytab and identity.directory.bind_credential
// secrets.
var provisionSecrets = settings.Table{identity.Section(), identity.DirectorySection()}

// provisionExample declares an item of every kind the file takes.
const provisionExample = `# the site's records
source: site-a
revision: 3
prune: true
prune_snapshots: detach
settings:
  identity.ntlm: false
  identity.directory.bind_credential: {env: DFS_BIND}
nodes:
  0b7f0b1c-0000-4000-8000-000000000001:
    settings: {logging.level: debug}
stores:
  main:
    settings: {remote.endpoint: "https://s3.example"}
    credential: {file: /run/secrets/s3}
namespaces:
  photos:
    store: main
    settings: {content.compression: zstd}
users:
  alice: {uid: 1000, email: alice@example.com}
  bob: {}
groups:
  staff: {gid: 100}
shares:
  photos:
    path: /photos
    namespace: photos
    export_policy:
      flavors: [sys]
      clients: [{cidr: 10.0.0.0/8, access: read-write}]
    root: {owner: alice, group: staff, mode: "0750"}
    settings: {snapshots.directory: .snapshot}
    quota: {hard: {bytes: 1099511627776}}
grants:
  photos:
    - group: staff
      access: read
    - user: alice
      access: read-write
quotas:
  photos:
    - user: alice
      hard: {bytes: 10737418240, files: 100000}
`

// Each file the decoder refuses names the key or field that refused it.
func TestDecodeProvisioningRefuses(t *testing.T) {
	head := "source: s\nrevision: 1\n"
	for _, tc := range []struct {
		name, file, field string
		detail            string // a part of the refusal's text, when the row names one
	}{
		{"misspelled top-level key", "sorce: s\nrevision: 1\n", "sorce", ""},
		{"misspelled item key", head + "shares:\n  photos: {pth: /p}\n", "shares.photos.pth", ""},
		{"netgroup kind", head + "netgroups:\n  ng: {}\n", "netgroups", ""},
		{"export policy kind", head + "export_policies:\n  photos: {}\n", "export_policies", ""},
		{"membership kind", head + "memberships:\n  staff: [alice]\n", "memberships", ""},
		{"missing source", "revision: 1\n", "source", ""},
		{"missing revision", "source: s\n", "revision", ""},
		{"zero revision", "source: s\nrevision: 0\n", "revision", ""},
		{"negative revision", "source: s\nrevision: -1\n", "revision", ""},
		{"unknown prune disposition", head + "prune_snapshots: keep\n", "prune_snapshots", "want refuse"},
		{"repeated share name", head + "shares:\n  photos: {path: /a}\n  photos: {path: /b}\n", "shares.photos", ""},
		{"name other than its key", head + "users:\n  alice: {name: bob}\n", "users.alice.name", ""},
		{"grant with no principal kind", head + "grants:\n  photos:\n    - {access: read}\n", "grants.photos[0]", ""},
		{"grant with both principal kinds", head + "grants:\n  photos:\n    - {user: a, group: a, access: read}\n", "grants.photos[0]", ""},
		{"quota with no principal kind", head + "quotas:\n  photos:\n    - {hard: {bytes: 1}}\n", "quotas.photos[0]", ""},
		{"repeated grant principal", head + "grants:\n  photos:\n    - {group: staff, access: read}\n    - {group: staff, access: none}\n", "grants.photos", ""},
		{"store credential by value", head + "stores:\n  main: {credential: {value: c2VjcmV0}}\n", "stores.main.credential", "by reference"},
		{"store credential as a string", head + "stores:\n  main: {credential: s3cr3t}\n", "stores.main.credential", "by reference"},
		{"store credential naming both", head + "stores:\n  main: {credential: {env: A, file: /b}}\n", "stores.main.credential", "by reference"},
		{"secret setting by value", head + "settings:\n  identity.directory.bind_credential: s3cr3t\n", "settings.identity.directory.bind_credential", "by reference"},
		{"secret setting at a share by value", head + "shares:\n  photos:\n    settings: {identity.keytab: s3cr3t}\n", "shares.photos.settings.identity.keytab", "by reference"},
		{"status declared", head + "shares:\n  photos:\n    status: {state: quiesced}\n", "shares.photos.status", "system field"},
		{"wrong type", head + "users:\n  alice: {uid: many}\n", "users.alice.uid", ""},
		{"alias", head + "users:\n  alice: &a {uid: 1}\n  bob: *a\n", "users.bob", ""},
		{"non-string key", head + "settings:\n  1: x\n", "settings", ""},
		{"custom tag", head + "settings:\n  identity.ntlm: !!binary aGk=\n", "settings.identity.ntlm", ""},
		{"top-level status", head + "status: {}\n", "status", "system field"},
		{"user status", head + "users:\n  alice: {status: {}}\n", "users.alice.status", "system field"},
		{"secret setting at a node by value", head + "nodes:\n  n1:\n    settings: {identity.keytab: s3cr3t}\n", "nodes.n1.settings.identity.keytab", "by reference"},
		{"secret setting at a namespace by value", head + "namespaces:\n  photos:\n    settings: {identity.keytab: s3cr3t}\n", "namespaces.photos.settings.identity.keytab", "by reference"},
		{"secret setting at a store by value", head + "stores:\n  main:\n    settings: {identity.keytab: s3cr3t}\n", "stores.main.settings.identity.keytab", "by reference"},
		{"secret setting with an empty reference", head + "settings:\n  identity.keytab: {env: \"\"}\n", "settings.identity.keytab", "by reference"},
		{"store credential with an empty reference", head + "stores:\n  main: {credential: {file: \"\"}}\n", "stores.main.credential", "by reference"},
		{"secret behind a tag", head + "settings:\n  identity.keytab: !!int s3cr3t\n", "settings.identity.keytab", "!!int"},
		{"quota with both principal kinds", head + "quotas:\n  photos:\n    - {user: a, group: a}\n", "quotas.photos[0]", "exactly one"},
		{"repeated quota principal", head + "quotas:\n  photos:\n    - {user: a}\n    - {user: a}\n", "quotas.photos", "repeated principal"},
		{"group named other than its key", head + "groups:\n  staff: {name: wheel}\n", "groups.staff.name", ""},
		{"share named other than its key", head + "shares:\n  photos: {name: docs}\n", "shares.photos.name", ""},
		{"empty user name", head + "users:\n  \"\": {}\n", "users", "empty"},
		{"empty node name", head + "nodes:\n  \"\": {}\n", "nodes", "empty"},
		{"empty store name", head + "stores:\n  \"\": {}\n", "stores", "empty"},
		{"empty namespace name", head + "namespaces:\n  \"\": {store: main}\n", "namespaces", "empty"},
		{"empty group name", head + "groups:\n  \"\": {}\n", "groups", "empty"},
		{"empty share name", head + "shares:\n  \"\": {}\n", "shares", "empty"},
		{"empty grant share name", head + "grants:\n  \"\": [{user: a, access: read}]\n", "grants", "empty"},
		{"empty quota share name", head + "quotas:\n  \"\": [{user: a}]\n", "quotas", "empty"},
		{"not a number", head + "settings:\n  a: .nan\n", "settings.a", "finite"},
		{"infinite", head + "settings:\n  a: -.inf\n", "settings.a", "finite"},
		{"integer out of range", head + "settings:\n  a: 123456789012345678901234\n", "settings.a", "out of range"},
		{"integral float out of range", head + "settings:\n  a: 1e21\n", "settings.a", "out of range"},
		{"tagged mapping", head + "settings: !!set {a, b}\n", "settings", "plain mapping"},
		{"tagged sequence", head + "grants:\n  photos: !x []\n", "grants.photos", "plain mapping or sequence"},
		{"unprintable value", head + "settings:\n  a: \"\\0\"\n", "settings.a", "does not print"},
		{"unprintable key", head + "settings:\n  \"\\a\": 1\n", "settings.\a", "does not print"},
		{"invalid UTF-8", head + "settings:\n  a: \"\xff\"\n", "", "UTF-8"},
		{"nested too deep", head + "settings:\n  a: " + strings.Repeat("[", maxDepth+1) + strings.Repeat("]", maxDepth+1) + "\n", "settings.a", "nested more than"},
		{"two documents", head + "---\n" + head, "", ""},
		{"top-level list", "- a\n", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := decodeProvisioning([]byte(tc.file), provisionSecrets)
			var fe *fieldError
			if !errors.As(err, &fe) {
				t.Fatalf("decodeProvisioning(%q) = %v, want a *fieldError naming %q", tc.file, err, tc.field)
			}
			if fe.field != tc.field {
				t.Errorf("decodeProvisioning(%q) refused field %q (%v), want %q", tc.file, fe.field, err, tc.field)
			}
			if !strings.Contains(fe.detail, tc.detail) {
				t.Errorf("decodeProvisioning(%q) refused %s with %q, want it to say %q", tc.file, fe.field, fe.detail, tc.detail)
			}
			if !errors.Is(err, vfserr.ErrInvalid) {
				t.Errorf("decodeProvisioning(%q) = %v, want it to wrap ErrInvalid", tc.file, err)
			}
		})
	}
}

// A secret's value never reaches a refusal's text, however it is stated.
func TestDecodeProvisioningRefusalHidesTheSecret(t *testing.T) {
	for _, value := range []string{"s3cr3t", "!!int s3cr3t", "!!bool s3cr3t", "!!float s3cr3t", "{value: s3cr3t}"} {
		for _, file := range []string{
			"settings:\n  identity.directory.bind_credential: " + value + "\n",
			"stores:\n  main: {credential: " + value + "}\n",
		} {
			_, err := decodeProvisioning([]byte("source: s\nrevision: 1\n"+file), provisionSecrets)
			if err == nil || strings.Contains(err.Error(), "s3cr3t") {
				t.Errorf("decodeProvisioning(%q) = %v, want a refusal not naming the value", file, err)
			}
		}
	}
}

// The example decodes to what it declares: names from their keys, names
// kept as names where the API takes an ID, a secret's reference, grants in
// principal order.
func TestDecodeProvisioningExample(t *testing.T) {
	got, err := decodeProvisioning([]byte(provisionExample), provisionSecrets)
	if err != nil {
		t.Fatalf("decodeProvisioning(example) = %v, want nil", err)
	}
	uid, gid := uint32(1000), uint32(100)
	want := provisioningFile{
		Source: "site-a", Revision: 3, Prune: true, PruneSnapshots: entity.SnapshotsDetach,
		Settings: map[string]json.RawMessage{"identity.ntlm": json.RawMessage(`false`), "identity.directory.bind_credential": json.RawMessage(`{"env":"DFS_BIND"}`)},
		Nodes:    map[string]provisionedNode{"0b7f0b1c-0000-4000-8000-000000000001": {Settings: map[string]json.RawMessage{"logging.level": json.RawMessage(`"debug"`)}}},
		Stores: map[string]provisionedStore{"main": {
			Settings:   map[string]json.RawMessage{"remote.endpoint": json.RawMessage(`"https://s3.example"`)},
			Credential: &secretReference{File: "/run/secrets/s3"},
		}},
		Namespaces: map[string]provisionedNamespace{"photos": {
			NamespaceSpec: apiv1.NamespaceSpec{Settings: map[string]json.RawMessage{"content.compression": json.RawMessage(`"zstd"`)}},
			Store:         "main",
		}},
		Users:  map[string]apiv1.UserSpec{"alice": {Name: "alice", UID: &uid, Email: "alice@example.com"}, "bob": {Name: "bob"}},
		Groups: map[string]apiv1.GroupSpec{"staff": {Name: "staff", GID: &gid}},
		Shares: map[string]provisionedShare{"photos": {
			ShareSpec: apiv1.ShareSpec{Name: "photos", Path: "/photos"},
			Namespace: "photos",
			ExportPolicy: apiv1.ExportPolicySpec{
				Flavors: []string{"sys"},
				Clients: []apiv1.ClientRule{{CIDR: "10.0.0.0/8", Access: "read-write"}},
			},
			Root:     &provisionedRoot{ShareRoot: apiv1.ShareRoot{Mode: "0750"}, Owner: "alice", Group: "staff"},
			Settings: map[string]json.RawMessage{"snapshots.directory": json.RawMessage(`".snapshot"`)},
			Quota:    &apiv1.QuotaSpec{Hard: apiv1.Limit{Bytes: 1099511627776}},
		}},
		Grants: map[string][]provisionedGrant{"photos": {
			{principalName{User: "alice"}, apiv1.GrantSpec{Access: "read-write"}},
			{principalName{Group: "staff"}, apiv1.GrantSpec{Access: "read"}},
		}},
		Quotas: map[string][]provisionedQuota{"photos": {
			{principalName{User: "alice"}, apiv1.QuotaSpec{Hard: apiv1.Limit{Bytes: 10737418240, Files: 100000}}},
		}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("decodeProvisioning(example) =\n%+v\nwant\n%+v", got, want)
	}
	f, err := decodeProvisioning([]byte("source: s\nrevision: 1\n"), provisionSecrets)
	if err != nil || f.PruneSnapshots != entity.SnapshotsRefuse {
		t.Errorf("prune_snapshots left out = %v (%v), want %v", f.PruneSnapshots, err, entity.SnapshotsRefuse)
	}
}

// Two files differing only in comments, indentation, key order and the
// order of items and grants have one canonical form and hash; a changed
// value has another hash.
func TestProvisioningHashIsOfTheContent(t *testing.T) {
	relaid := `source: site-a
revision: 3
prune_snapshots: detach
prune: true
quotas: {photos: [{hard: {files: 100000, bytes: 10737418240}, user: alice}]}
grants:
    photos:
        -   access: read-write
            user: alice   # alice first, this time
        -   access: read
            group: staff
shares:
    photos:
        quota: {hard: {bytes: 1099511627776}}
        settings: {snapshots.directory: .snapshot}
        root: {mode: "0750", group: staff, owner: alice}
        export_policy: {clients: [{access: read-write, cidr: 10.0.0.0/8}], flavors: [sys]}
        namespace: photos
        path: /photos
groups: {staff: {gid: 100}}
users:
    bob: {}
    alice: {email: alice@example.com, uid: 1000}
namespaces:
    photos: {settings: {content.compression: zstd}, store: main}
stores:
    main: {credential: {file: /run/secrets/s3}, settings: {remote.endpoint: "https://s3.example"}}
nodes: {0b7f0b1c-0000-4000-8000-000000000001: {settings: {logging.level: debug}}}
settings: {identity.directory.bind_credential: {env: DFS_BIND}, identity.ntlm: false}
`
	canon := func(t *testing.T, file string) ([]byte, [sha256.Size]byte) {
		t.Helper()
		f, err := decodeProvisioning([]byte(file), provisionSecrets)
		if err != nil {
			t.Fatalf("decodeProvisioning = %v, want nil", err)
		}
		c, err := provisioningCanonical(f)
		if err != nil {
			t.Fatalf("provisioningCanonical = %v, want nil", err)
		}
		h, err := provisioningHash(f)
		if err != nil {
			t.Fatalf("provisioningHash = %v, want nil", err)
		}
		return c, h
	}
	c1, h1 := canon(t, provisionExample)
	c2, h2 := canon(t, relaid)
	if !bytes.Equal(c1, c2) || h1 != h2 {
		t.Errorf("re-laid file: canonical form %s, hash %x; want the example's %s, %x", c2, h2, c1, h1)
	}
	// A field added to what a file declares leaves the hash of a file that does
	// not name it, or the node refuses, at the revision it applied, a file
	// nobody edited.
	const applied = "1b5559e346f21889a125f63a39519f0d6a0203582430ca60fe20f966b50e7d2d"
	if got := hex.EncodeToString(h1[:]); got != applied {
		t.Errorf("the example's hash = %s, want %s, the one earlier builds recorded", got, applied)
	}
	_, h3 := canon(t, strings.Replace(provisionExample, "uid: 1000", "uid: 1001", 1))
	if h3 == h1 {
		t.Errorf("hash with users.alice.uid changed = %x, want other than %x", h3, h1)
	}
	// Declaring nothing and leaving the key out are one content.
	for _, tc := range []struct{ empty, absent string }{
		{"settings: {}\nusers: {}\ngrants: {p: []}\n", ""},
		{"shares: {p: {settings: {}}}\n", "shares: {p: {}}\n"},
	} {
		_, he := canon(t, "source: s\nrevision: 1\n"+tc.empty)
		_, ha := canon(t, "source: s\nrevision: 1\n"+tc.absent)
		if he != ha {
			t.Errorf("hash of %q = %x, want that of %q, %x", tc.empty, he, tc.absent, ha)
		}
	}
}

// The patch replacing builds, merged into the stored value as a store's
// patch merges it, gives the file's value: an object member the file
// dropped, at any depth, is removed, so a file applied twice finds the
// setting unchanged. A patch that sent the file's value as it is keeps the
// dropped members.
func TestReplacingPatchGivesTheFilesValue(t *testing.T) {
	for _, tc := range []struct{ old, want string }{
		{`{"kmip":{"endpoint":"a","server_ca":"x"}}`, `{"key_file":"/k"}`},
		{`{"kmip":{"endpoint":"a","server_ca":"x"}}`, `{"kmip":{"endpoint":"b"}}`},
		{`4194304`, `8388608`},
		{`{"a":1}`, `[1,2]`},
	} {
		patch, err := replacing([]byte(tc.old), []byte(tc.want))
		if err != nil {
			t.Fatalf("replacing(%s, %s): %v", tc.old, tc.want, err)
		}
		got, err := mergeValue(entity.Setting{Value: []byte(tc.old)}, patch)
		if err != nil {
			t.Fatalf("merge %s into %s: %v", patch, tc.old, err)
		}
		if !jsonEqual(got, []byte(tc.want)) {
			t.Errorf("%s patched by %s: got %s, want %s", tc.old, patch, got, tc.want)
		}
	}
}

// referenced reads an environment variable's value as set, and a file's
// with one trailing line ending dropped; it refuses an unset variable, a
// missing file and an empty value, naming no value.
func TestReferencedReadsTheValueItNames(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	t.Setenv("REFERENCED_SET", "v\n")
	t.Setenv("REFERENCED_EMPTY", "")
	for _, tc := range []struct {
		name string
		ref  secretReference
		want string // empty for a refusal
	}{
		{"an environment variable, kept as set", secretReference{Env: "REFERENCED_SET"}, "v\n"},
		{"a file, its line feed dropped", secretReference{File: write("lf", "s3cret\n")}, "s3cret"},
		{"a file, its carriage return and line feed dropped", secretReference{File: write("crlf", "s3cret\r\n")}, "s3cret"},
		{"a file, only one line ending dropped", secretReference{File: write("two", "s3cret\n\n")}, "s3cret\n"},
		{"an unset variable", secretReference{Env: "REFERENCED_UNSET"}, ""},
		{"an empty variable", secretReference{Env: "REFERENCED_EMPTY"}, ""},
		{"a missing file", secretReference{File: filepath.Join(dir, "none")}, ""},
		{"a file holding only a line ending", secretReference{File: write("blank", "\n")}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := referenced(tc.ref)
			if tc.want == "" {
				if err == nil {
					t.Fatalf("referenced(%+v) = %q, want a refusal", tc.ref, got)
				}
				return
			}
			if err != nil || string(got) != tc.want {
				t.Fatalf("referenced(%+v) = %q, %v; want %q", tc.ref, got, err, tc.want)
			}
		})
	}
}
