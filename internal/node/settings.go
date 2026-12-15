package node

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"time"

	"github.com/cubbit/dittofs/internal/bytesize"
	"github.com/cubbit/dittofs/internal/identity"
	"github.com/cubbit/dittofs/internal/node/api/apisettings"
	"github.com/cubbit/dittofs/internal/node/content"
	asettings "github.com/cubbit/dittofs/pkg/adapter/settings"
	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/openstate"
	"github.com/cubbit/dittofs/pkg/settings"
	"github.com/cubbit/dittofs/pkg/vfs/vfserr"
)

// The adapters' sections' prefixes in the settings table, and the node's
// connection limit's own key.
const (
	adaptersNFS        = "adapters.nfs"
	adaptersSMB        = "adapters.smb"
	connectionLimitKey = "connection_limit"
	journalLimitKey    = "journal_limit"
	atimeKey           = "atime"
	openStateKey       = "open_state"
)

// nfsSection is the NFS adapter's part of the settings table: the protocol's
// whole shape beside the one key the node owns, enabled, which no adapter's
// own shape carries (RFC 13 Appendix B, RFC 20 section 3.6). Enabled is off
// by default, and live with the shape's settings; Port and Enabled are the
// keys a node's record may replace, the rest holding one value at the
// installation's.
type nfsSection struct {
	asettings.NFS
	Enabled bool `json:"enabled" class:"live"`
}

// Validate is the protocol's own check: enabled is a bool, never a value out
// of shape (RFC 13 section 6).
func (s nfsSection) Validate() error {
	return s.NFS.Validate()
}

// smbSection is the SMB adapter's part of the settings table, as the NFS
// adapter's: its protocol's whole shape beside the node's enabled key.
type smbSection struct {
	asettings.SMB
	Enabled bool `json:"enabled" class:"live"`
}

// Validate is smbSection's own shape check that the NFS one's is.
func (s smbSection) Validate() error {
	return s.SMB.Validate()
}

// settingSchema opens the store to write settings rows up to the newest
// schema the settings table reads, so no node writes a row it would refuse.
func settingSchema() metadata.Option {
	return metadata.SettingSchema(settings.Versions()[entity.FormatSettings].Max)
}

// wantAdapters reads each adapter's section from the published snapshot into
// its slot's want. A section the node refused keeps there what was last
// published, so its slot is asked for that again; one refused since the node started has no value,
// and leaves its adapter disabled, never run on defaults a row refuses. The
// settings walk reports the refused rows (keepSettings). Until applyConnLimit
// has set the count it sets no slot's want, so no adapter is built or listens
// under a limit the settings did not give, and it returns as refused the rows
// of each section that enables an adapter.
func (n *Node) wantAdapters(snap *settings.Snapshot, wk settingsRead) []refusal {
	node := n.cfg.Bootstrap.Node.ID
	nfs, nfsErr := settings.Get[nfsSection](snap, adaptersNFS, node)
	smb, smbErr := settings.Get[smbSection](snap, adaptersSMB, node)

	if !n.limited {
		return append(wk.unserved(adaptersNFS, nfsErr == nil && nfs.Enabled),
			wk.unserved(adaptersSMB, smbErr == nil && smb.Enabled)...)
	}

	if nfsErr == nil {
		n.nfs.want.Store(&desired[asettings.NFS]{
			enabled:  nfs.Enabled,
			settings: nfs.NFS,
		})
	}

	if smbErr == nil {
		n.smb.want.Store(&desired[asettings.SMB]{
			enabled:  smb.Enabled,
			settings: smb.SMB,
		})
	}

	return nil
}

var errNoLimit = errors.New("no connection_limit is applied, so this node serves no adapter")

// unserved is the refusal of the rows of the adapter section prefix when it
// enables an adapter no connection limit lets serve. The walk has named the
// rows of a section it refused itself.
func (wk settingsRead) unserved(prefix string, enabled bool) []refusal {
	if !enabled || wk.refused[prefix] != nil {
		return nil
	}

	return wk.walk.holdRefusals(prefix, wk.at.Settings, false, errNoLimit, nil)
}

