package chain

import "time"

// Spec is one series this component exports, named without the deployment's
// prefix (RFC 5 §6, Appendix B.6).
type Spec struct {
	Name   string
	Help   string
	Type   string // "counter", "gauge" or "histogram"
	Labels []string
}

// Rule is one alert rule (RFC 25 §7): on a condition, or on a series
// filtered by labels.
type Rule struct {
	Condition string
	Series    string
	Match     map[string]string
	Class     string        // "page" or "ticket"
	After     time.Duration // how long it lasts before it alerts; 0 is at once
}

// The condition names RFC 25 §3.9 registers for material (RFC 5 Appendix
// B.4), each spelled as the decode failure reason of the same name.
const (
	CondMaterialUnavailable = "material_unavailable"
	CondMaterialUnknown     = "material_unknown"
	CondMaterialDestroyed   = "material_destroyed"
)

// Series is every series RFC 5 §6 and Appendix B.6 name, but
// transform_census_blocks, which the census exports. Each transform_ series
// carries the transform's registered name, so a custom transform gets them
// without writing any.
//
// transform_bytes_total carries side (in, out) beside direction, since the
// ratio RFC 5 §6 names, what a transform costs or saves, needs both sides of
// one direction.
func Series() []Spec {
	return []Spec{
		{"transform_chunks_total", "Chunks a transform encoded, by whether it applied.", "counter", []string{"transform", "applied"}},
		{"transform_bytes_total", "Bytes into and out of a transform, by direction and side.", "counter", []string{"transform", "direction", "side"}},
		{"transform_seconds", "Time per transform call, by direction.", "histogram", []string{"transform", "direction"}},
		{"transform_decode_failures_total", "Bodies a transform refused to decode, by error.", "counter", []string{"transform", "error"}},
		{"encryption_chunks_total", "Chunks encrypted.", "counter", nil},
		{"encryption_current_key_age_seconds", "How long the namespace's current data key has been current.", "gauge", []string{"namespace"}},
		{"encryption_keys_unavailable", "Namespace keys and master keys the provider cannot return now with a matching fingerprint or use.", "gauge", nil},
	}
}

// Conditions is the material conditions (RFC 25 §3.9): of namespace scope,
// and of store scope too for a master key the provider cannot use.
// material_destroyed is the engine's to raise, since only it sees the
// census and the journal; it is listed so its rule names it.
func Conditions() []string {
	return []string{CondMaterialUnavailable, CondMaterialUnknown, CondMaterialDestroyed}
}

// Rules is the alert rules of RFC 25 §3.9 and §7 for this component.
//
// decision: the malformed ticket is on the raw count, not net of the
// syncer's recovered re-gets as RFC 25 §7 asks: no series counts the re-gets
// that recovered, so there is nothing to subtract, and Rule has no
// subtraction. Add one when the syncer exports that count.
func Rules() []Rule {
	return []Rule{
		{Condition: CondMaterialUnavailable, Class: "page", After: 5 * time.Minute},
		{Condition: CondMaterialUnknown, Class: "page", After: 5 * time.Minute},
		{Condition: CondMaterialDestroyed, Class: "page"},
		{Series: "transform_decode_failures_total", Match: map[string]string{"error": ReasonMalformed.String()}, Class: "ticket"},
	}
}
