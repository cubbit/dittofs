package api

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"gopkg.in/yaml.v3"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/node/apiv1"
)

// provisioningFile is a provisioning file as decoded: its source, revision
// and prune choices, and the records it declares, each kind a map keyed by
// the record's declaring name. An item's fields are the spec its kind's
// create or PUT takes, so the file and the API accept one shape, save that
// an item names another by that other item's declaring name, never by an
// ID: a namespace its store, a share its namespace, a share's root its
// owner and group, a grant or a quota its principal. Each such field
// shadows the API's ID field of the same JSON name, which stays empty until
// the apply resolves the name. Settings sit under the scope they are
// written at, by their whole key; a key the settings table names a secret
// holds a secretReference. Encoded as JSON, it is the file's canonical form.
//
// decision: the file declares only the kinds below, the ones the
// provisioning file's specification lists; a netgroup, an export policy
// resource or a group membership is refused as an unknown key. A share's
// export policy is stated in its item, as its create states it. Withdraw
// this when the specification's list gains a kind.
//
// decision: a setting is written by its whole key ("identity.ntlm"), not
// nested by its key's parts, because a setting's value may itself be an
// object and only the settings table knows where its key ends. So the
// decoder judges no setting key: a misspelled one, or a section written as
// one key, is refused by the settings table when the apply judges it, and
// a secret is checked to be a reference only under a key the table names.
// Withdraw this if a file must be refused before the table is at hand.
//
// decision: grants and quotas are a list under their share's name, each
// item naming its principal with exactly one of user or group, rather than
// a map keyed by kind and name; the decoder refuses a principal listed
// twice and sorts each list by principal, so the list carries what the key
// would. Withdraw it if the list's order ever needs to mean something.
type provisioningFile struct {
	Source         string                          `json:"source"`
	Revision       uint64                          `json:"revision"`
	Prune          bool                            `json:"prune"`
	PruneSnapshots entity.SnapshotDisposition      `json:"prune_snapshots"`
	Settings       map[string]json.RawMessage      `json:"settings"`
	Nodes          map[string]provisionedNode      `json:"nodes"`
	Stores         map[string]provisionedStore     `json:"stores"`
	Namespaces     map[string]provisionedNamespace `json:"namespaces"`
	Users          map[string]apiv1.UserSpec       `json:"users"`
	Groups         map[string]apiv1.GroupSpec      `json:"groups"`
	Shares         map[string]provisionedShare     `json:"shares"`
	Grants         map[string][]provisionedGrant   `json:"grants"`
	Quotas         map[string][]provisionedQuota   `json:"quotas"`
}

// provisionedNode is a node-scoped item: the settings at the scope of the
// node its key names.
type provisionedNode struct {
	Settings map[string]json.RawMessage `json:"settings"`
}

// provisionedStore is a remote store: its settings and its credential's
// reference, which the apply seals as the store's create seals a value.
type provisionedStore struct {
	Settings   map[string]json.RawMessage `json:"settings"`
	Credential *secretReference           `json:"credential"`
}

// provisionedNamespace is a namespace, its store the store's declaring
// name.
type provisionedNamespace struct {
	apiv1.NamespaceSpec
	Store string `json:"store"`
}

// provisionedShare is a share: its create's body, its namespace the
// namespace's declaring name, the settings at its scope, and its own quota,
// the one that names no principal.
type provisionedShare struct {
	apiv1.ShareSpec
	Namespace    string                     `json:"namespace"`
	ExportPolicy apiv1.ExportPolicySpec     `json:"export_policy"`
	Root         *provisionedRoot           `json:"root"`
	Settings     map[string]json.RawMessage `json:"settings"`
	Quota        *apiv1.QuotaSpec           `json:"quota"`
}

// provisionedRoot is a new share's root directory, its owner a user's
// declaring name and its group a group's.
type provisionedRoot struct {
	apiv1.ShareRoot
	Owner string `json:"owner,omitempty"`
	Group string `json:"group,omitempty"`
}

// principalName names a user or a group, by exactly one of its two fields,
// since a user and a group may share a name.
type principalName struct {
	User  string `json:"user,omitempty"`
	Group string `json:"group,omitempty"`
}

// provisionedGrant is one principal's grant on the share its list sits
// under.
type provisionedGrant struct {
	principalName
	apiv1.GrantSpec
}

// provisionedQuota is one principal's quota on the share its list sits
// under.
type provisionedQuota struct {
	principalName
	apiv1.QuotaSpec
}

// secretReference names a secret's value without holding it: an
// environment variable or a file on the host, exactly one of them.
type secretReference struct {
	Env  string `json:"env,omitempty"`
	File string `json:"file,omitempty"`
}

