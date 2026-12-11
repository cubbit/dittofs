package chain_test

import (
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/transform/chain"
)

// Every rule names a series of Series(), filtered by labels it carries, or a
// name of Conditions(), with the class and delay RFC 25 §3.9 and §7 give it,
// restated here. A rule on a series or condition that does not exist, under
// a label the series lacks, or with another class or delay fails here.
func TestRules(t *testing.T) {
	series := make(map[string]chain.Spec)
	for _, s := range chain.Series() {
		series[s.Name] = s
	}
	conds := chain.Conditions()

	type want struct {
		class string
		after time.Duration
	}
	rfc := map[string]want{
		"material_unavailable": {"page", 5 * time.Minute},
		"material_unknown":     {"page", 5 * time.Minute},
		"material_destroyed":   {"page", 0},
		"transform_decode_failures_total{error=malformed}": {"ticket", 0},
	}
	got := make(map[string]want)
	for _, r := range chain.Rules() {
		key := r.Condition
		switch {
		case r.Condition != "" && r.Series != "":
			t.Errorf("rule %+v names both a condition and a series, want one", r)
		case r.Condition != "":
			if !slices.Contains(conds, r.Condition) {
				t.Errorf("rule on condition %q: Conditions() = %v lacks it", r.Condition, conds)
			}
		default:
			s, ok := series[r.Series]
			if !ok {
				t.Errorf("rule on series %q: Series() lacks it", r.Series)
			}
			var kv []string
			for _, l := range slices.Sorted(maps.Keys(r.Match)) {
				if !slices.Contains(s.Labels, l) {
					t.Errorf("rule on %s matches label %q, which the series lacks (labels %v)", r.Series, l, s.Labels)
				}
				kv = append(kv, l+"="+r.Match[l])
			}
			key = r.Series + "{" + strings.Join(kv, ",") + "}"
		}
		got[key] = want{r.Class, r.After}
	}
	if !maps.Equal(got, rfc) {
		t.Errorf("Rules() = %v, want %v", got, rfc)
	}
}

// Every series carries this component's prefix, transform_ or encryption_,
// and a type RFC 25 §2.3 knows (RFC 25 §2.1).
func TestSeriesNames(t *testing.T) {
	for _, s := range chain.Series() {
		if !strings.HasPrefix(s.Name, "transform_") && !strings.HasPrefix(s.Name, "encryption_") {
			t.Errorf("series %q lacks the transform_ or encryption_ prefix", s.Name)
		}
		if !slices.Contains([]string{"counter", "gauge", "histogram"}, s.Type) {
			t.Errorf("series %q has type %q, want counter, gauge or histogram", s.Name, s.Type)
		}
	}
}

// Each material condition is spelled as the decode failure reason of the
// same name, so an alert on one and a count of the other read alike.
func TestConditionsMatchReasons(t *testing.T) {
	for cond, reason := range map[string]chain.FailureReason{
		chain.CondMaterialUnavailable: chain.ReasonMaterialUnavailable,
		chain.CondMaterialUnknown:     chain.ReasonMaterialUnknown,
		chain.CondMaterialDestroyed:   chain.ReasonMaterialDestroyed,
	} {
		if cond != reason.String() {
			t.Errorf("condition %q, reason %q: want the same name", cond, reason)
		}
	}
}
