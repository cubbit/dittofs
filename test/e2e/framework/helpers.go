//go:build e2e && unix

package framework

import "time"

// defaultPollInterval is the cadence WaitFor polls at while waiting for an
// observable condition.
const defaultPollInterval = 50 * time.Millisecond

// WaitFor polls cond until it returns true or timeout elapses. It returns true
// if the condition was observed, false on timeout. The condition is checked
// immediately and then every defaultPollInterval.
//
// Prefer this over a fixed time.Sleep whenever the test is waiting for an
// observable state change (a file appearing, content settling, a size
// stabilizing). It removes the timing flakiness of guessing a sleep duration:
// fast machines stop waiting early, slow machines get the full timeout budget.
func WaitFor(timeout time.Duration, cond func() bool) bool {
	deadline := time.Now().Add(timeout)
	for {
		if cond() {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(defaultPollInterval)
	}
}
