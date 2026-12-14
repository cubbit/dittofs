package node

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/cubbit/dittofs/internal/node/api"
	"github.com/cubbit/dittofs/internal/node/step"
	"github.com/cubbit/dittofs/pkg/health"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metrics"
	"github.com/cubbit/dittofs/pkg/node/apiv1"
	"github.com/google/uuid"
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

	applying sync.Mutex // held by an apply, so one runs at a time on the node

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
	if n.cfg.Bootstrap.Provisioning.File == "" {
		return nil
	}
	actor, req := n.hostActor("dfs start")
	if _, err := n.applyFile(ctx, actor, req); err != nil {
		return fmt.Errorf("the provisioning file %s: %w", n.cfg.Bootstrap.Provisioning.File, err)
	}
	return nil
}

// ReloadProvisioning applies the bootstrap's provisioning file again, as at
// start, with the host as actor, its audit request naming the signal; a
// node whose bootstrap names no file applies nothing. A refusal leaves the
// running records as they were and raises provisioning_refused, as a refused
// reload through the API does.
//
// ponytail: a node applies its file only at start and on an explicit reload,
// a signal's or the API's; it does not watch the file. Add a watch when
// operators edit files in place often enough that a forgotten reload shows up
// as drift.
func (n *Node) ReloadProvisioning(ctx context.Context) error {
	if n.cfg.Bootstrap.Provisioning.File == "" {
		return nil
	}
	actor, req := n.hostActor("SIGHUP")
	_, err := n.applyFile(ctx, actor, req)
	return err
}

// hostActor is an apply's actor when no call started it: the host, its
// request naming command and the host, as the break-glass reset names it.
func (n *Node) hostActor(command string) (entity.AuditRecord, map[string]any) {
	host, _ := os.Hostname() // an unnamed host is audited as the empty name
	return entity.AuditRecord{ActorName: host, Credential: entity.HostCredential + host},
		map[string]any{"command": command, "host": host}
}

// errUnreadable is an apply refused because the file could not be read.
var errUnreadable = errors.New("read the provisioning file")

// applyFile reads the bootstrap's provisioning file and applies it through
// the API's apply with actor, its audit request req and the file's path,
// one apply at a time on the node, and records what the apply did. A file
// that cannot be read is refused invalid at provisioning.file, an
// errUnreadable, counted and raised as the apply's refusals are.
//
// ponytail: the lock does not watch ctx, so a reload step waiting behind a
// signal's apply holds the runner's turn, and every other operation with it,
// until that apply returns. Take the lock under ctx when an apply's length
// shows in the runner's turns.
func (n *Node) applyFile(ctx context.Context, actor entity.AuditRecord, req map[string]any) (api.ProvisionReport, error) {
	n.prov.applying.Lock()
	defer n.prov.applying.Unlock()
	path := n.cfg.Bootstrap.Provisioning.File
	file, err := os.ReadFile(path)
	if err != nil {
		err = fmt.Errorf("%w: %w", errUnreadable, err)
		n.prov.refuse(reasonInvalid, "provisioning.file", "the provisioning file", err, n.subject())
		return api.ProvisionReport{}, err
	}
	req["path"] = path
	actor.Request, _ = json.Marshal(req) // strings always encode
	actor.Node = n.cfg.Bootstrap.Node.ID
	rep, err := n.api.Provision(ctx, file, actor)
	n.prov.record(rep, err, n.cfg.Clock.Now(), n.subject())
	return rep, err
}

// reloadStep is the reload operation's one step: it applies the file with
// the account that started the operation as actor, its audit request naming
// the operation, and ends succeeded with the source, revision and hash it
// applied, or failed carrying the refusal as a 409 problem, its code the
// refusal's reason and its field the item, every record as it was. An error
// that is no refusal, the store's own, is retried. A rerun after a crash
// between the apply's commit and the operation's applies the same revision
// and hash again, which writes nothing.
//
// decision: a reload of another node waits, retried, for that node's runner,
// since only that node holds its file; the route starts one only on the node
// serving it. Until the runner claims operations, every other node retries it
// while it is pending, and one whose node is gone never ends. Withdraw this
// when the runner's claim names the node an operation runs on.
func (n *Node) reloadStep(ctx context.Context, op entity.Operation) (step.StepResult, error) {
	switch {
	case op.Target.Kind != entity.ResourceNode || len(op.Target.ID) != len(entity.NodeID{}):
		return step.StepResult{}, fmt.Errorf("%w: %s's target %s %x names no node", step.ErrStepFailed, op.Kind, op.Target.Kind, op.Target.ID)
	case entity.NodeID(op.Target.ID) != n.cfg.Bootstrap.Node.ID:
		return step.StepResult{}, fmt.Errorf("%s's target %x is not this node", op.Kind, op.Target.ID)
	case n.cfg.Bootstrap.Provisioning.File == "":
		return step.StepResult{}, refusedReload(reasonInvalid, "provisioning.file", "the node's bootstrap names no provisioning file")
	}
	rep, err := n.applyFile(ctx, entity.AuditRecord{Actor: op.Account},
		map[string]any{"command": "reload-provisioning", "operation": uuid.UUID(op.ID).String()})
	reason, item, refused := api.ProvisionRefusal(err)
	if errors.Is(err, errUnreadable) {
		reason, item, refused = reasonInvalid, "provisioning.file", true
	}
	switch {
	case refused:
		return step.StepResult{}, refusedReload(reason, item, err.Error())
	case err != nil:
		return step.StepResult{}, err
	}
	res, err := json.Marshal(apiv1.Provisioned{Source: rep.Source, Revision: rep.Revision, Hash: hex.EncodeToString(rep.Hash[:])})
	return step.StepResult{Done: true, Result: res}, err
}

// refusedReload is the problem a refused reload fails its operation with.
func refusedReload(reason, field, detail string) *apiv1.Problem {
	return &apiv1.Problem{Status: http.StatusConflict, Code: apiv1.Code(reason), Title: http.StatusText(http.StatusConflict), Field: field, Detail: detail}
}

// reloadProgress is a reload's progress: one step, its total unknown.
func reloadProgress(context.Context, entity.Operation) apiv1.Progress {
	return apiv1.Progress{Total: -1}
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
