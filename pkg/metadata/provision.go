package metadata

import (
	"bytes"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	merrs "github.com/cubbit/dittofs/pkg/metadata/errors"
	"github.com/cubbit/dittofs/pkg/metadata/kv"
	"github.com/cubbit/dittofs/pkg/metadata/kv/codec"
	"github.com/cubbit/dittofs/pkg/metadata/kv/keys"
)

// provisionKey is PV‖source: the source's record, and the prefix of its
// index of the records it manages.
func provisionKey(source string) []byte { return keys.String([]byte{keys.KindPV}, []byte(source)) }

// managedKey is m's row in its source's index, PV‖source‖kind‖name.
func managedKey(kind entity.ResourceKind, m entity.Managed) []byte {
	return keys.String(append(provisionKey(m.Source), byte(kind)), []byte(m.Name))
}

// remark moves the index row of one record, of kind, at key and referenced
// as id, from the mark it had to the one it is written with, in the record's
// transaction. It refuses a mark naming a source without a declaring name,
// or anything without a source, and a declaring name the source already
// gives another record that is still there.
//
// decision: a row's value is the record's reference ID and key, not empty,
// so ManagedBy can name the record, and a namespace, whose declaring name no
// other row holds, can be found at all.
func remark(tx kv.Txn, kind entity.ResourceKind, id, key []byte, was, now entity.Managed) error {
	if now.Source == "" && !now.IsZero() || now.Source != "" && now.Name == "" {
		return merrs.NewInvalidArgumentError("a managed mark names a source and a declaring name, or nothing")
	}
	if was.Source == now.Source && was.Name == now.Name {
		return nil
	}
	if now.Source != "" {
		if err := claimManaged(tx, kind, id, key, now); err != nil {
			return err
		}
	}
	if was.Source == "" {
		return nil
	}
	return tx.Delete(managedKey(kind, was))
}

// claimManaged writes now's index row for the record at key, refusing a
// declaring name the source gives another record that is still there.
func claimManaged(tx kv.Txn, kind entity.ResourceKind, id, key []byte, now entity.Managed) error {
	row := managedKey(kind, now)
	b, ok, err := get(tx, row)
	if err != nil {
		return err
	}
	if ok {
		_, other, err := decodeManagedRow(b)
		if err != nil {
			return err
		}
		if !bytes.Equal(other, key) {
			_, held, err := get(tx, other)
			if err != nil {
				return err
			}
			if held {
				return merrs.NewConflictError("mark record", "source "+now.Source+" already declares "+now.Name+" as another record")
			}
		}
	}
	return tx.Set(row, encodeManagedRow(id, key))
}

// ProvisionSource reads the source's record, tracked.
func (c controlTx) ProvisionSource(name string) (entity.ProvisionSource, bool, error) {
	b, ok, err := get(c.tx, provisionKey(name))
	if err != nil || !ok {
		return entity.ProvisionSource{}, false, err
	}
	p, err := decodeProvisionSource(name, b)
	return p, err == nil, err
}

func (c controlTx) PutProvisionSource(p entity.ProvisionSource) error {
	if p.Name == "" {
		return merrs.NewInvalidArgumentError("a provisioning source needs a name")
	}
	return c.tx.Set(provisionKey(p.Name), encodeProvisionSource(p))
}

// ManagedBy reads the source's index under a guard and returns the records
// its rows name, each read tracked.
//
// decision: a row whose record is gone is dropped here, not by every path
// that deletes a record: a share's removal and a principal's deletion delete
// grants, quotas and settings in batches that never decode them, and a
// namespace, whose ID is never given again, leaves its row to this. The puts
// and the grant, quota and setting deletes, whose keys a write can take
// again, move the row with the mark, and a user, group or share is unmarked
// at its deletion's mark, so none is named while its rows are dropped. The
// ceiling: a key such a batch freed and a later write reused before this ran
// is named as the source's, so a caller reads each record's own mark. Delete
// the row in those batches if a caller ever trusts the index without the
// record. A row holds its record's store key, so a change of that key's
// layout rewrites the rows.
func (c controlTx) ManagedBy(source string) ([]entity.ResourceRef, error) {
	prefix := provisionKey(source)
	if err := c.tx.GuardRange(prefix); err != nil {
		return nil, err
	}
	var rows []kv.KeyValue
	for row, err := range c.tx.Scan(prefix, nil) {
		if err != nil {
			return nil, err
		}
		if len(row.Key) > len(prefix) { // the source's own record is the prefix itself
			rows = append(rows, kv.KeyValue{Key: bytes.Clone(row.Key), Value: bytes.Clone(row.Value)})
		}
	}
	var refs []entity.ResourceRef
	for _, row := range rows {
		id, key, err := decodeManagedRow(row.Value)
		if err != nil {
			return nil, err
		}
		_, ok, err := get(c.tx, key)
		if err != nil {
			return nil, err
		}
		if !ok {
			if err := c.tx.Delete(row.Key); err != nil {
				return nil, err
			}
			continue
		}
		refs = append(refs, entity.ResourceRef{Kind: entity.ResourceKind(row.Key[len(prefix)]), ID: id})
	}
	return refs, nil
}

func encodeProvisionSource(p entity.ProvisionSource) []byte {
	return codec.NewWriter(v1).Uint64(p.Revision).Fixed(p.Hash[:]).Encode()
}

func decodeProvisionSource(name string, b []byte) (entity.ProvisionSource, error) {
	r, err := open(b)
	if err != nil {
		return entity.ProvisionSource{}, err
	}
	p := entity.ProvisionSource{Name: name, Revision: r.Uint64()}
	copy(p.Hash[:], r.Fixed(len(p.Hash)))
	return p, r.Done()
}

// encodeManagedRow is an index row's value: the record's reference ID and
// its key.
func encodeManagedRow(id, key []byte) []byte {
	return codec.NewWriter(v1).Bytes(id).Bytes(key).Encode()
}

func decodeManagedRow(b []byte) (id, key []byte, err error) {
	r, err := open(b)
	if err != nil {
		return nil, nil, err
	}
	id, key = cloneOrNil(r.Bytes()), cloneOrNil(r.Bytes())
	return id, key, r.Done()
}
