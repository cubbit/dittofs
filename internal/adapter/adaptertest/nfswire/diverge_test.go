package nfswire

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// divergencesFile is the NFS divergence list, from this package's
// directory: the file nfs-wire.sh diff checks every run against.
const divergencesFile = recordingDir + "/divergences.yaml"

// divergeFixtures is the fixtures' directory: diffs as pcap-diff.sh writes
// them, and entry lists.
const divergeFixtures = "testdata/diverge"

// fixture reads one fixture by name.
func fixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(divergeFixtures, name))
	if err != nil {
		t.Fatal(err)
	}

	return b
}

// loadDivergences reads the divergence list at path.
func loadDivergences(path string) ([]entry, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("nfswire: the divergence list: %w", err)
	}

	return parseDivergences(b)
}

// parseDivergences reads a divergence list, a YAML sequence of entries,
// strictly: an unknown key, an entry valid refuses, and a second entry for
// one script's field, each refuse the whole list. It lives with the tests,
// its only callers, since an adapter's package imports no YAML.
func parseDivergences(b []byte) ([]entry, error) {
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	var entries []entry
	if err := dec.Decode(&entries); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("nfswire: the divergence list: %w", err)
	}
	seen := map[[2]string]bool{}
	for i, e := range entries {
		if err := e.valid(); err != nil {
			return nil, fmt.Errorf("nfswire: the divergence list's entry %d (%s): %w", i, e, err)
		}
		k := [2]string{e.Script, e.Field}
		if seen[k] {
			return nil, fmt.Errorf("nfswire: the divergence list holds %s twice", e)
		}
		seen[k] = true
	}

	return entries, nil
}

// TestCheckExcusesEachSideByItsOwnValue runs check over diffs of the three
// entries' shapes: a diff wholly under an entry passes; a line no entry
// names, a sibling operation's line, a second compound status, a status
// on the entry's operation that is neither side's, values swapped, and a
// DittoFS line under a field whose DittoFS side is absent each fail,
// naming the line; a diff with an entry's difference gone fails, naming
// the entry; and an entry of another script excuses nothing.
func TestCheckExcusesEachSideByItsOwnValue(t *testing.T) {
	entries, err := loadDivergences(filepath.Join(divergeFixtures, "entries.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	const (
		seq = "nfs/nfs.ops.count/nfs.opcode=SEQUENCE (53)"
		loc = "nfs/nfs.ops.count/nfs.opcode=GETATTR (9)/nfs.attr_mask/nfs.attr=FS_Locations (24)"
		wcc = "nfs/nfs.wcc_attr.size"
	)
	for _, tc := range []struct {
		name, script, diff string
		unexcused          []string
		stale              []string
	}{
		{name: "an OK reply's fields and both statuses, excused", script: "courtesy-lease",
			diff: "sequence-excused.diff"},
		{name: "a line no entry names", script: "courtesy-lease", diff: "sequence-extra.diff",
			unexcused: []string{"+rpc/rpc.auth.flavor=AUTH_NULL (0)"}},
		{name: "a sibling operation's line", script: "courtesy-lease", diff: "sequence-sibling.diff",
			unexcused: []string{"-nfs/nfs.ops.count/nfs.opcode=LOCK (12)/nfs.lock_seqid"}},
		{name: "a second compound status", script: "courtesy-lease", diff: "sequence-second-status.diff",
			unexcused: []string{"+nfs/nfs.status=ERR_DELAY (10008)"}},
		{name: "a status on the operation that is neither side's", script: "courtesy-lease",
			diff:      "sequence-misordered.diff",
			unexcused: []string{"+" + seq + "/nfs.status=ERR_SEQ_MISORDERED (10063)"}},
		{name: "the values swapped", script: "courtesy-lease", diff: "sequence-swapped.diff",
			unexcused: []string{
				"-" + seq + "/nfs.status=ERR_BADSESSION (10052)", "+" + seq + "/nfs.status=OK (0)",
				"-nfs/nfs.status=ERR_BADSESSION (10052)", "+nfs/nfs.status=OK (0)",
			},
			stale: []string{"courtesy-lease " + seq}},
		{name: "identical skeletons", script: "courtesy-lease", diff: "identical.diff",
			stale: []string{"courtesy-lease " + seq}},
		{name: "another script's entry excuses nothing", script: "v41-session", diff: "sequence-excused.diff",
			unexcused: []string{
				"-" + seq + "/nfs.highest_slotid", "-" + seq + "/nfs.seqid", "-" + seq + "/nfs.status=OK (0)",
				"+" + seq + "/nfs.status=ERR_BADSESSION (10052)",
				"-nfs/nfs.status=OK (0)", "+nfs/nfs.status=ERR_BADSESSION (10052)",
			}},
		{name: "a location on the reference's side, excused", script: "referral", diff: "referral-held.diff"},
		{name: "the location gone", script: "referral", diff: "identical.diff",
			stale: []string{"referral " + loc}},
		{name: "a DittoFS line under the location", script: "referral", diff: "referral-plus.diff",
			unexcused: []string{"+" + loc + "/nfs.fs_root/nfs.pathname.component_count"}},
		{name: "a reply over UDP on the reference's side, excused", script: "udp-null", diff: "udp-null-held.diff"},
		{name: "the reply over UDP gone", script: "udp-null", diff: "identical.diff",
			stale: []string{"udp-null rpc/rpc.msgtyp=Reply (1)"}},
		{name: "a directory's before on the reference's side, excused", script: "v3-names", diff: "wcc-held.diff"},
		{name: "lines below an unlabelled field, on either side", script: "v3-names", diff: "wcc-below.diff",
			unexcused: []string{"-" + wcc + "/nfs.mtime", "+" + wcc + "/nfs.ctime"}},
		{name: "the directory's before gone", script: "v3-names", diff: "identical.diff",
			stale: []string{"v3-names " + wcc}},
		{name: "a flat NFSv3 status on DittoFS's side, excused", script: "v3-readdir", diff: "bad-cookie-held.diff"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			unexcused, stale := check(tc.script, fixture(t, tc.diff), entries)
			if !slices.Equal(unexcused, tc.unexcused) {
				t.Errorf("check(%s, %s) left unexcused %q, want %q", tc.script, tc.diff, unexcused, tc.unexcused)
			}
			var names []string
			for _, e := range stale {
				names = append(names, e.String())
			}
			if !slices.Equal(names, tc.stale) {
				t.Errorf("check(%s, %s) found the entries %q no longer differ, want %q", tc.script, tc.diff, names, tc.stale)
			}
		})
	}
}

