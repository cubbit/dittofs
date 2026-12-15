package node

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/cubbit/dittofs/internal/identity"
	"github.com/cubbit/dittofs/pkg/health"
	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/node/apiv1"
	"github.com/cubbit/dittofs/pkg/secrets"
	"github.com/cubbit/dittofs/pkg/settings"
)

// stepIdentity names identity's start step and its part.
const stepIdentity = "identity"

// installation is the installation's settings scope.
var installation = entity.SettingScope{Kind: entity.ScopeInstallation}

// applyIdentity hands identity a State: the principals generation of c, and
// the identity and identity.directory sections and the keytab's versions
// from snap, the pass's settings walk at c, and returns the records it
// refused. While identity holds no State, the secrets pass's refusal of the
// identity section, else of the identity.directory section, in held, the
// pass's refusals by section, fails the start in snap's place, so a keytab or
// a bind credential whose reference does not open never starts identity with
// no keytab or no directory (RFC 13 §6).
//
// decision: before identity holds a State, a section the walk refuses, a row
// that does not decode, holds a newer schema or fails the section's checks,
// fails the start, since a refused setting is never replaced by a default
// (RFC 13 §6). Its ceiling: a node rolled back below a newer writer, or one
// whose store accepted a row unchecked, does not start, and the row is
// repaired in the store by hand, as the API is not serving. The same holds
// for a machine password whose versions do not open before identity holds a
// State: the start fails, as there is no last State to keep. Overturned once
// identity can be left unapplied, answering unavailable, while the API
// repairs the row.
//
// decision: once identity holds a State, a refused section, or a State
// Apply refuses, never holds a principal change back: each refused row is
// reported under its own key with the settings generation it was read at,
// and identity is applied the new principals generation with the last
// section identity accepted in place of the refused one, and the last
// keytab in place of one that does not read; when Apply refuses the State,
// with both last sections and the last sections' keytab. So identity runs on
// its last good settings while the API repairs the row, and a disable still
// reaches it. Its ceiling: the last section stands in whole, so a refused
// row holds back every other row of its section, and those rows read applied
// through the API while they do not run, as the walk's decode stops at the
// first refused row and leaves no value for the rest; and a refusal the
// section's Validate made whose rule opens with no member's name names no
// row, so it is reported under the section's prefix, which the API matches
// to no row, and the section's rows read applied. Overturned by a walk that
// decodes a section with its refused rows dropped and Validate naming the
// field it refuses, or if a refused setting must ever stop sign-in outright.
//
// decision: identity reads snap as the secrets pass leaves it, before the
// settings walk publishes it (keepSettings), which puts a refused section's
// last value back and so would hand identity no error, or no directory for a
// section that never ran; a section the pass refused is gone from snap until
// identity holds a State, so its refusal in held stands in for it; and the walk names none of identity's two sections' rows, as the
// refusals above report them under the generation c, so no row is reported
// twice. Withdrawn when a component's apply no longer reads its own refused
// section from the walk's raw snapshot.
func (n *Node) applyIdentity(
	ctx context.Context,
	c metadata.Counters,
	snap *settings.Snapshot,
	held map[string]error,
) ([]refusal, error) {
	node := n.cfg.Bootstrap.Node.ID
	last := n.identity.Applied()
	// The secrets pass drops a refused section from snap while no earlier
	// snapshot holds a value of it, so reading it here would say only that
	// it is not in the snapshot, or, for the directory, that there is none.
	// The pass's own refusal fails the start.
	if last == nil {
		for _, section := range []string{identity.SectionName, identity.DirectorySectionName} {
			if err := held[section]; err != nil {
				return nil, err
			}
		}
	}
	var refusals []refusal
	// refuse reports the rows err refuses, or key when it names none, or is
	// err itself while identity holds no State.
	refuse := func(key string, err error) error {
		if last == nil {
			return err
		}
		refusals = refusedRows(refusals, key, c.Settings, err)
		return nil
	}
	st := identity.State{Generation: c.Principals}
	var err error
	if st.Settings, err = identity.SettingsOf(snap, node); err != nil {
		if err := refuse(identity.SectionName, err); err != nil {
			return nil, err
		}
		st.Settings = last.Settings
	}
	if st.Directory, err = identity.DirectoryOf(snap, node); err != nil {
		if err := refuse(identity.DirectorySectionName, err); err != nil {
			return nil, err
		}
		st.Directory = last.Directory
	}
	if st.Keytab, err = n.keytab(ctx, st.Settings.Keytab); err != nil {
		n.cfg.Logger.Warn("identity: the keytab does not read",
			"key", identity.KeytabKey, "error", err)

		unread := unopened(installation, identity.KeytabKey, entity.SecretKeytab)
		if err := refuse(identity.KeytabKey, unread); err != nil {
			return nil, err
		}
		st.Settings.Keytab, st.Keytab = last.Settings.Keytab, last.Keytab
	}
	machine, err := n.machine(ctx)
	if err != nil {
		if last == nil {
			return nil, err
		}
		// ponytail: a machine password that does not read keeps the last
		// one identity holds and is logged, never reported refused, as no
		// record of the settings names it. Report it once node status
		// carries a refused secret.
		n.cfg.Logger.Warn("identity: the machine password does not read; identity keeps the last", "error", err)
		machine = machineState{ref: *n.machineRef.Load(), versions: last.Machine, join: last.Join}
	}
	st.Machine, st.Join = machine.versions, machine.join
	if n.rec.handing != nil {
		n.rec.handing(st)
	}
	if err := n.identity.Apply(st); err != nil {
		if last == nil {
			return nil, err
		}
		// A NetBIOS clash is reported on each side that moved, both when both
		// did; any other refusal names no row, so it is reported under both
		// sections' prefixes, the two the State below puts back.
		keys := []string{identity.SectionName, identity.DirectorySectionName}
		if errors.Is(err, identity.ErrNetBIOSClash) {
			keys = identity.NetBIOSMoved(st, *last)
		}
		for _, key := range keys {
			refusals = refusedRows(refusals, key, c.Settings, err)
		}
		// The keytab the last identity section names; read already, or kept,
		// when it names the one st does.
		if st.Settings.Keytab != last.Settings.Keytab {
			if st.Keytab, err = n.keytab(ctx, last.Settings.Keytab); err != nil {
				n.cfg.Logger.Warn("identity: the last keytab does not read",
					"key", identity.KeytabKey, "error", err)
				unread := unopened(installation, identity.KeytabKey, entity.SecretKeytab)
				refusals = refusedRows(refusals, identity.KeytabKey, c.Settings, unread)
				st.Keytab = last.Keytab
			}
		}
		st.Settings, st.Directory = last.Settings, last.Directory
		if n.rec.handing != nil {
			n.rec.handing(st)
		}
		if err := n.identity.Apply(st); err != nil {
			return refusals, err
		}
	}
	n.machineRef.Store(&machine.ref)
	return refusals, nil
}

