//go:build !journal_plant_release

package datapath

// plantReleaseBug, when set, plants a known bug in Release's index cut, so a
// test can show the model's many-seed run finds one. Only a build with the
// journal_plant_release tag sets it; everywhere else it is false and the
// branch it guards compiles away.
const plantReleaseBug = false