// secretKinds is what the decoder asks of the settings table: whether a
// key names a secret, which a file states only by reference.
type secretKinds interface {
	SecretKind(key string) (entity.SecretKind, bool)
}

// byReference is how a refusal of a secret stated by value reads; it never
// quotes the value.
const byReference = "a secret is named by reference, env or file, never stated by value"

// decodeProvisioning reads a provisioning file strictly: one YAML document
// of the provisioningFile shape, a key repeated in one mapping, an unknown
// key, a value of the wrong type, an integer out of range, an alias or a
// tag other than YAML's plain ones refused, each as a *fieldError naming
// the key. It refuses a file with no source or revision, an item with no
// name or one other than its key, a grant or a quota that does not name
// exactly one of user or group, a principal repeated under one share, a
// secret stated by value, and a status, which the system writes and a file
// never declares. An empty map or list is decoded as an absent one, and
// grants and quotas come back in principal order, so the result depends on
// neither. Of several faults, the one refused is the first in key order.
func decodeProvisioning(b []byte, secrets secretKinds) (provisioningFile, error) {
	var f provisioningFile
	tree, err := parseYAML(b)
	if err != nil {
		return f, err
	}
	j, err := json.Marshal(tree)
	if err != nil {
		return f, &fieldError{detail: err.Error()}
	}
	if err := decode(j, &f); err != nil {
		var fe *fieldError
		if errors.As(err, &fe) {
			switch {
			case fe.detail == "unknown field" && (fe.field == "status" || strings.HasSuffix(fe.field, ".status")):
				fe.detail = "a system field, which the control plane writes and a file never declares"
			case strings.HasPrefix(fe.field, "stores.") && strings.Contains(fe.field+".", ".credential."):
				fe.field, _, _ = strings.Cut(fe.field+".", ".credential.")
				fe.field, fe.detail = fe.field+".credential", byReference
			case fe.field == "":
				// j is valid JSON, so a refusal naming no field is a
				// type's own decoder's, and the disposition is the one
				// type in the file that decodes itself.
				fe.field, fe.detail = "prune_snapshots", "want refuse, delete or detach"
			}
		}
		return f, err
	}
	if f.Source == "" {
		return f, &fieldError{field: "source", detail: "missing: a file names its source"}
	}
	if f.Revision == 0 {
		return f, &fieldError{field: "revision", detail: "missing: a file states its revision, a positive integer"}
	}
	for _, err := range []error{
		keyed("nodes", f.Nodes),
		keyed("stores", f.Stores),
		keyed("namespaces", f.Namespaces),
		namedAsKeyed("users", f.Users, func(u *apiv1.UserSpec) *string { return &u.Name }),
		namedAsKeyed("groups", f.Groups, func(g *apiv1.GroupSpec) *string { return &g.Name }),
		namedAsKeyed("shares", f.Shares, func(s *provisionedShare) *string { return &s.Name }),
		keyed("grants", f.Grants),
		keyed("quotas", f.Quotas),
		principals("grants", f.Grants, func(g provisionedGrant) principalName { return g.principalName }),
		principals("quotas", f.Quotas, func(q provisionedQuota) principalName { return q.principalName }),
		checkSecrets(f, secrets),
	} {
		if err != nil {
			return f, err
		}
	}
	emptyAbsent(&f)
	return f, nil
}

// keyed refuses an empty key among items, since an item is found by the
// name its key declares, and a reference left out would name it.
func keyed[T any](kind string, items map[string]T) error {
	if _, ok := items[""]; ok {
		return &fieldError{field: kind, detail: "an item's name is empty"}
	}
	return nil
}

// namedAsKeyed gives each item of items the name its key declares, refusing
// an empty key and an item that states another name.
func namedAsKeyed[T any](kind string, items map[string]T, name func(*T) *string) error {
	if err := keyed(kind, items); err != nil {
		return err
	}
	for _, k := range slices.Sorted(maps.Keys(items)) {
		v := items[k]
		n := name(&v)
		if *n != "" && *n != k {
			return &fieldError{field: kind + "." + k + ".name", detail: "is " + strconv.Quote(*n) + ", but the item's key names it " + strconv.Quote(k)}
		}
		*n = k
		items[k] = v
	}
	return nil
}

// principals refuses, in the lists of items keyed by share name, an item
// that names no principal or both kinds, and a principal named twice under
// one share; it sorts each list by principal, users before groups.
func principals[T any](kind string, lists map[string][]T, of func(T) principalName) error {
	for _, share := range slices.Sorted(maps.Keys(lists)) {
		items, at := lists[share], kind+"."+share
		for i, it := range items {
			p := of(it)
			if (p.User == "") == (p.Group == "") {
				return &fieldError{field: at + "[" + strconv.Itoa(i) + "]", detail: "names its principal with exactly one of user or group"}
			}
		}
		slices.SortFunc(items, func(a, b T) int {
			pa, pb := of(a), of(b)
			return cmp.Or(cmp.Compare(pa.Group, pb.Group), cmp.Compare(pa.User, pb.User))
		})
		for i := 1; i < len(items); i++ {
			if p := of(items[i]); p == of(items[i-1]) {
				return &fieldError{field: at, detail: "repeated principal " + principalText(p)}
			}
		}
	}
	return nil
}

