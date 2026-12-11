package api

import (
	"fmt"
	"testing"
)

// A change whose changed paths alone pass maxKept, with each field's values
// already cut, is cut whole, to {"": "cut"}.
func TestChangeOfTooManyPathsIsCutWhole(t *testing.T) {
	// pathBytes is each changed field's name, so that twice maxKept / pathBytes
	// fields pass maxKept by their names alone.
	const pathBytes = 64
	n := 2 * maxKept / pathBytes
	added := make(map[string]int, n)
	for i := range n {
		added[fmt.Sprintf("%0*d", pathBytes, i)] = i
	}
	got, err := change(nil, added, "", nil, false)
	if err != nil {
		t.Fatalf("change of %d added fields: %v", n, err)
	}
	if want := `{"":"cut"}`; string(got) != want {
		t.Errorf("change of %d added fields of %d-byte names: %.200s (%d bytes), want %s", n, pathBytes, got, len(got), want)
	}
}
