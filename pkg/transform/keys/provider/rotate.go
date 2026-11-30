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

// stateRetired is a data key a rotation replaced: no longer current, still
// served to decode what it sealed (RFC 5 Appendix B.3).
const stateRetired = "retired"

// RotateDataKey makes a new data key current for ns and the one it replaces
// retired, through the writer, so new pins take a new chain ID while every
// body sealed under the old key still decodes (RFC 5 Appendix B.3). It
// returns the new key's ID. The new key is drawn and wrapped once, raising
// the wrap count once, and a write restarted by another writer keeps it,
// retiring whichever data key is current then. It relocates nothing and
// records no retiring set.
//
// A namespace with no data key, a non-encrypting one, is ErrUnknownMaterial
// and gains none; one whose data key is destroyed is ErrMaterialDestroyed and
// its record stays destroyed; with the key-file escrow gate shut it is
// ErrNotEscrowed, before any wrap.
func (p *Provider) RotateDataKey(ctx context.Context, ns entity.NamespaceID) (keys.MaterialID, error) {
	rows, err := p.records.Load(ctx, ns)
	if err != nil {
		return keys.MaterialID{}, fmt.Errorf("provider: load the key records of namespace %s: %w", ns, err)
	}
	if _, err := currentOf(ns, newSet(rows, nil), keys.KindDataKey); err != nil {
		return keys.MaterialID{}, err
	}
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
	wraps, err := p.wrap(ctx, sealIn{aad: wrapAAD(ns[:], keys.KindDataKey, id), key: key})
	if err != nil {
		return keys.MaterialID{}, err
	}
	s, err := parseStoredWrap(wraps[0])
	if err != nil {
		return keys.MaterialID{}, err
	}
	fp := fingerprint(key)
	fresh := Row{Kind: keys.KindDataKey, ID: id, State: stateCurrent, Record: p.record(fp, bytes.Clone(s.masterKeyID), wraps[0])}

	err = p.write(ctx, ns, func(rows []Row) ([]Row, error) {
		cur, err := currentOf(ns, newSet(rows, nil), keys.KindDataKey)
		if err != nil {
			return nil, err
		}
		rec, err := decodeKeyRecord(cur.row.Record)
		if err != nil {
			return nil, fmt.Errorf("provider: data key %x of namespace %s: %w", cur.row.ID, ns, err)
		}
		rec.since = p.now().UnixNano()
		return []Row{{Kind: keys.KindDataKey, ID: cur.row.ID, State: stateRetired, Record: rec.encode()}, fresh}, nil
	})
	if err != nil {
		return keys.MaterialID{}, err
	}
	return keys.MaterialID{Namespace: ns, Kind: keys.KindDataKey, ID: id, Fingerprint: fp}, nil
}