// connLimitSection is the node's connection_limit row of the settings table:
// one field whose key is the section's own name, as SelfKey declares it,
// the most connections a node's adapters hold at once, a quarter of it per
// address (RFC 13 Appendix B, RFC 24 section 4.4). Validate checks the
// shape alone, an integer at least 1: the bound derived from this host is
// the node's own check, which a shape check cannot see (RFC 13 section 6).
type connLimitSection struct {
	Limit int `json:"limit" class:"live"`
}

// Validate refuses only a value out of shape, printing it and never the key,
// which the refusal's own line already names (RFC 13 section 6).
func (s connLimitSection) Validate() error {
	if s.Limit < 1 {
		return fmt.Errorf("a count of connections must be at least 1, got %d", s.Limit)
	}

	return nil
}

// applyConnLimit sets the node's connection count to the connection_limit of
// the published snapshot. A value above the bound derived for this host,
// which Validate cannot see, is the node's own refusal: until the start has
// reached the adapters' step the apply fails, refusing the start, naming the
// key and the bound; once the node serves, the row is reported refused and
// the last limit set stands, waiting for the store to change (RFC 13
// section 6, RFC 24 section 4.4). A row the shape refuses is the settings
// walk's to report, once: the section keeps what was last published, which
// may be a value above the bound, so it is not judged again.
//
// decision: a row the shape refuses at start does not fail the start, since a
// refused record stops only what it configures, and the derived limit does
// not stand in for it, since a refused value is never replaced by a default
// (RFC 13 section 6). The section holds no value, so no adapter serves, and
// the status carries the refused row until a value is applied to the count.
// The adapters then read stopped, and the rows of each one enabled are
// refused with it, so none reads applied. The node still turns ready, since a
// refused setting is not readiness and an unready node would take down the
// management API that can fix it (RFC 20 section 3.7). Overturned if a node
// must fail its start on such a row.
//
// decision: the router publishes a value above the bound, as it publishes
// every section read at use, so the snapshot holds it while the count keeps
// the last limit. No other component reads the section. An apply in the node's map
// would keep it out, but its refusal is retried on the backoff and cannot
// fail the start.
func (n *Node) applyConnLimit(snap *settings.Snapshot, wk settingsRead) ([]refusal, error) {
	if _, ok := wk.refused[connectionLimitKey]; ok {
		return nil, nil
	}

	v, err := settings.Get[connLimitSection](snap, connectionLimitKey, n.cfg.Bootstrap.Node.ID)
	if err != nil {
		return nil, nil
	}

	if v.Limit > connectionLimit {
		tooHigh := fmt.Errorf("%d is above this node's derived bound %d", v.Limit, connectionLimit)
		if !n.adapting {
			return nil, fmt.Errorf("%s: %w", connectionLimitKey, tooHigh)
		}

		return wk.walk.holdRefusals(connectionLimitKey, wk.at.Settings, false, tooHigh, nil), nil
	}

	n.budgets.Conns.SetLimit(v.Limit)
	n.limited = true

	return nil, nil
}

// openStateSection is the open_state section of the settings table: the
// client lease open state arms, NFSv4's lease_time, from which grace, the
// grant fence, a delegation's recall deadline and a poll waiter's
// reservation are derived (RFC 14 section 4.1), and the most proposals one
// source may hold pending (RFC 14 section 2.9). It is the installation's
// one value, as every node must grant the same lease a client is told.
//
// decision: the lease is a restart setting, read once as the node starts
// (applyOpenState), as knfsd refuses a lease change while nfsd runs. A Linux
// client reads lease_time only when it mounts or sets its lease up again
// and renews every two thirds of it, so a lease shortened live would expire
// idle clients mounted before the change, with their opens and locks. A
// restart gives every client a new reading through grace. Overturned if
// clients are shown to read lease_time again while mounted, or a live
// lengthening is wanted, which is safe.
//
// decision: the per-source proposal cap is a restart setting too, though
// nothing breaks if it changes under a running table: it is read at the one
// place the lease is, so the section needs no apply in each pass. A cap
// lowered below what a source holds refuses only its next proposals.
// Overturned if an operator must raise it on a node that cannot restart.
type openStateSection struct {
	Lease              time.Duration `json:"lease" class:"restart"`
	ProposalsPerSource int           `json:"proposals_per_source" class:"restart"`
}

