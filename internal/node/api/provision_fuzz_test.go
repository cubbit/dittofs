package api

import (
	"bytes"
	"cmp"
	"encoding/json"
	"reflect"
	"testing"
)

// FuzzProvisioningFile asserts, of any bytes, that decoding never panics
// and that a decoded file's canonical form is a file that decodes to the
// same file, with the same canonical form and hash: the canonical form
// loses nothing the decoder kept and adds nothing it did not.
func FuzzProvisioningFile(f *testing.F) {
	for _, seed := range []string{
		provisionExample,
		"",
		"source: s\nrevision: 1\n",
		"source: s\nrevision: 1\nsettings: {identity.ntlm: -0.0, a: 9007199254740992, b: 1.5, c: 2001-12-14, d: ~}\n",
		"source: s\nrevision: 1\nsettings: {a: 1.0e+15, b: -9007199254740992, c: 0x1F, d: 0o17, e: 1_000, f: 5e-324, g: 1.5e300}\n",
		"source: s\nrevision: 1\nstatus: {}\nsettings: !!set {a: .nan, \"\\0\": [[[[]]]]}\n",
		"source: s\nrevision: 1\nprune: true\nprune_snapshots: delete\ngroups: {staff: {}, wheel: {name: wheel, gid: 0}}\n",
		"source: s\nrevision: 1\nshares:\n  p: {namespace: n, root: {owner: u, group: g}}\nquotas:\n  p: [{user: a, group: b}]\n",
		"source: s\nrevision: 1\nusers:\n  alice: {name: alice, uid: 4294967295}\n",
		"source: s\nrevision: 1\ngrants:\n  p: [{group: g, access: read}, {user: g, access: read}]\n",
		"source: s\nrevision: 1\nquotas:\n  p: [{user: u, hard: {bytes: 1}}]\n",
		"source: s\nrevision: 1\nstores:\n  m: {credential: {env: X}, settings: {}}\n",
		"source: s\nrevision: 1\nnamespaces:\n  n: {store: m, settings: {k: [1, {x: y}]}}\n",
		"source: s\nrevision: 1\nshares:\n  p: {export_policy: {clients: []}, quota: {}}\n",
		"source: s\nrevision: 1\nnodes:\n  n: {settings: {identity.keytab: {file: /k}}}\n",
		"source: s\nrevision: 1\nshares:\n  p: {status: {}}\n",
	} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		file, err := decodeProvisioning(b, provisionSecrets)
		if err != nil {
			return
		}
		checkProvisioned(t, file)
		c, err := provisioningCanonical(file)
		if err != nil {
			t.Fatalf("provisioningCanonical of a decoded file = %v, want nil", err)
		}
		again, err := decodeProvisioning(c, provisionSecrets)
		if err != nil {
			t.Fatalf("decodeProvisioning(canonical form %s) = %v, want nil", c, err)
		}
		if !reflect.DeepEqual(again, file) {
			t.Fatalf("canonical form %s decodes to %+v, want %+v", c, again, file)
		}
		if c2, err := provisioningCanonical(again); err != nil || !bytes.Equal(c2, c) {
			t.Fatalf("canonical form of the canonical form's file = %s (%v), want %s", c2, err, c)
		}
	})
}

// checkProvisioned asserts what every decoded file holds, read from the
// file itself rather than from a second decode: a source and a revision,
// each named item named by its key, each grant and quota list naming one
// kind of principal per item in strictly rising order, no empty list, and
// every secret at every scope a reference naming exactly one of env or
// file.
func checkProvisioned(t *testing.T, f provisioningFile) {
	t.Helper()
	if f.Source == "" || f.Revision == 0 {
		t.Fatalf("source, revision = %q, %d, want both set", f.Source, f.Revision)
	}
	for kind, empty := range map[string]bool{
		"nodes": hasKey(f.Nodes, ""), "stores": hasKey(f.Stores, ""), "namespaces": hasKey(f.Namespaces, ""),
		"grants": hasKey(f.Grants, ""), "quotas": hasKey(f.Quotas, ""),
	} {
		if empty {
			t.Fatalf("%s holds an empty key, want it refused", kind)
		}
	}
	for k, u := range f.Users {
		if u.Name != k || k == "" {
			t.Fatalf("users[%q].name = %q, want its key", k, u.Name)
		}
	}
	for k, g := range f.Groups {
		if g.Name != k || k == "" {
			t.Fatalf("groups[%q].name = %q, want its key", k, g.Name)
		}
	}
	for k, s := range f.Shares {
		if s.Name != k || k == "" {
			t.Fatalf("shares[%q].name = %q, want its key", k, s.Name)
		}
	}
	sorted := func(kind, share string, ps []principalName) {
		if len(ps) == 0 {
			t.Fatalf("%s[%q] is an empty list, want it absent", kind, share)
		}
		for i, p := range ps {
			if (p.User == "") == (p.Group == "") {
				t.Fatalf("%s[%q][%d] = %+v, want exactly one of user or group", kind, share, i, p)
			}
			if i > 0 && cmp.Or(cmp.Compare(ps[i-1].Group, p.Group), cmp.Compare(ps[i-1].User, p.User)) >= 0 {
				t.Fatalf("%s[%q] = %+v, want strictly rising principals", kind, share, ps)
			}
		}
	}
	for k, l := range f.Grants {
		var ps []principalName
		for _, g := range l {
			ps = append(ps, g.principalName)
		}
		sorted("grants", k, ps)
	}
	for k, l := range f.Quotas {
		var ps []principalName
		for _, q := range l {
			ps = append(ps, q.principalName)
		}
		sorted("quotas", k, ps)
	}
	scopes := []map[string]json.RawMessage{f.Settings}
	for _, n := range f.Nodes {
		scopes = append(scopes, n.Settings)
	}
	for _, s := range f.Stores {
		scopes = append(scopes, s.Settings)
		if c := s.Credential; c != nil && (c.Env == "") == (c.File == "") {
			t.Fatalf("a store's credential = %+v, want exactly one of env or file", *c)
		}
	}
	for _, n := range f.Namespaces {
		scopes = append(scopes, n.Settings)
	}
	for _, s := range f.Shares {
		scopes = append(scopes, s.Settings)
	}
	for _, sc := range scopes {
		for k, v := range sc {
			if _, named := provisionSecrets.SecretKind(k); !named {
				continue
			}
			var ref map[string]string
			if err := json.Unmarshal(v, &ref); err != nil || len(ref) != 1 || (ref["env"] == "" && ref["file"] == "") {
				t.Fatalf("secret setting %s = %s, want a reference naming exactly one of env or file", k, v)
			}
		}
	}
}

func hasKey[T any](m map[string]T, k string) bool {
	_, ok := m[k]
	return ok
}
