package chain_test

import (
	"errors"
	"testing"

	"github.com/cubbit/dittofs/pkg/transform"
	"github.com/cubbit/dittofs/pkg/transform/chain"
)

// StageOf answers each registered transform's stage by its name, and false
// for a name not registered and for a transform whose default build fails.
func TestStageOf(t *testing.T) {
	r := chain.NewRegistry()
	r.Register(idA, "a", pad{id: idA, stage: transform.StageCompress}.factory())
	r.Register(idB, "b", pad{id: idB, stage: transform.StageEncrypt}.factory())
	r.Register(idC, "c", failing(errors.New("cannot start")))
	for _, tc := range []struct {
		name  string
		stage transform.Stage
		ok    bool
	}{
		{"a", transform.StageCompress, true},
		{"b", transform.StageEncrypt, true},
		{"c", 0, false},
		{"missing", 0, false},
	} {
		if stage, ok := r.StageOf(tc.name); stage != tc.stage || ok != tc.ok {
			t.Errorf("StageOf(%q) = %v, %v; want %v, %v", tc.name, stage, ok, tc.stage, tc.ok)
		}
	}
}
