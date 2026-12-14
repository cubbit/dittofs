package node

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/cubbit/dittofs/internal/node/api"
	"github.com/cubbit/dittofs/pkg/health"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metrics"
	"github.com/prometheus/client_golang/prometheus"
)

// conditionProvisioningRefused is the condition a refused apply, or one that
// reported a case it left unapplied, raises on the node.
const conditionProvisioningRefused = "provisioning_refused"

// reasonInvalid is the reason a file the node cannot read is refused for,
// the one the apply refuses a file it cannot decode for.
const reasonInvalid = "invalid"

var (
	provisionedAtSpec = metrics.Spec{Name: "config_provisioning_applied_timestamp_seconds",
		Help: "When the node last applied its provisioning file, in seconds since the Unix epoch; 0 before any."}
	provisionRefusedSpec = metrics.Spec{Name: "config_provisioning_refused_total", Labels: []string{"reason"},
		Help: "Provisioning applies the node refused, by the refusal's reason."}
)

// provisioning is what the node keeps of its provisioning applies: the file
// it last applied, for its status, the series, and the condition the last
// apply left.
type provisioning struct {
	applied prometheus.Gauge
	refused *prometheus.CounterVec

	mu   sync.Mutex
	last entity.ProvisionSource // the last file applied; zero before any
	cond *health.Condition      // provisioning_refused, nil when the last apply reported nothing
}

// register registers the provisioning series on m.
func (p *provisioning) register(m *metrics.Metrics) {
	p.applied, p.refused = m.Gauge(provisionedAtSpec).WithLabelValues(), m.Counter(provisionRefusedSpec)
}

// provision applies the bootstrap's provisioning file, when it names one,
// through the API's apply with the host as actor, its audit request naming
// the file's path and the host, to which the apply adds the file's source and
// revision. A file the apply refuses, or one that cannot be read, is
// the start's error, and the store is left as it was; one that cannot be
// read is refused invalid at provisioning.file, counted and raised as the
// apply's refusals are.
//
// decision: the apply runs before identity starts, so a new user whose
// Kerberos name is in the recorded directory's realm is refused unavailable:
// the start fails closed rather than wait on the directory. Withdraw this if
// such users must be provisioned at start, by linking the name once identity
// serves.
func (n *Node) provision(ctx context.Context) error {
	path := n.cfg.Bootstrap.Provisioning.File
	if path == "" {
		return nil
	}
	file, err := os.ReadFile(path)
	if err != nil {
		err = fmt.Errorf("read the provisioning file: %w", err)
		n.prov.refuse(reasonInvalid, "provisioning.file", "the provisioning file", err, n.subject())
		return err
	}
	host, _ := os.Hostname()        // an unnamed host is audited as the empty name
	req, _ := json.Marshal(struct { // strings always encode
		Command string `json:"command"`
		Path    string `json:"path"`
		Host    string `json:"host"`
	}{"dfs start", path, host})
	rep, err := n.api.Provision(ctx, file, entity.AuditRecord{
		ActorName: host, Credential: entity.HostCredential + host, Node: n.cfg.Bootstrap.Node.ID, Request: req,
	})
	n.prov.record(rep, err, n.cfg.Clock.Now(), n.subject())
	if err != nil {
		return fmt.Errorf("the provisioning file %s: %w", path, err)
	}
	return nil
}

// record keeps what one apply did: an applied file becomes the last, its
// time the gauge's, and its reported cases, the create-only fields it left,
// the condition, which clears when it reported none; a refusal counts by its
// reason and raises the condition, the last file applied left as it was. An
// error that is no refusal, the store's own, neither counts nor changes the
// condition.
func (p *provisioning) record(rep api.ProvisionReport, err error, now time.Time, node health.Subject) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if err != nil {
		reason, item, ok := api.ProvisionRefusal(err)
		if !ok {
			return
		}
		// A file refused before it decodes names no source.
		of := "the provisioning file"
		if rep.Source != "" {
			of = fmt.Sprintf("the provisioning file of source %q at revision %d", rep.Source, rep.Revision)
		}
		p.refuseLocked(reason, item, of, err, node)
		return
	}
	p.last = entity.ProvisionSource{Name: rep.Source, Revision: rep.Revision, Hash: rep.Hash}
	p.applied.Set(float64(now.UnixNano()) / float64(time.Second))
	p.cond = nil
	var left []string
	for _, it := range rep.Items {
		var fields []string
		for _, c := range it.CreateOnly {
			fields = append(fields, fmt.Sprintf("%s: the file's %q, the record's %q", c.Field, c.File, c.Record))
		}
		if len(fields) != 0 {
			left = append(left, it.Name+" ("+strings.Join(fields, ", ")+")")
		}
	}
	if len(left) != 0 {
		p.cond = &health.Condition{Name: conditionProvisioningRefused, Subject: node,
			Detail: "fields set when the record was created, which the file states otherwise, were left as created: " + strings.Join(left, "; ")}
	}
}

// refuse counts a refused apply by reason and raises the condition naming
// what, item and err, the last file applied left as it was.
func (p *provisioning) refuse(reason, item, what string, err error, node health.Subject) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.refuseLocked(reason, item, what, err, node)
}

// refuseLocked is refuse with p.mu held.
func (p *provisioning) refuseLocked(reason, item, what string, err error, node health.Subject) {
	p.refused.WithLabelValues(reason).Inc()
	p.cond = &health.Condition{Name: conditionProvisioningRefused, Subject: node, Cause: err,
		Detail: fmt.Sprintf("%s was refused %s at %s", what, reason, item)}
}

// lastApplied is the file the node last applied, zero before any.
func (p *provisioning) lastApplied() entity.ProvisionSource {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.last
}

// conditions appends provisioning_refused to dst while the last apply left
// it raised.
func (p *provisioning) conditions(dst []health.Condition) []health.Condition {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.cond != nil {
		dst = append(dst, *p.cond)
	}
	return dst
}
