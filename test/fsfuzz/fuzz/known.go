//go:build linux

package fuzz

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// Known is the list of accepted divergences (DESIGN.md §12.2): one entry per
// signature and mount-option scope, each with its reason and either the
// issue that tracks it or, for a difference DittoFS makes by design, the
// rule it follows. An entry excuses that signature under its options only.
type Known struct {
	Entries []KnownEntry `yaml:"divergences"`
}

// KnownEntry is one accepted divergence.
type KnownEntry struct {
	Signature string `yaml:"signature"`
	Reason    string `yaml:"reason"`
	Issue     string `yaml:"issue,omitempty"` // the issue's number, with or without its hash, or its URL
	Spec      string `yaml:"spec,omitempty"`  // the rule a by-design difference follows, "RFC 22 §12.2"
	// Where narrows the entry to a mount-option set, as RFC 29 scopes a known
	// entry by its cell. Empty matches every set; every listed option and
	// value must match, or the entry does not excuse the signature.
	Where map[string]string `yaml:"where,omitempty"`
}

// issueRef is what an issue field holds: a number or a URL.
var issueRef = regexp.MustCompile(`^(#?[0-9]+|https?://\S+)$`)

// LoadKnown reads the known-divergence file; a missing file is an empty list.
func LoadKnown(path string, proto ...string) (*Known, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return &Known{}, nil
	}
	if err != nil {
		return nil, err
	}
	var k Known
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	if err := dec.Decode(&k); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	seen := map[string]bool{}
	for i, e := range k.Entries {
		switch {
		case e.Signature == "" || e.Reason == "":
			return nil, fmt.Errorf("%s: entry %d: every entry needs a signature and a reason", path, i+1)
		case e.Issue == "" && e.Spec == "":
			return nil, fmt.Errorf("%s: %s: needs an issue, or a spec citing the rule DittoFS follows by design", path, e.Signature)
		case e.Issue != "" && !issueRef.MatchString(e.Issue):
			return nil, fmt.Errorf("%s: %s: issue %q is neither a number nor a URL", path, e.Signature, e.Issue)
		case seen[entryKey(e)]:
			return nil, fmt.Errorf("%s: %s: listed twice", path, e.Signature)
		}
		seen[entryKey(e)] = true
	}
	if len(proto) > 0 {
		pr, err := ProtocolFor(proto[0])
		if err != nil {
			return nil, err
		}
		for i, e := range k.Entries {
			if e.Where != nil && len(e.Where) == 0 {
				return nil, fmt.Errorf("%s: entry %d: where is empty; omit it to match every set", path, i+1)
			}
			if e.Signature == "mount:refused" && len(e.Where) == 0 {
				return nil, fmt.Errorf("%s: entry %d: mount:refused needs a where naming the refused options", path, i+1)
			}
			for key, val := range e.Where {
				if val == "" || !pr.HasMountValue(key, val) {
					return nil, fmt.Errorf("%s: entry %d: where %s=%q is not a %s mount value", path, i+1, key, val, proto[0])
				}
			}
		}
	}
	return &k, nil
}

// entryKey identifies an entry: a signature may be accepted under one mount
// option set and be a finding under another.
func entryKey(e KnownEntry) string {
	if len(e.Where) == 0 {
		return e.Signature
	}
	keys := make([]string, 0, len(e.Where))
	for k := range e.Where {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	b.WriteString(e.Signature)
	for _, k := range keys {
		b.WriteString("\x00" + k + "=" + e.Where[k])
	}
	return b.String()
}

// Match reports whether sig is accepted under the effective option set.
func (k *Known) Match(sig string, effective map[string]string) bool {
	return k.ReasonFor(sig, effective) != ""
}

// ReasonFor returns the reason sig is accepted under effective, or "".
func (k *Known) ReasonFor(sig string, effective map[string]string) string {
	for _, e := range k.Entries {
		if e.Signature != sig {
			continue
		}
		if whereMatches(e.Where, effective) {
			return e.Reason
		}
	}
	return ""
}

func whereMatches(where, effective map[string]string) bool {
	for k, v := range where {
		if effective[k] != v {
			return false
		}
	}
	return true
}
