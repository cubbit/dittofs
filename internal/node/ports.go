package node

import (
	"encoding/json"
	"fmt"
	"slices"

	adaptersettings "github.com/cubbit/dittofs/pkg/adapter/settings"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/settings"
)

// The two adapters' port keys the port rule relates (RFC 13 §6).
const (
	keyNFSPort = "adapters.nfs.port"
	keySMBPort = "adapters.smb.port"
)

// checkPorts is the adapters' sections' write check, run by their CheckTx
// with port, the written key's effective value at the write's scope, and
// node, the node serving the API. It refuses a write of either adapter's
// port that leaves the two effective ports of a node it reaches equal and not
// 0, so the API does not accept a value whose restart fails one adapter's
// bind (RFC 13 §6). A node-scope write reaches the node it names; an
// installation write reaches every node with a record, and node. Every
// setting row it reads is read through tx, tracked, so a concurrent write of
// one makes the write retry; a missing row is the adapter's default.
//
// decision: two narrowings of RFC 13 §6. The port mapper's port is not
// compared until its section is declared. And the nodes an installation write
// reaches are listed untracked: a node that registers concurrently or later
// meets the clash at its own start, where the adapter that fails to bind is
// refused, and a guard over the node records would also conflict with every
// node's status write. Overturned if a join must refuse a clash before it
// serves.
//
// ponytail: an installation write reads about three rows per node with a
// record in its one transaction, so its size grows with the node count.
// Read the installation's row of the other key once, or check per node in
// its own transaction, once node counts near the transaction's limit.
func checkPorts(tx entity.ControlPlaneTx, w settings.Write, node entity.NodeID, port uint16) error {
	var other string

	switch w.Key {
	case keyNFSPort:
		other = keySMBPort
	case keySMBPort:
		other = keyNFSPort
	default:
		return nil
	}

	if w.Scope.Kind == entity.ScopeNode {
		return checkNodePorts(tx, w, w.Scope.ID, port, other)
	}

	targets, err := tx.NodeIDs()
	if err != nil {
		return err
	}

	// The serving node is judged even before its record is written.
	if !slices.Contains(targets, node) {
		targets = append(targets, node)
	}

	for _, target := range targets {
		if err := checkNodePorts(tx, w, target, port, other); err != nil {
			return err
		}
	}

	return nil
}

// checkNodePorts is checkPorts on one node, target: port, the written key's
// value at the write's scope, against other, the other adapter's port key.
func checkNodePorts(
	tx entity.ControlPlaneTx,
	w settings.Write,
	target entity.NodeID,
	port uint16,
	other string,
) error {
	override := entity.SettingScope{
		Kind: entity.ScopeNode,
		ID:   target,
	}

	// An installation write reaches the target node only where no override
	// of the written key shadows it.
	if w.Scope.Kind == entity.ScopeInstallation {
		own, found, err := readPort(tx, override, w.Key)
		if err != nil {
			return err
		}

		if found {
			port = own
		}
	}

	if port == 0 {
		return nil
	}

	otherPort, err := effectivePort(tx, override, other)
	if err != nil {
		return err
	}

	if otherPort != port {
		return nil
	}

	return w.Refuse(fmt.Sprintf("node %x would run %s and %s both on %d; "+
		"the two adapters' ports of one node must differ unless 0",
		target, keyNFSPort, keySMBPort, port))
}

// effectivePort is key's value on the node override names: its override,
// else the installation's row, else the adapter's default.
func effectivePort(
	tx entity.ControlPlaneTx,
	override entity.SettingScope,
	key string,
) (uint16, error) {
	port, found, err := readPort(tx, override, key)
	if err != nil || found {
		return port, err
	}

	port, found, err = readPort(tx, installation, key)
	if err != nil || found {
		return port, err
	}

	if key == keyNFSPort {
		return adaptersettings.DefaultNFS().Port, nil
	}

	return adaptersettings.DefaultSMB().Port, nil
}

// readPort is the port key's row at scope, read tracked in tx; false when no
// row is stored. A row that does not decode is an error, not a refusal.
func readPort(
	tx entity.ControlPlaneTx,
	scope entity.SettingScope,
	key string,
) (uint16, bool, error) {
	row, found, err := tx.Setting(scope, key)
	if err != nil || !found {
		return 0, false, err
	}

	// A reader that meets a schema it does not know refuses the row rather
	// than read the fields it recognises (RFC 13 §2.3), as the settings'
	// own read does.
	if newest := settings.Versions()[entity.FormatSettings].Max; row.Schema > newest {
		return 0, false, fmt.Errorf(
			"node: read %s: schema %d is newer than this node reads, up to %d: %w",
			key, row.Schema, newest, settings.ErrNewerSchema)
	}

	// A null would decode as 0 and turn the rule off, so it is refused, as
	// the settings decoder refuses it for this field. Only a row written
	// around Check holds one.
	var port *uint16
	if err := json.Unmarshal(row.Value, &port); err != nil {
		return 0, false, fmt.Errorf("node: read %s: %w", key, err)
	}

	if port == nil {
		return 0, false, fmt.Errorf("node: read %s: null", key)
	}

	return *port, true, nil
}