// principalText is p as a refusal names it.
func principalText(p principalName) string {
	if p.User != "" {
		return "user " + strconv.Quote(p.User)
	}
	return "group " + strconv.Quote(p.Group)
}

// checkSecrets refuses a secret stated by value: a store's credential, and
// a setting at any scope whose key secrets names, must each be a
// secretReference naming exactly one of env or file.
func checkSecrets(f provisioningFile, secrets secretKinds) error {
	type scope struct {
		at       string
		settings map[string]json.RawMessage
	}
	scopes := []scope{{"settings", f.Settings}}
	for _, k := range slices.Sorted(maps.Keys(f.Nodes)) {
		scopes = append(scopes, scope{"nodes." + k + ".settings", f.Nodes[k].Settings})
	}
	for _, k := range slices.Sorted(maps.Keys(f.Stores)) {
		if c := f.Stores[k].Credential; c != nil && (c.Env == "") == (c.File == "") {
			return &fieldError{field: "stores." + k + ".credential", detail: byReference}
		}
		scopes = append(scopes, scope{"stores." + k + ".settings", f.Stores[k].Settings})
	}
	for _, k := range slices.Sorted(maps.Keys(f.Namespaces)) {
		scopes = append(scopes, scope{"namespaces." + k + ".settings", f.Namespaces[k].Settings})
	}
	for _, k := range slices.Sorted(maps.Keys(f.Shares)) {
		scopes = append(scopes, scope{"shares." + k + ".settings", f.Shares[k].Settings})
	}
	for _, sc := range scopes {
		for _, k := range slices.Sorted(maps.Keys(sc.settings)) {
			if _, named := secrets.SecretKind(k); !named {
				continue
			}
			var ref secretReference
			if err := decode(sc.settings[k], &ref); err != nil || (ref.Env == "") == (ref.File == "") {
				return &fieldError{field: sc.at + "." + k, detail: byReference}
			}
		}
	}
	return nil
}

// emptyAbsent makes every empty map and list of f that only lists items or
// settings absent, so declaring none and leaving the key out are one
// content. A share's export policy keeps its client list as stated, since
// there an empty list and an absent one mean different things.
func emptyAbsent(f *provisioningFile) {
	for k, v := range f.Nodes {
		v.Settings = nilIfEmpty(v.Settings)
		f.Nodes[k] = v
	}
	for k, v := range f.Stores {
		v.Settings = nilIfEmpty(v.Settings)
		f.Stores[k] = v
	}
	for k, v := range f.Namespaces {
		v.Settings = nilIfEmpty(v.Settings)
		f.Namespaces[k] = v
	}
	for k, v := range f.Shares {
		v.Settings = nilIfEmpty(v.Settings)
		f.Shares[k] = v
	}
	maps.DeleteFunc(f.Grants, func(_ string, l []provisionedGrant) bool { return len(l) == 0 })
	maps.DeleteFunc(f.Quotas, func(_ string, l []provisionedQuota) bool { return len(l) == 0 })
	f.Settings, f.Nodes, f.Stores = nilIfEmpty(f.Settings), nilIfEmpty(f.Nodes), nilIfEmpty(f.Stores)
	f.Namespaces, f.Users, f.Groups = nilIfEmpty(f.Namespaces), nilIfEmpty(f.Users), nilIfEmpty(f.Groups)
	f.Shares, f.Grants, f.Quotas = nilIfEmpty(f.Shares), nilIfEmpty(f.Grants), nilIfEmpty(f.Quotas)
}

// nilIfEmpty is m, or nil when m holds nothing.
func nilIfEmpty[M ~map[K]V, K comparable, V any](m M) M {
	if len(m) == 0 {
		return nil
	}
	return m
}

// provisioningCanonical is f's canonical form: f as JSON, its fields in
// declaration order and every map by key, so two files that differ only in
// comments, layout, key order or the order of their grants and quotas have
// one canonical form. It is itself a file decodeProvisioning reads, to f.
func provisioningCanonical(f provisioningFile) ([]byte, error) {
	return json.Marshal(f)
}

