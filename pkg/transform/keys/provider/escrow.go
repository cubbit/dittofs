package provider

import (
	"bytes"
	"context"
	"crypto/hmac"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"

	"github.com/google/uuid"

	"github.com/cubbit/dittofs/internal/keyfile"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/transform/keys"
)

// kindEscrowCheck is the kind in an escrow check's test-record AAD.
const kindEscrowCheck = "escrow-check"

// setConfig makes cfg the provider's configuration, keeping its own copy of
// the escrow passes so the caller's slice can change after, and the proof a
// pass needs under cfg's passphrase; key is the key-file master key, nil over
// a key service, whose gate needs no pass.
func (p *Provider) setConfig(cfg Config, key []byte) {
	cfg.Escrowed = slices.Clone(cfg.Escrowed)
	c := &config{Config: cfg}
	if p.kf != nil {
		c.cur = p.kf.current()
		c.proof = escrowProof(key, c.cur.id, cfg.Passphrase)
	}
	p.cfg.Store(c)
}

// VerifyEscrow checks copy, an off-host copy of a key file handed back by the
// operator (RFC 5 Appendix B.2): it opens the copy with the configured
// passphrase, finds the held master key of the copy's ID, the key file's or a
// retired key file's, and compares the copy's fingerprint with it, then wraps a
// fresh test record under that held key and unwraps it with the copy's key
// under the copy's ID. On a pass it returns the ID, the fingerprint and the
// pass's proof; a copy that fails any step is ErrNotEscrowed, naming the master
// key. The test record's wrap raises the master key's wrap count by one, and
// only a copy whose ID and fingerprint match spends it. The check proves the
// operator holds the key's bytes, not where the copy is kept.
//
// decision: VerifyEscrow records nothing and opens no gate. The pass is kept by
// the store configuration, which hands it back through Config.Escrowed at New
// or Reconfigure, so only a committed pass opens the gate and a pass survives a
// restart; RFC 16 has no row for it. Withdraw this split if RFC 16 gains a row
// the provider writes itself.
func (p *Provider) VerifyEscrow(ctx context.Context, copy []byte) (Escrow, error) {
	if err := p.refuseClosed(); err != nil {
		return Escrow{}, err
	}
	if p.kf == nil {
		return Escrow{}, errors.New("provider: a key-service master key lives off the host and has no key file to escrow")
	}
	// One config is read, so the key a failure names and the passphrase the
	// copy opens under are of one Reconfigure.
	cfg := p.cfg.Load()
	if cfg.cur == nil {
		return Escrow{}, fmt.Errorf("%w: no master key configured", keys.ErrNotEscrowed)
	}
	// named is the master key a failure names: the key file's until the
	// copy is found to hold one of the held keys, then that key.
	named := cfg.cur.id
	notEscrowed := func(why error) error {
		return fmt.Errorf("%w: master key %x: %w", keys.ErrNotEscrowed, named, why)
	}

	passphrase := cfg.Passphrase
	// decision: a copy whose recorded cost is no held key file's is refused
	// before its KDF runs, so the copy's bytes never choose what a check
	// costs; once opened, its cost must be the very file's whose key it
	// holds. An escrow copy is the key file's bytes, so it records the same
	// cost; a copy re-protected at another cost is refused, and the operator
	// hands back the file as it is. Withdraw it if escrow ever accepts a copy
	// in another form, and cap the cost on this path instead. The bound is
	// per call: concurrent checks each run one KDF at that cost, so a caller
	// that exposes VerifyEscrow bounds how many run at once.
	cost, err := keyfile.CostOf(copy)
	if err != nil {
		return Escrow{}, notEscrowed(fmt.Errorf("the copy does not open: %w", err))
	}
	if !slices.ContainsFunc(slices.Collect(maps.Values(p.kf.keys.Load().held)), func(k *fileKey) bool { return k.cost == cost }) {
		return Escrow{}, notEscrowed(errors.New("the copy's KDF cost is not the key file's, nor a retired key file's"))
	}
	id, key, err := keyfile.Open(copy, passphrase)
	if err != nil {
		return Escrow{}, notEscrowed(fmt.Errorf("the copy does not open: %w", err))
	}
	defer clear(key)
	copyID, err := parseMasterKeyID(id)
	if err != nil {
		return Escrow{}, notEscrowed(fmt.Errorf("the copy: %w", err))
	}
	held, ok := p.kf.held(copyID[:])
	if !ok {
		return Escrow{}, notEscrowed(fmt.Errorf("the copy holds master key %x, which no held key file holds", copyID))
	}
	named = copyID
	if held.cost != cost {
		return Escrow{}, notEscrowed(fmt.Errorf("the copy's KDF cost is not the key file's that holds its key, %s", held.file))
	}
	if fp := fingerprint(key); !hmac.Equal(fp[:], held.fp[:]) {
		return Escrow{}, notEscrowed(errors.New("the copy's fingerprint is not the master key's"))
	}
	// copied holds only the copy's key, for the test record's unwrap.
	fk, err := newFileKey(copyID, key, "")
	if err != nil {
		return Escrow{}, notEscrowed(fmt.Errorf("the copy: %w", err))
	}
	copied := &fileCustody{}
	copied.keys.Store(&keySet{cur: fk, held: map[[16]byte]*fileKey{copyID: fk}})

	testKey := make([]byte, 32)
	defer clear(testKey)
	if _, err := io.ReadFull(p.rand, testKey); err != nil {
		return Escrow{}, fmt.Errorf("provider: draw an escrow test key: %w", err)
	}
	checkID, err := uuid.NewRandomFromReader(p.rand)
	if err != nil {
		return Escrow{}, fmt.Errorf("provider: mint an escrow check ID: %w", err)
	}
	aad := wrapAAD(nil, kindEscrowCheck, string(checkID[:]))
	// decision: the test record is wrapped under held, the key being checked,
	// through wrapUnder and not wrapGate, though no wrap of any kind may be
	// made under a key whose escrow check has not passed while a namespace
	// encrypts. The check is what passes that gate, so routing it through the
	// gate would mean no key could ever be escrowed. The exception is worth
	// only this one record: it lives in no key record, wraps a random key
	// that is cleared on return, and protects no data. Withdraw it if a test
	// record is ever stored or reused, or if the check can pass without a
	// wrap under the checked key.
	stored, err := p.kf.wrapUnder(ctx, held, sealIn{aad: aad, key: testKey})
	if err != nil {
		return Escrow{}, err
	}

	// The unwrap is RFC 5's test-record check of the copy's key bytes, beside
	// the fingerprint compared above.
	got, err := copied.unwrap(ctx, stored[0], aad)
	if err != nil {
		return Escrow{}, notEscrowed(fmt.Errorf("the copy does not unwrap the test record: %w", err))
	}
	clear(got)

	return Escrow{MasterKeyID: id, Fingerprint: held.fp, Proof: escrowProof(key, copyID, passphrase)}, nil
}