// TestCheckWithNoEntryIsRed holds the list to its job: the diff the
// courtesy-lease entry excuses, checked against an empty list, leaves
// every changed line unexcused.
func TestCheckWithNoEntryIsRed(t *testing.T) {
	const want = 6 // sequence-excused.diff's changed lines
	if unexcused, _ := check("courtesy-lease", fixture(t, "sequence-excused.diff"), nil); len(unexcused) != want {
		t.Errorf("check with no entry left %d lines unexcused, %q, want %d", len(unexcused), unexcused, want)
	}
}

// TestParseDivergencesRefusesALooseList holds the load to the list's
// rules: each fixture is a list the load must refuse whole, and the error
// names why.
func TestParseDivergencesRefusesALooseList(t *testing.T) {
	for _, tc := range []struct{ file, want string }{
		{"no-rule.yaml", "cites no rule"},
		{"rule-not-rfc21.yaml", "is not an RFC 21 section"},
		{"unknown-key.yaml", "field excuses not found"},
		{"duplicate.yaml", "holds referral"},
		{"absent-on-nfs.yaml", "holds no labelled element"},
		{"both-present.yaml", "both sides are present"},
		{"side-not-label.yaml", `side "ERR_MOVED" is neither a label`},
	} {
		t.Run(tc.file, func(t *testing.T) {
			_, err := parseDivergences(fixture(t, tc.file))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("parseDivergences(%s) = %v, want an error holding %q", tc.file, err, tc.want)
			}
		})
	}
}

// TestDivergenceListHoldsSix reads the committed list: the six
// divergences of RFC 21 section 13, no UDP, no courtesy clients, no
// referrals, a READDIR cookie verifier refused, a READDIR count too small
// refused, and no directory before attributes, the last in the two scripts
// that change a directory, each on a registered script and citing the rule
// that makes DittoFS differ.
func TestDivergenceListHoldsSix(t *testing.T) {
	entries, err := loadDivergences(divergencesFile)
	if err != nil {
		t.Fatal(err)
	}
	const (
		badCookie = "nfs/nfs.status=ERR_BAD_COOKIE (10003)"
		tooSmall  = "nfs/nfs.status=ERR_TOOSMALL (10005)"
		before    = "nfs/nfs.wcc_attr.size"
	)
	want := map[string]string{ // entry, as script and field, to its rule
		"udp-null rpc/rpc.msgtyp=Reply (1)":                                                          "RFC 21 §2.2",
		"courtesy-lease nfs/nfs.ops.count/nfs.opcode=SEQUENCE (53)":                                  "RFC 21 §5.1",
		"referral nfs/nfs.ops.count/nfs.opcode=GETATTR (9)/nfs.attr_mask/nfs.attr=FS_Locations (24)": "RFC 21 §7.4",
		"v3-readdir " + badCookie:                                                                    "RFC 21 §7.2",
		"v3-readdir " + tooSmall:                                                                     "RFC 21 §7.2",
		"v3-readdir " + before:                                                                       "RFC 21 §9.2",
		"v3-names " + before:                                                                         "RFC 21 §9.2",
	}
	got := map[string]string{}
	divergences := map[[2]string]bool{} // a divergence is a field under one rule, in any script
	for _, e := range entries {
		got[e.String()] = e.Rule
		divergences[[2]string{e.Field, e.Rule}] = true
		if _, ok := scripts[e.Script]; !ok {
			t.Errorf("the entry %s names no registered script", e)
		}
	}
	const sixDivergences = 6
	if len(divergences) != sixDivergences || len(entries) != len(want) {
		t.Errorf("the list holds %d entries, %d divergences; want %d entries, %d divergences", len(entries), len(divergences), len(want), sixDivergences)
	}
	for e, rule := range want {
		if got[e] != rule {
			t.Errorf("the entry %s cites %q, want %q", e, got[e], rule)
		}
	}
}
