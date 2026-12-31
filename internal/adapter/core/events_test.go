package core

import "testing"

// Every event has a series of its own and gives that series' labels, so an
// event added without its row fails here and not as the server starts.
func TestEveryEventHasItsSeries(t *testing.T) {
	seen := map[string]Event{}
	for e := range events {
		s := eventSeries[e]
		spec := specs[s.vec]
		if len(s.labels) != len(spec.Labels) {
			t.Errorf("event %d gives %s the labels %q, want one for each of %q", e, spec.Name, s.labels, spec.Labels)
		}
		key := spec.Name
		for _, l := range s.labels {
			key += "," + l
		}
		if other, ok := seen[key]; ok {
			t.Errorf("events %d and %d both count under %s", other, e, key)
		}
		seen[key] = e
	}
}