// escrowed is the escrow gate: nil when a pass naming the master key's ID
// and fingerprint, with the proof under the current passphrase, is in the
// Config last given to New or Reconfigure, and ErrNotEscrowed naming the key
// otherwise. A pass made under an older passphrase opens nothing, since the
// copy it vouches for no longer opens.
// A key-service master key lives off the host and passes it (RFC 5 Appendix
// B.2).
//
// On a pass it returns the key-file master key it judged, nil over a key
// service. A key file with no configuration yet has no key, and passes none.
func (p *Provider) escrowed() (*fileKey, error) {
	if p.kf == nil {
		return nil, nil
	}
	cfg := p.cfg.Load()
	cur := cfg.cur
	if cur == nil {
		return nil, fmt.Errorf("%w: no master key configured", keys.ErrNotEscrowed)
	}
	// ValidateConfig admits only a UUID's canonical text, so text compares.
	id := uuid.UUID(cur.id).String()
	for _, e := range cfg.Escrowed {
		if e.MasterKeyID == id && e.Fingerprint == cur.fp && hmac.Equal(e.Proof[:], cfg.proof[:]) {
			return cur, nil
		}
	}
	return nil, fmt.Errorf("%w: master key %x has no passed escrow check", keys.ErrNotEscrowed, cur.id)
}

// wrapGate is the escrow gate on every wrap under a key-file master key: shut,
// it refuses with ErrNotEscrowed, naming the key, a wrap for an encrypting
// namespace, and any wrap at all once a namespace of the configuration holds
// a data key.
//
// decision: the gate shuts on a namespace's encrypting: until one holds a
// data key, a key file's loss strands nothing a bucket reader could not read,
// and a wrap needs no escrowed copy. The provider learns a namespace encrypts
// from New's walk of every namespace of the configuration, and from every
// load and commit of its records since. Catalog backups join the gate with the
// backup locations; withdraw the exemption then.
//
// It returns the key-file master key it judged, under which the caller wraps
// through wrapWith, nil over a key service.
func (p *Provider) wrapGate(encrypts bool) (*fileKey, error) {
	if !encrypts && !p.encrypting.Load() {
		cur := p.cfg.Load().cur
		if p.kf != nil && cur == nil {
			return nil, fmt.Errorf("%w: no master key configured", keys.ErrNotEscrowed)
		}
		return cur, nil
	}
	return p.escrowed()
}