// provisioningHash is the SHA-256 of f's canonical form, the content hash a
// managed record carries.
//
// decision: the hash is of the decoded file's canonical form, not of its
// bytes, so a comment or a re-indent at one revision is not a new content
// and is not refused as one. Withdraw it if operators expect a whitespace
// edit at the same revision to be refused.
func provisioningHash(f provisioningFile) ([sha256.Size]byte, error) {
	c, err := provisioningCanonical(f)
	if err != nil {
		return [sha256.Size]byte{}, err
	}
	return sha256.Sum256(c), nil
}

// maxExactInteger is the largest integer a float64 holds exactly, past which
// two integers the file states differently could decode to one value.
const maxExactInteger = 1 << 53

// parseYAML reads b, one YAML document whose top is a mapping, into a tree
// of map[string]any, []any and scalars that encoding/json writes as the
// same values; an empty b is the empty mapping.
func parseYAML(b []byte) (map[string]any, error) {
	dec := yaml.NewDecoder(bytes.NewReader(b))
	var doc yaml.Node
	switch err := dec.Decode(&doc); {
	case errors.Is(err, io.EOF):
		return map[string]any{}, nil
	case err != nil:
		return nil, &fieldError{detail: err.Error()}
	}
	var more yaml.Node
	if err := dec.Decode(&more); !errors.Is(err, io.EOF) {
		return nil, &fieldError{detail: "a file is one YAML document"}
	}
	if len(doc.Content) != 1 || doc.Content[0].Kind != yaml.MappingNode {
		return nil, &fieldError{detail: "a file is a mapping of keys"}
	}
	v, err := yamlValue(doc.Content[0], nil)
	if err != nil {
		return nil, err
	}
	return v.(map[string]any), nil
}

// yamlValue is n as a tree value at the field path. A string holding a
// character YAML does not print is refused, so the canonical form, read
// back, gives the same string; how deep the tree nests is decode's to
// bound. No refusal quotes a scalar, which may be a secret stated by value.
func yamlValue(n *yaml.Node, path []string) (any, error) {
	refuse := func(detail string) error { return &fieldError{field: strings.Join(path, "."), detail: detail} }
	switch {
	case n.Kind == yaml.MappingNode && n.ShortTag() != "!!map", n.Kind == yaml.SequenceNode && n.ShortTag() != "!!seq":
		return nil, refuse("a value is a plain mapping or sequence, not " + n.ShortTag())
	}
	switch n.Kind {
	case yaml.MappingNode:
		m := make(map[string]any, len(n.Content)/2)
		for i := 0; i+1 < len(n.Content); i += 2 {
			kn := n.Content[i]
			if kn.Kind != yaml.ScalarNode || kn.ShortTag() != "!!str" {
				return nil, refuse("a key is a string")
			}
			at := append(slices.Clip(path), kn.Value)
			if !printable(kn.Value) {
				return nil, &fieldError{field: strings.Join(at, "."), detail: "a key holds a character YAML does not print"}
			}
			if _, ok := m[kn.Value]; ok {
				return nil, &fieldError{field: strings.Join(at, "."), detail: "repeated key"}
			}
			v, err := yamlValue(n.Content[i+1], at)
			if err != nil {
				return nil, err
			}
			m[kn.Value] = v
		}
		return m, nil
	case yaml.SequenceNode:
		s := make([]any, 0, len(n.Content))
		for i, e := range n.Content {
			v, err := yamlValue(e, append(slices.Clip(path), strconv.Itoa(i)))
			if err != nil {
				return nil, err
			}
			s = append(s, v)
		}
		return s, nil
	case yaml.ScalarNode:
		switch n.ShortTag() {
		case "!!str", "!!timestamp":
			if !printable(n.Value) {
				return nil, refuse("holds a character YAML does not print")
			}
			return n.Value, nil
		case "!!int", "!!float", "!!bool", "!!null":
			var v any
			if err := n.Decode(&v); err != nil {
				return nil, refuse("not a valid " + n.ShortTag())
			}
			if f, ok := v.(float64); ok {
				if math.IsNaN(f) || math.IsInf(f, 0) {
					return nil, refuse("a number is finite")
				}
				if f == math.Trunc(f) && math.Abs(f) > maxExactInteger {
					return nil, refuse("an integer out of range: two such numbers could read as one")
				}
				if f == 0 {
					return float64(0), nil // -0 is 0
				}
			}
			return v, nil
		}
		return nil, refuse("a value is a string, a number, a boolean or null, not " + n.ShortTag())
	}
	return nil, refuse("an alias is not read: state the value")
}

// printable reports whether s is valid UTF-8 whose every character is
// printable, a tab, a line feed or a carriage return.
func printable(s string) bool {
	if !utf8.ValidString(s) {
		return false
	}
	for _, r := range s {
		if !unicode.IsPrint(r) && r != '\t' && r != '\n' && r != '\r' {
			return false
		}
	}
	return true
}
