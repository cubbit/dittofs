//go:build !race

package node_test

// raceEnabled is false without the race detector: the large clone steps run.
const raceEnabled = false
