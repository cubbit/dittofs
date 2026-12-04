//go:build journal_conformance && journal_model && journal_plant_release

package conformance

import "testing"

// TestModelManySeedsFindsPlantedRelease requires the many-seed run, now that
// its alphabet offloads and releases, to find a build whose Release plants a
// known bug in its index cut — the cut stops at the first half of each
// released extent, so the rest stays held and reads back. The planted build
// breaks the package's other tests of this build by design, so only this
// test runs on it.
func TestModelManySeedsFindsPlantedRelease(t *testing.T) { findsPlanted(t, "release") }
