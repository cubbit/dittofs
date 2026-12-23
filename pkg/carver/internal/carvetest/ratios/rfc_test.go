package main

import (
	"os"
	"slices"
	"strings"
	"testing"
)

const rfc2 = "../../../../../docs/internals/rfcs/rfc-2-carver.md"

// RFC 2 §10.5 records the reference box by the meta.txt lines the checker
// compares, and they are the checker's own, so a new reference box changes
// the RFC and the checker together.
func TestReferenceBoxMatchesRFC(t *testing.T) {
	b, err := os.ReadFile(rfc2)
	if err != nil {
		t.Fatal(err)
	}
	_, sec, ok := strings.Cut(string(b), "\n### 10.5 ")
	if !ok {
		t.Fatalf("%s has no §10.5", rfc2)
	}
	sec, _, _ = strings.Cut(sec, "\n### ")

	var got []string
	for _, line := range strings.Split(sec, "\n") {
		if strings.HasPrefix(line, "cpu:") || strings.HasPrefix(line, "simd:") {
			got = append(got, line)
		}
	}
	if want := []string{"cpu: " + referenceCPU, "simd: " + referenceSIMD}; !slices.Equal(got, want) {
		t.Errorf("RFC 2 §10.5 records the reference box as %q, want the checker's %q", got, want)
	}
}
