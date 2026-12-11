package provider

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"

	"github.com/google/uuid"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/transform/keys"
)

// kindExportKey is the export key's kind (RFC 5 Appendix B.2), which no
// consumer outside the provider names.
const kindExportKey = "export-key"

// firstExportGeneration is a namespace's first export key's generation.
const firstExportGeneration uint64 = 1

// ErrOtherKeys is a CreateKeys refused because its namespace already holds
// key records of other kinds than encrypts asks for: a caller's error, never
// worth a retry.
var ErrOtherKeys = errors.New("provider: namespace already holds keys of other kinds")

// CreateKeys gives ns its keys at creation (RFC 5 Appendix B.2): a chunk-ID
// key and an export key of generation 1, and, when encrypts, a data key and a
// chunking key, each 32 bytes from Deps.Rand under a minted ID, written
// current through the writer, so they are served only once the namespace's
// keys object holds them. Under a key file, an encrypting namespace's keys,
// and once any namespace of the configuration encrypts any namespace's, are
// refused with ErrNotEscrowed, before any wrap, until the master key's escrow
// check has passed. A new wrap that does not open to its key is
// ErrMaterialUnavailable and writes no record; under a key file every new wrap
// is still counted.
//
// The writer retries a bucket that refuses its put up to Deps.WriteRetries
// times or until ctx ends, so the caller bounds ctx, holds no metadata
// transaction across the call, and has made the namespace's remote store
// reachable through Deps.KeysObjects.
//
// It is idempotent: a namespace that already holds key records keeps them and
// CreateKeys writes nothing, returning nil when they are of the kinds encrypts
// asks for and ErrOtherKeys otherwise. That is decided from the records first,
// before the escrow gate and any draw or wrap, so a repeat needs no open gate
// and spends no wraps. Keys and IDs are drawn next, then every wrap is made,
// all before the records are written; under a key file the wrap count is
// first raised once by the number of wrapped keys, so only a creation that
// fails, is given up or loses a race overcounts, and no wrap is in use
// without its committed record.
func (p *Provider) CreateKeys(ctx context.Context, ns entity.NamespaceID, encrypts bool) error {
	if err := p.refuseClosed(); err != nil {
		return err
	}
	kinds := []string{keys.KindChunkIDKey, kindExportKey}
	if encrypts {
		kinds = append(kinds, keys.KindDataKey, keys.KindChunkingKey)
	}

	existing, err := p.loadRecords(ctx, ns)
	if err != nil {
		return err
	}
	if len(existing) > 0 {
		return holds(ns, existing, kinds, encrypts)
	}
	mk, err := p.wrapGate(encrypts)
	if err != nil {
		return err
	}

	made := make([][]byte, len(kinds))
	defer func() {
		for _, key := range made {
			clear(key)
		}
	}()
	rows := make([]Row, len(kinds))
	var seals []sealIn
	for i, kind := range kinds {
		made[i] = make([]byte, 32)
		if _, err := io.ReadFull(p.rand, made[i]); err != nil {
			return fmt.Errorf("provider: draw a %s for namespace %s: %w", kind, ns, err)
		}
		u, err := uuid.NewRandomFromReader(p.rand)
		if err != nil {
			return fmt.Errorf("provider: mint a %s ID for namespace %s: %w", kind, ns, err)
		}
		id := u[:]
		if kind == kindExportKey {
			id = append(binary.BigEndian.AppendUint64(nil, firstExportGeneration), u[:]...)
		}
		rows[i] = Row{Kind: kind, ID: string(id), State: stateCurrent}

		// decision: a non-encrypting namespace's chunk-ID key is held in the
		// clear, with no master key ID (RFC 5 Appendix B.2): its bodies are
		// plaintext, so a keyed ID hides nothing from a bucket reader, and a
		// wrap would only add a way to lose every chunk's identity with the
		// host. Wrap it if a non-encrypting namespace's chunk IDs must ever
		// stop telling a bucket reader which chunks hold equal content.
		if kind == keys.KindChunkIDKey && !encrypts {
			rows[i].Record = p.record(fingerprint(made[i]), nil, made[i])
			continue
		}
		seals = append(seals, sealIn{aad: wrapAAD(ns[:], kind, rows[i].ID), key: made[i]})
	}

	wraps, err := p.wrapOpened(ctx, mk, seals...)
	if err != nil {
		return err
	}
	w := 0
	for i := range rows {
		if rows[i].Record == nil {
			// The record names the master key its wrap was made under, which
			// a key service reads at each wrap and may retarget between two.
			s, err := parseStoredWrap(wraps[w])
			if err != nil {
				// As RotateDataKey: wrapOpened has just opened this wrap.
				return fmt.Errorf("provider: a new wrap of namespace %s: %w: %w", ns, keys.ErrMaterialUnavailable, err)
			}
			rows[i].Record = p.record(fingerprint(made[i]), bytes.Clone(s.masterKeyID), wraps[w])
			w++
		}
	}

	if p.beforeCreate != nil {
		p.beforeCreate()
	}
	err = p.write(ctx, ns, func(existing []Row) ([]Row, error) {
		if len(existing) == 0 {
			return rows, nil
		}
		if err := holds(ns, existing, kinds, encrypts); err != nil {
			return nil, err
		}
		return nil, errCreated
	})
	// A creation that raced this one and committed first is answered as a
	// repeat is, without reading the bucket. So if this creation's own put
	// timed out and then landed after the winner's read-back, its object,
	// never committed, stays in the bucket in place of the winner's until a
	// later key write of ns, such as a rotation, repairs it, logging it at
	// Error as an object it cannot authenticate.
	if errors.Is(err, errCreated) {
		return nil
	}
	return err
}

// errCreated ends CreateKeys' write when another creation committed the
// namespace's keys first.
var errCreated = errors.New("provider: the namespace's keys were created meanwhile")

// holds answers a creation of ns asking for kinds when ns already holds the
// key records existing: nil when they are of those kinds, ErrOtherKeys
// otherwise.
//
// decision: a namespace that already holds key records keeps them, so a
// chunk-ID key is never replaced; a repeated creation asking for the kinds it
// holds succeeds, and one asking for others, as a namespace created
// non-encrypting and then asked to encrypt, is refused rather than reported
// created without the keys it asked for. Withdraw the refusal if a namespace
// may ever gain encryption after creation, by adding its data and chunking
// keys here.
func holds(ns entity.NamespaceID, existing []Row, kinds []string, encrypts bool) error {
	held := make(map[string]bool, len(kinds))
	for _, row := range existing {
		// Any kind refuses, even one not asked for: see currentOf's decision.
		if !servable(row.Kind, row.State) {
			return fmt.Errorf("provider: namespace %s holds a %s in state %q: %w", ns, row.Kind, row.State, keys.ErrMaterialUnavailable)
		}
		held[row.Kind] = true
	}
	for _, kind := range kinds {
		if !held[kind] {
			return fmt.Errorf("%w: namespace %s holds keys without a %s; a namespace's keys are given only at its creation", ErrOtherKeys, ns, kind)
		}
		delete(held, kind)
	}
	for kind := range held {
		return fmt.Errorf("%w: namespace %s holds a %s, which a namespace created with encrypts %v has not", ErrOtherKeys, ns, kind, encrypts)
	}
	return nil
}
