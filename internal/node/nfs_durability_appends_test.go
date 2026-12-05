//go:build !race

package node_test

// appends is how many FILE_SYNC appends "§9.1 stability" makes with the
// store stalled.
const appends = 10_000
