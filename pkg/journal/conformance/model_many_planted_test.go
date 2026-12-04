//go:build journal_conformance && journal_model && journal_plant_truncate

package conformance

import "testing"

// TestModelManySeedsFindsPlantedTruncate requires the many-seed run to find
// a build whose Truncate plants a known bug in its removal marker — the
// marker reaches one byte past the size the caller named, so the byte at the
// size stays held. The planted build breaks the package's other tests of
// this build by design, so only this test runs on it.
func TestModelManySeedsFindsPlantedTruncate(t *testing.T) { findsPlanted(t, "truncate") }
