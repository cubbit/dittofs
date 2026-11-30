package model

import (
	"math"
	"testing"
)

// CrashStep packs a crash that the run's own decoding reads back unchanged,
// and the step it builds is one the run accepts.
func TestCrashStepRoundTrips(t *testing.T) {
	for _, k := range []CrashKind{CrashLost, CrashTorn, CrashReordered} {
		for _, arg := range []uint64{0, 1, 64, 1 << 32, math.MaxInt64} {
			s := CrashStep(k, arg)
			if s.Op != OpCrash {
				t.Errorf("CrashStep(%v, %d): op %v, want %v", k, arg, s.Op, OpCrash)
			}
			if why := s.valid(); why != "" {
				t.Errorf("CrashStep(%v, %d) is not valid: %s", k, arg, why)
			}
			if gk, ga := s.crash(); gk != k || ga != arg {
				t.Errorf("CrashStep(%v, %d) decodes to (%v, %d)", k, arg, gk, ga)
			}
		}
	}
}
