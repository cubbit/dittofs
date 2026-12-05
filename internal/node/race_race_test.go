//go:build race

package node_test

// raceEnabled is true under the race detector, where the large clone steps,
// which write GiBs, are skipped: they never share unit's raced timeout.
const raceEnabled = true
