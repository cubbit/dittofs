//go:build journal_plant_release

package datapath

// plantReleaseBug plants a known bug in Release's index cut, so a test can
// show the model's many-seed run finds one: the cut stops at the first half
// of each released extent, so the second half stays held and reads back.
const plantReleaseBug = true
