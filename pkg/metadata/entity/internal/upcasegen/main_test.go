package main

import (
	"bytes"
	"os"
	"testing"
	"unicode"
)

// The table is Unicode simple uppercase over the BMP, and never folds a unit
// Windows keeps apart: a pair it merged would lose a file on every copy from
// a Windows volume. It compares no Unicode version's output with the frozen
// table, which a newer Go may not reproduce and need not.
func TestPairs(t *testing.T) {
	ps := pairs()
	if len(ps) == 0 {
		t.Fatal("no mappings")
	}
	for _, p := range ps {
		if unicode.ToUpper(p[0]) != p[1] || p[0] == p[1] {
			t.Errorf("%U -> %U is not Unicode's simple uppercase", p[0], p[1])
		}
		if excluded(p[0]) || p[0] >= 0xD800 && p[0] <= 0xDFFF || p[0] > 0xFFFF || p[1] > 0xFFFF {
			t.Errorf("%U -> %U should be left out", p[0], p[1])
		}
	}
	for _, rg := range keptApart {
		if !excluded(rg[0]) {
			t.Errorf("%U is kept apart but not excluded", rg[0])
		}
	}
}

// Only the frozen Unicode version writes the table, and under it the
// generator writes the checked-in file byte for byte, so neither the header
// nor a mapping changes unseen.
func TestSourceIsTheFrozenTable(t *testing.T) {
	for _, v := range []string{"14.0.0", "17.0.0"} {
		if _, err := source(v); err == nil {
			t.Errorf("source(%q) wrote a table, want a refusal: the table is frozen at Unicode %s", v, frozenVersion)
		}
	}
	if unicode.Version != frozenVersion {
		t.Skipf("this toolchain has Unicode %s; set GOTOOLCHAIN=go1.26.12 to compare the table with Unicode %s's", unicode.Version, frozenVersion)
	}
	got, err := source(unicode.Version)
	if err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile("../../upcase_table.go")
	if err != nil {
		t.Fatal(err)
	}
	gotLines, wantLines := bytes.Split(got, []byte("\n")), bytes.Split(want, []byte("\n"))
	for i := range min(len(gotLines), len(wantLines)) {
		if !bytes.Equal(gotLines[i], wantLines[i]) {
			t.Fatalf("upcase_table.go line %d is %q, the generator writes %q", i+1, wantLines[i], gotLines[i])
		}
	}
	if len(gotLines) != len(wantLines) {
		t.Errorf("upcase_table.go has %d lines, the generator writes %d", len(wantLines), len(gotLines))
	}
}