// Reconfigure takes a changed configuration without a restart: it checks
// cfg's shape and, over a key file, reads the key file and every retired key
// file cfg names, and replaces the held keys, the passphrase and the escrow
// passes, a pass made under an old passphrase no longer opening the gate. It
// refuses, changing nothing, a file that cannot be read or holds a storage
// key, a master key held now that a file holds other bytes under, and a key
// dropped while a key record of the configuration's namespaces names it,
// naming the file it was read from. Over a key service it takes the new way
// to reach the server, refusing a new client whose primary-version read
// fails, and an unchanged one is taken without a call. Calls take effect in
// the order they return, so the caller makes them in its commits' order.
func (p *Provider) Reconfigure(ctx context.Context, cfg Config) error {
	if err := p.refuseClosed(); err != nil {
		return err
	}
	if err := ValidateConfig(cfg); err != nil {
		return err
	}
	if ks, ok := p.custody.(*keyService); ok {
		if cfg.KeyFile != "" {
			return errors.New("provider: a key-service master key cannot move to a key file; a rotation changes master key")
		}
		if err := ks.reconfigure(ctx, cfg.KMIP); err != nil {
			return err
		}
		p.setConfig(cfg, nil)
		return nil
	}
	if cfg.KMIP.Endpoint != "" {
		return errors.New("provider: a key-file master key cannot move to a key service; a rotation changes master key")
	}
	set, key, err := openKeys(cfg, p.kf.storage)
	if err != nil {
		return err
	}
	defer clear(key)
	// The commit lock is taken before the held keys are read, so a
	// Reconfigure between that read and the walk cannot add a key whose
	// records the walk then misses.
	p.cache.updateMu.Lock()
	defer p.cache.updateMu.Unlock()
	var dropped []*fileKey
	for id, old := range p.kf.keys.Load().held {
		k, ok := set.held[id]
		switch {
		case !ok:
			dropped = append(dropped, old)
		case k.fp != old.fp:
			return fmt.Errorf("provider: key file %s holds other bytes under master key %x, whose fingerprint they do not match; a rotation changes master key", k.file, id)
		}
	}
	// The walk and the swap hold the provider's commit lock, so no record
	// commits between the walk passing its namespace and the swap: a commit
	// before the walk is seen by it, and one after the swap is refused by
	// commit when its new wrap names a key no longer held.
	//
	// decision: the lock and newWrapsHeld's commit-time refusal judge only
	// this provider's held keys, so a second provider over the same
	// configuration still holds a dropped key and can commit a wrap under it
	// mid-walk. It holds while one provider serves one configuration; share
	// the keys being dropped across instances when that stops being true.
	//
	// ponytail: holds every key-record commit of the process for the whole
	// walk when a drop is asked. Mark the keys being dropped and refuse only
	// the commits naming them once a drop's walk shows in a profile.
	if err := p.stillWrapping(ctx, dropped); err != nil {
		return err
	}

	// decision: the held keys are stored before the config, so a wrap judged
	// between the two is judged by the old config and made under its key,
	// which the new held keys either still hold or, dropped, make newWrapsHeld
	// refuse at the commit: the window fails closed. Swap the order only with
	// a check that keeps a new config's key from being judged before the held
	// keys that open its wraps are in place.
	p.kf.keys.Store(set)
	p.setConfig(cfg, key)
	return nil
}

// stillWrapping refuses dropped, master keys a Reconfigure would stop
// holding, while a key record of a namespace of the configuration names one,
// naming the file the key was read from. A destroyed record and a clear key
// pin no key, as neither holds a wrap to open, the same test a rotation's
// stale applies.
//
// decision: only the key records of the configuration's namespaces pin a
// key. A salvage key's wrap and a retained export's wraps, kept with the
// export and in no key record, do not, so dropping the key file that made
// them strands that export's keys. It holds while exports are rare operator
// steps that name the key file they need; refuse such a drop once the
// provider can list the export wraps it made. Another configuration's live
// namespaces, which the walk does not reach, do not pin a key either: a drop
// across configurations strands their wraps without a word.
func (p *Provider) stillWrapping(ctx context.Context, dropped []*fileKey) error {
	if len(dropped) == 0 {
		return nil
	}
	return p.walk(ctx, func(ns entity.NamespaceID, rows []Row, _ bool, _ error) error {
		for _, row := range rows {
			rec, live, err := liveWrap(ns, row)
			if err != nil {
				return err
			}
			if !live {
				continue
			}
			for _, k := range dropped {
				if bytes.Equal(rec.masterKeyID, k.id[:]) {
					return fmt.Errorf("provider: key file %s cannot be dropped: master key %x still wraps %s %x of namespace %s", k.file, k.id, row.Kind, row.ID, ns)
				}
			}
		}
		return nil
	})
}