// Validate refuses a lease or a per-source cap outside open state's bounds,
// naming the key.
func (s openStateSection) Validate() error {
	if err := openstate.CheckLease(s.Lease); err != nil {
		return fmt.Errorf("settings: %s.lease: %w", openStateKey, err)
	}
	if err := openstate.CheckProposalsPerSource(s.ProposalsPerSource); err != nil {
		return fmt.Errorf("settings: %s.proposals_per_source: %w", openStateKey, err)
	}
	return nil
}

// applyOpenState sets open state's lease and per-source proposal cap to the
// open_state section of snap, the walk the node's start published, before
// open state starts; a change written later waits, pending, for the next
// start. A refused row is the settings walk's to report, and leaves the
// defaults.
func (n *Node) applyOpenState(snap *settings.Snapshot) {
	v, err := settings.Get[openStateSection](snap, openStateKey, n.cfg.Bootstrap.Node.ID)
	if err != nil {
		return
	}
	if err := n.open.SetLease(v.Lease); err != nil {
		n.cfg.Logger.Error("node: open state refused a lease its section passed", "lease", v.Lease, "error", err)
	}
	if err := n.open.SetProposalsPerSource(v.ProposalsPerSource); err != nil {
		n.cfg.Logger.Error("node: open state refused a per-source proposal cap its section passed", "proposals_per_source", v.ProposalsPerSource, "error", err)
	}
}

// journalLimitSection is a share's journal_limit row of the settings table:
// one field whose key is the section's own name, as SelfKey declares it, the
// most record bytes the share holds in its journal, read with RFC 13's size
// grammar ("10GiB"). Zero, the default, is no limit of the share's own, the
// journal's maximum bounding it alone: a policy an operator sets, never a
// measurement (RFC 13 Appendix B, RFC 1 section 6).
//
// decision: the key is journal_limit, a section of its own with no dot,
// rather than one under a journal prefix: that prefix is left to the node's
// per-journal settings (the maximum footprint, the extent limit), which a
// share's key must not fall under, as a key belongs to the section with the
// longest prefix. RFC 13 Appendix B's per-share journal limit row names it.
type journalLimitSection struct {
	Limit bytesize.ByteSize `json:"limit" class:"live"`
}

// Validate refuses a limit the journal cannot take, one above the largest
// signed 64-bit count, printing the value and never the key (RFC 13 section
// 6).
func (s journalLimitSection) Validate() error {
	if s.Limit > math.MaxInt64 {
		return fmt.Errorf("%d bytes is above the largest limit a journal takes, %d", s.Limit.Uint64(), int64(math.MaxInt64))
	}

	return nil
}

// journalLimit is share id's journal limit in snap, zero for none, and false
// when snap holds no value for it, a refused one.
//
// decision: the node reads a share's limit from its last walk as read (the
// reconciler's raw), not from the published snapshot. The published one
// drops the whole section when the node's first walk refuses any share's
// row, as it holds no earlier value to keep, which would bind every share
// with no limit after a restart; the walk as read refuses only that share's.
// A share whose own value is refused keeps the limit it was bound with
// (bindLimit, applyJournalLimits), so the two agree on every running share.
// Overturned if the published snapshot keeps a per-share section's valid
// instances when it has no earlier value to keep.
func journalLimit(snap *settings.Snapshot, id entity.ShareID) (int64, bool) {
	v, err := settings.GetAt[journalLimitSection](snap, journalLimitKey, id)
	if err != nil {
		return 0, false
	}

	return v.Limit.Int64(), true
}

// bindLimit is the journal limit a share is bound with: its limit in snap,
// or, when snap holds no value for it, had, the limit it was last bound with,
// zero for a share not bound yet.
//
// decision: a share not bound yet whose limit the snapshot holds no value for
// is bound with no limit of its own, not left unbound: a refused record stops
// only what it configures, and an unlimited share is still bounded by the
// journal's maximum. The walk reports the refused rows. A bound share keeps
// its limit for a missing value, whatever rebinds it, but only while the node
// runs: no limit outlives a restart but its row, so a share whose own row is
// refused when the node starts runs with no limit until the row is mended.
// Overturned if a share must not serve before its limit is valid, or must
// keep across a restart a limit its row no longer gives.
func bindLimit(snap *settings.Snapshot, id entity.ShareID, had int64) int64 {
	if limit, ok := journalLimit(snap, id); ok {
		return limit
	}

	return had
}

