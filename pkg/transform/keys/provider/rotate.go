package provider

import (
	"bytes"
	"context"
	"fmt"
	"io"

	"github.com/google/uuid"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/transform/keys"
)

// RotateDataKey makes a new data key current for ns and the one it replaces
// retired, through the writer, so new pins take a new chain ID while every
// body sealed under the old key still decodes (RFC 5 Appendix B.3). It
// returns the new key's ID. The new key is drawn and wrapped once, raising
// the wrap count once, and a write restarted by another writer keeps it,
// retiring whichever data key is current then.
//
// A namespace with no data key, a non-encrypting one, is ErrUnknownMaterial
// and gains none; one whose data key is destroyed is ErrMaterialDestroyed and
// its record stays destroyed; with the key-file escrow gate shut it is
// ErrNotEscrowed. Each is refused before any wrap when the records show it
// at the call; a data key destroyed after that is refused by the write, its
// wrap counted, as the wrap count allows. A new wrap that does not open to its
// key is ErrMaterialUnavailable and writes no record; under a key file its
// wrap is still counted.
func (p *Provider) RotateDataKey(ctx context.Context, ns entity.NamespaceID) (keys.MaterialID, error) {
	rows, err := p.records.Load(ctx, ns)
	if err != nil {
		return keys.MaterialID{}, fmt.Errorf("provider: load the key records of namespace %s: %w", ns, err)
	}
	if _, err := currentOf(ns, newSet(rows, nil), keys.KindDataKey); err != nil {
		return keys.MaterialID{}, err
	}
	// decision: the escrow gate is read once, before the wrap, and a
	// Reconfigure that shuts it while the write waits on its bucket still
	// commits the key, as CreateKeys does: the gate keeps unescrowed master
	// keys from wrapping, and this wrap was made after the gate was read
	// open. Read it again at the commit if a shut gate must ever stop a wrap
	// already made.
	if err := p.checkEscrow(); err != nil {
		return keys.MaterialID{}, err
	}

	key := make([]byte, keyLen)
	defer clear(key)
	if _, err := io.ReadFull(p.rand, key); err != nil {
		return keys.MaterialID{}, fmt.Errorf("provider: draw a data key for namespace %s: %w", ns, err)
	}
	u, err := uuid.NewRandomFromReader(p.rand)
	if err != nil {
		return keys.MaterialID{}, fmt.Errorf("provider: mint a data key ID for namespace %s: %w", ns, err)
	}
	id := string(u[:])
	wraps, err := p.wrapOpened(ctx, sealIn{aad: wrapAAD(ns[:], keys.KindDataKey, id), key: key})
	if err != nil {
		return keys.MaterialID{}, err
	}
	s, err := parseStoredWrap(wraps[0])
	if err != nil {
		// wrapOpened has just opened this wrap, so only a custody whose
		// wrap and unwrap disagree on the format reaches here.
		return keys.MaterialID{}, fmt.Errorf("provider: the new wrap of namespace %s: %w: %w", ns, keys.ErrMaterialUnavailable, err)
	}
	fp, mk := fingerprint(key), bytes.Clone(s.masterKeyID)
	// decision: the wrap is made once and reused by every pass of the
	// write, with no check at the commit that its master key is still the
	// one wraps are made under: the key file's changes only by a master-key
	// rotation, and the key service's whenever it rotates in place (RFC 5
	// Appendix B.1). Once a rotation runs beside this, a key wrapped under
	// the old master key may commit after the re-wrap passed its namespace,
	// and the next rotation re-wraps it. Check the wrap's master key ID at
	// the commit once a re-wrap can run beside a rotation.

	err = p.write(ctx, ns, func(rows []Row) ([]Row, error) {
		cur, err := currentOf(ns, newSet(rows, nil), keys.KindDataKey)
		if err != nil {
			return nil, err
		}
		rec, err := decodeKeyRecord(cur.row.Record)
		if err != nil {
			return nil, fmt.Errorf("provider: data key %x of namespace %s: %w: %w", cur.row.ID, ns, keys.ErrMaterialUnavailable, err)
		}
		// Both records are stamped when this pass computes its change, so the
		// new key is current from when the old one stops being. The stamps are
		// in the keys object's bytes, which the put must match, so they run
		// ahead of the commit by as long as the bucket refuses the put.
		now := p.now().UnixNano() // one reading, so the two stamps cannot invert
		rec.since = now
		fresh := Row{Kind: keys.KindDataKey, ID: id, State: stateCurrent, Record: keyRecord{fingerprint: fp, since: now, masterKeyID: mk, key: wraps[0]}.encode()}
		return []Row{{Kind: keys.KindDataKey, ID: cur.row.ID, State: stateRetired, Record: rec.encode()}, fresh}, nil
	})
	if err != nil {
		return keys.MaterialID{}, err
	}
	return keys.MaterialID{Namespace: ns, Kind: keys.KindDataKey, ID: id, Fingerprint: fp}, nil
}