// machineState is the machine account as identity's State takes it, from
// one read of the installation record: the machine password's reference
// and its versions held, opened, current first, and the join.
type machineState struct {
	ref      entity.SecretRef
	versions []secrets.Version
	join     entity.MachineJoin
}

// machine reads the machine account's state; no versions for an
// installation that names no machine password.
func (n *Node) machine(ctx context.Context) (machineState, error) {
	in, err := n.meta.Installation(ctx)
	if err != nil {
		return machineState{}, err
	}
	m := machineState{ref: in.MachinePassword, join: in.Join}
	if m.ref == (entity.SecretRef{}) {
		return m, nil
	}
	m.versions, err = n.secrets.Versions(ctx, secrets.Protocol, entity.SecretMachinePassword, in.MachinePasswordOwner(), m.ref)
	return m, err
}

// keytab is every version of the keytab ref names still held, opened,
// current first; none for the zero ref.
//
// ponytail: a keytab read that fails is refused until the settings or the
// principals generation next moves, a store error among them, as the provider's error
// does not tell a store error from a version that does not open. Retry it on
// reconcile's backoff once the two can be told apart.
func (n *Node) keytab(ctx context.Context, ref entity.SecretRef) ([]secrets.Version, error) {
	if ref == (entity.SecretRef{}) {
		return nil, nil
	}
	return n.secrets.Versions(ctx, secrets.Protocol, entity.SecretKeytab, entity.SecretOwner{Scope: installation, Key: identity.KeytabKey}, ref)
}

// refusedRows is refusals with each row err refuses added, or key when err
// names none, at settings generation gen.
func refusedRows(refusals []refusal, key string, gen uint64, err error) []refusal {
	keys := []string{key}
	if rows := settings.RefusedRows(err); len(rows) > 0 {
		keys = keys[:0]
		for _, r := range rows {
			keys = append(keys, r.Key)
		}
	}
	for _, k := range keys {
		refusals = append(refusals, settingRefused(k, gen, err))
	}
	return refusals
}

// settingRefused is the refusal of the installation setting key at settings
// generation gen, waiting for the record to change.
func settingRefused(key string, gen uint64, err error) refusal {
	p := apiv1.Problem{Status: http.StatusUnprocessableEntity, Title: "the setting was refused", Detail: err.Error()}
	b, _ := json.Marshal(p) // a Problem holds strings, ints and bools, which always marshal
	return refusal{rec: entity.RefusedRecord{Record: entity.SettingRef(installation, key), Generation: gen, Error: b}}
}

// identitySecrets is the secret versions identity holds, as node status
// reports them: the keytab's and the machine password's current versions,
// each while one is in force.
func (n *Node) identitySecrets() []entity.SecretVersion {
	var vs []entity.SecretVersion
	if ref, v, _ := n.identity.AppliedKeytab(); v != 0 {
		vs = append(vs, entity.SecretVersion{Secret: ref, Version: v})
	}
	if st, ref := n.identity.Applied(), n.machineRef.Load(); st != nil && ref != nil && len(st.Machine) > 0 {
		vs = append(vs, entity.SecretVersion{Secret: *ref, Version: st.Machine[0].Number})
	}
	return vs
}

// identityConditions is identity's conditions as the health evaluator reads
// them, each of the node's scope naming this node, since identity's name no
// node.
type identityConditions struct{ n *Node }

func (c identityConditions) Conditions(dst []health.Condition) []health.Condition {
	from := len(dst)
	dst = c.n.identity.Conditions(dst)
	for i := from; i < len(dst); i++ {
		if dst[i].Subject.Scope == health.ScopeNode {
			dst[i].Subject.ID = c.n.subject().ID
		}
	}
	return dst
}

// startIdentity starts identity once readRecords has applied its first
// State, and stops it with the node.
func (n *Node) startIdentity(ctx context.Context) error {
	if err := n.identity.Start(ctx); err != nil {
		return err
	}
	n.started(stepIdentity, n.identity.Stop)
	return nil
}