// atimeSection is a share's atime row of the settings table: one field whose
// key is the section's own name, as SelfKey declares it, the policy that says
// when a read moves a file's access time (RFC 7 section 9.2).
type atimeSection struct {
	Policy string `json:"policy" class:"live"`
}

// The atime policies: a read moves an access time no newer than the file's
// other times, or a day old or more, as relatime does; or never.
const (
	atimeRelative = "relative"
	atimeOff      = "off"
)

// Validate refuses any other policy, naming the two.
func (s atimeSection) Validate() error {
	if s.Policy != atimeRelative && s.Policy != atimeOff {
		return fmt.Errorf("an atime policy is %q or %q, got %q", atimeRelative, atimeOff, s.Policy)
	}

	return nil
}

// movesAccess reports whether a read in share id moves the access time, from
// the published snapshot of the moment.
//
// decision: a share the snapshot holds no value for, its row refused, moves
// none: a refused value is never replaced by a default (RFC 13 section 6), and
// a time left alone costs no write. The published snapshot keeps the value a
// section last ran, so only a node whose first walk refused a share's row
// reads none, for every share until the row is mended. Overturned if the
// published snapshot keeps a per-share section's valid instances then.
func (n *Node) movesAccess(id entity.ShareID) bool {
	v, err := settings.GetAt[atimeSection](n.rec.snapshot.Load(), atimeKey, id)
	return err == nil && v.Policy == atimeRelative
}

// retriedQuietly reports whether err, a Bind's refusal of a new limit, is one
// the next pass may clear with nothing for an operator to mend: the share
// busy with another lifecycle call or the engine starting (ErrDelay), or the
// journal forgetting the tag (ErrHandleOpen). Such a refusal is retried on the
// backoff and reported nowhere. Any other is reported refused: a store fault,
// and a closed journal or engine, which may have closed itself on a fault and
// does not reopen without a restart.
//
// decision: while a quiet retry is owed the setting reads applied, as the
// pass's position moves past it, though the share still holds its old limit.
// The gap lasts a lifecycle call on the share, or a forget's barrier and its
// sync. Overturned if either is seen to last longer; then hold the settings
// position back while a retry is owed.
func retriedQuietly(err error) bool {
	return errors.Is(err, vfserr.ErrDelay) || errors.Is(err, journal.ErrHandleOpen)
}

// applyJournalLimits binds again each running share whose journal limit in
// the walk as read is not the one it was last bound with, which
// replaces the limit of its journal handle; a share bound with its limit in
// this pass's share step is left alone, and so is one the snapshot holds no
// value for, which keeps the limit it has. A share a removal has unbound is
// passed over, and so is one the share step refused this pass, whose state
// the engine may already have changed past the running set's. A Bind refused
// for a reason the next pass may clear
// (retriedQuietly) sets the pass to run again on the backoff; one refused for
// any other reason names the share's journal_limit rows refused, retried on
// the backoff. Either way the share keeps the limit it had.
func (n *Node) applyJournalLimits(ctx context.Context, snap *settings.Snapshot, wk settingsRead) []refusal {
	r := &n.rec
	r.mu.Lock()
	running, limits := maps.Clone(r.running), maps.Clone(r.limits)
	r.mu.Unlock()

	r.limitsOwed = false

	var out []refusal

	for id, s := range running {
		limit, ok := journalLimit(snap, id)
		if !ok || limit == limits[id] || r.refusedNow[id] {
			continue
		}

		err := r.rebind(ctx, content.Binding(s, limit))
		switch {
		case errors.Is(err, vfserr.ErrStale):
		case err != nil && retriedQuietly(err):
			r.limitsOwed = true
		case err != nil:
			out = append(out, wk.walk.shareRefusals(journalLimitKey, id, wk.at.Settings, err)...)
		default:
			r.mu.Lock()
			if _, ok := r.running[id]; ok {
				r.limits[id] = limit
			}
			r.mu.Unlock()
		}
	}

	return out
}

