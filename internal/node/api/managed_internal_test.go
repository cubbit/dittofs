package api

import (
	"slices"
	"testing"
)

// Every row writing a kind a provisioning file declares reads its record's
// mark, so a row added without one cannot write over what a file declares.
func TestDeclaredWritesReadTheirMark(t *testing.T) {
	for _, rt := range routes {
		if rt.serve.form == formWrite && slices.Contains(declaredKinds, rt.kind) && !rt.serve.managed {
			t.Errorf("row %s writes a %v, which a provisioning file declares, and reads no provisioning mark", rt.op(), rt.kind)
		}
	}
}
