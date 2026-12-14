package node

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/node/api"
	"github.com/cubbit/dittofs/pkg/health"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metrics"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

// An apply that reports a create-only field it left raises
// provisioning_refused naming the item and the field, and still becomes the
// last applied; an error that is no refusal, the store's own, counts
// nothing and leaves the last applied and the condition as they were; a
// refusal counts by its reason and raises the condition, leaving the last
// applied and the gauge; the next apply reporting nothing clears it.
func TestProvisioningRecordsEachApply(t *testing.T) {
	var p provisioning
	p.register(metrics.New("test", "test"))
	node := health.Subject{Scope: health.ScopeNode, ID: "n1"}
	at := time.Unix(1000, 0)

	left := api.ProvisionReport{Source: "site", Revision: 2, Hash: [32]byte{1},
		Items: []api.ProvisionedItem{{Name: "shares.photos", CreateOnly: []api.CreateOnlyField{{Field: "spec.namespace", File: "ns2", Record: "ns1"}}}, {Name: "users.alice"}}}
	p.record(left, nil, at, node)
	conds := p.conditions(nil)
	if len(conds) != 1 || conds[0].Name != conditionProvisioningRefused || conds[0].Subject != node ||
		!strings.Contains(conds[0].Detail, `shares.photos (spec.namespace: the file's "ns2", the record's "ns1")`) || strings.Contains(conds[0].Detail, "users.alice") {
		t.Errorf("conditions after an apply leaving a create-only field: %+v, want provisioning_refused naming shares.photos' spec.namespace with both values, alone", conds)
	}
	if got, want := p.lastApplied(), (entity.ProvisionSource{Name: "site", Revision: 2, Hash: [32]byte{1}}); got != want {
		t.Errorf("last applied after the reported apply: %+v, want %+v", got, want)
	}
	if got := testutil.ToFloat64(p.applied); got != float64(at.Unix()) {
		t.Errorf("the applied gauge: %v, want %v", got, at.Unix())
	}

	p.record(api.ProvisionReport{Source: "site", Revision: 3}, errors.New("the store is gone"), at.Add(time.Second), node)
	if got := p.conditions(nil); len(got) != 1 {
		t.Errorf("conditions after a store error: %+v, want the reported apply's kept", got)
	}
	if got := p.lastApplied().Revision; got != 2 {
		t.Errorf("last applied revision after a store error: %d, want 2 kept", got)
	}
	if got := testutil.CollectAndCount(p.refused); got != 0 {
		t.Errorf("refusal samples after a store error: %d, want none", got)
	}

	p.refuse("stale", "revision", "the provisioning file", errors.New("revision 1 is below 2"), node)
	if got := p.lastApplied().Revision; got != 2 {
		t.Errorf("last applied revision after a refusal: %d, want 2 kept", got)
	}
	if got := testutil.ToFloat64(p.applied); got != float64(at.Unix()) {
		t.Errorf("the applied gauge after a refusal: %v, want %v kept", got, at.Unix())
	}
	if got := testutil.ToFloat64(p.refused.WithLabelValues("stale")); got != 1 {
		t.Errorf("stale refusals counted: %v, want 1", got)
	}
	if got := p.conditions(nil); len(got) != 1 || got[0].Cause == nil || !strings.Contains(got[0].Detail, "stale at revision") {
		t.Errorf("conditions after a refusal: %+v, want provisioning_refused naming stale at revision, with its cause", got)
	}

	p.record(api.ProvisionReport{Source: "site", Revision: 3, Hash: [32]byte{2}}, nil, at.Add(2*time.Second), node)
	if got := p.conditions(nil); len(got) != 0 {
		t.Errorf("conditions after an apply reporting nothing: %+v, want none", got)
	}
}