// checkPortsFor is an adapter section's write check over the port rule: the
// section CheckTx runs it with the section's effective value at the write's
// scope, node naming the node serving the API (RFC 13 section 6).
func checkPortsFor[T asettings.Settings](
	node entity.NodeID,
) func(entity.ControlPlaneTx, settings.Write, T) error {
	return func(tx entity.ControlPlaneTx, w settings.Write, effective T) error {
		return checkPorts(tx, w, node, effective.Common().Port)
	}
}

// newTable is the node's one settings table: every section the node declares,
// which reconcile reads and the API's write check judges a write by. Each
// component's section joins it with the component; the adapters' sections
// carry the port rule, which judges a written port against the other
// adapter's on every node the write reaches (RFC 13 section 6).
//
// decision: the remote tier's sections (content.Sections) join ahead of the
// remote store, which no node composes yet, so a store's and a namespace's
// records can be written and judged before anything reads them; newReaches
// says how their changes are reported meanwhile. Withdrawn when the remote
// store is composed and its sections join with it as every other does.
func newTable(node entity.NodeID, keys *content.Keys) settings.Table {
	return append(settings.Table{
		settings.Of("api", settings.At(entity.ScopeInstallation), apisettings.Defaults(),
			settings.WriteRole(entity.RoleAdmin)),
		settings.Of("audit", settings.At(entity.ScopeInstallation), apisettings.AuditDefaults(),
			settings.WriteRole(entity.RoleAdmin)),
		identity.Section(),
		identity.DirectorySection(),
		settings.Of(adaptersNFS, settings.Override(entity.ScopeInstallation, entity.ScopeNode),
			nfsSection{NFS: asettings.DefaultNFS()},
			settings.OverrideOnly("Port", "Enabled"),
			settings.CheckTx(checkPortsFor[nfsSection](node))),
		settings.Of(adaptersSMB, settings.Override(entity.ScopeInstallation, entity.ScopeNode),
			smbSection{SMB: asettings.DefaultSMB()},
			settings.OverrideOnly("Port", "Enabled"),
			settings.CheckTx(checkPortsFor[smbSection](node))),
		settings.Of(connectionLimitKey, settings.At(entity.ScopeNode),
			connLimitSection{Limit: connectionLimit}, settings.SelfKey()),
		settings.Of(openStateKey, settings.At(entity.ScopeInstallation),
			openStateSection{Lease: openstate.DefaultLease, ProposalsPerSource: openstate.DefaultProposalsPerSource}),
		settings.Of(journalLimitKey, settings.At(entity.ScopeShare),
			journalLimitSection{}, settings.SelfKey()),
		settings.Of(atimeKey, settings.At(entity.ScopeShare),
			atimeSection{Policy: atimeRelative}, settings.SelfKey()),
	}, content.Sections(keys)...)
}

// reach is how the component of one declared section reaches each change of
// it: an apply the node calls, or "read at use", the reader loading the
// published snapshot at its next operation, which is what RFC 13 §5's live
// binding makes of a change nothing has to run. A section with live or
// bound keys and no entry holding one of the two has no way to its
// component, so a change of it fails rather than reporting a component
// configured that no code reached (RFC 23 §2.4).
type reach struct {
	// apply is handed the snapshot the walk is about to publish, once a
	// pass with a live or bound change of the section, however many of its
	// keys changed. Its error refuses the section whole. It is nil when the
	// section is read at use.
	//
	// decision: the snapshot carries a restart-class key's new value while
	// the status still lists that key as pending, so an apply reads only its
	// section's live and bound keys: one that decodes its whole struct would
	// run a restart value live. No section declared yet mixes restart keys
	// with an apply. Hand an apply its section with the restart keys taken
	// from what the section first ran, once one does.
	apply func(*settings.Snapshot) error
	// atUse is set when the component reads the section where it uses it.
	atUse bool
	// rebuilds is set when the component runs a restart-class change itself,
	// by building itself anew, so none of the section waits for the node's
	// restart.
	rebuilds bool
	// unheld is set when no component holds the section's secrets: the
	// secrets pass does not read them, so no version is reported held and
	// no older one is pruned on this node's word.
	unheld bool
	// noRestart is set when the section declares no restart-class key, so
	// no change of it can be restart-pending.
	noRestart bool
}

