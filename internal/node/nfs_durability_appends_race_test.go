//go:build race

package node_test

// appends is how many FILE_SYNC appends "§9.1 stability" makes with the
// store stalled: a tenth of the plain run's under the race detector, which
// slows each append about tenfold.
const appends = 1_000