// usedAt is the reach of a section its component reads where it uses it.
func usedAt() reach {
	return reach{atUse: true}
}

// rebuilt is the reach of an adapter's section: read at use, and rebuilt by
// its slot for a restart-class change.
func rebuilt() reach {
	return reach{atUse: true, rebuilds: true}
}

// newReaches is the node's map from each declared section to how its
// component reaches a change of it: the node holds one such map. The api
// and audit sections are read where their component uses them: the session
// lifetime and the token maximum by the sign-in and a token's creation, the
// retention by the sweep's turn, each loading the published snapshot of the
// moment, so a change reaches its reader at its next operation and no apply
// runs for them.
//
// connection_limit is read at use by each pass, which sets the node's
// connection count from it (applyConnLimit).
//
// open_state needs no way: its keys are restart-class, read once as the
// node starts (applyOpenState), before open state starts, so a restart's
// grace already runs the lease set.
//
// journal_limit is read at use by each pass, which binds again each running
// share whose limit changed (applyJournalLimits), and by each Bind of a
// share, which hands the engine the share's limit.
//
// atime is read at use by each read that would move an access time
// (movesAccess).
//
// The adapters' sections are read at use too: each pass reads them into the
// slots' wants before it calls them (wantAdapters). A slot rebuilds its
// adapter for a new port itself, so that restart-class key is never pending
// (RFC 23 §2.3, RFC 20 §3.6).
//
// decision: api is read at use though the node serves no sign-in and issues
// no token yet, so no reader exists: its routes, which load the published
// snapshot as they land, are its readers, and mapping it nowhere would
// refuse every api.* change as applied by nothing while it publishes.
// Overturned once the api section gains a component the node applies.
//
// decision: remote and remote.prefix are read at use, and remote's
// credential and KMIP client key are read by no pass and reported held by
// nobody, because the node composes no remote store and no material
// provider: no client and no provider exist for a change to reach, and
// mapping the sections nowhere would report every store and namespace
// refused for a fault no operator can mend. The write check alone holds the
// bucket, the prefix and the material provider's master key, and a secret is
// judged only where it is sealed. remote.materials and remote.escrowed are
// live keys a component must run, so this reach is wrong for them the day a
// provider is composed: that change replaces it with a per-store apply that
// hands each store's provider its new Config through Reconfigure, and removes
// unheld. Reconfigure opens every retired file, and the write check accepts
// an added retired path that names no file, so such a path commits and the
// apply then refuses the section until the path is removed or the file
// appears: the apply must report that refusal, naming the path.
// Overturned when the node composes the remote store or its material
// provider, whichever comes first, whose change
// replaces this reach and unheld; every key but the next-write ones then
// needs an apply to the store's one client, a bucket or prefix changed on a
// store holding nothing among them, and the pass reads each store's
// credential again, refusing one that does not open for its store alone and
// reporting the version that client resolved.
// remote.block_format_version holds one next-write key and needs no way; its
// entry only marks it noRestart.
// encrypts is read at use, by the chain's lookup when it fills a namespace,
// and its one value, written at the create, never changes after.
// The sections with one value per share, namespace or remote store are
// marked noRestart: none declares a restart-class key, so the diff the
// restart-pending set is read from skips them.
func newReaches() map[string]reach {
	return map[string]reach{
		"api":       usedAt(),
		"audit":     usedAt(),
		adaptersNFS: rebuilt(),
		adaptersSMB: rebuilt(),

		connectionLimitKey: usedAt(),
		journalLimitKey:    {atUse: true, noRestart: true},
		atimeKey:           {atUse: true, noRestart: true},

		"remote":                      {atUse: true, unheld: true, noRestart: true},
		"remote.prefix":               {atUse: true, noRestart: true},
		"remote.block_format_version": {noRestart: true},
		content.KeyEncrypts:           {atUse: true, noRestart: true},
	}
}
