package provider

import (
	"context"
	"crypto/hmac"
	"errors"
	"fmt"
	"io"
	"slices"

	"github.com/google/uuid"

	"github.com/cubbit/dittofs/internal/keyfile"
	"github.com/cubbit/dittofs/pkg/transform/keys"
)

// kindEscrowCheck is the kind in an escrow check's test-record AAD.
const kindEscrowCheck = "escrow-check"

// setConfig makes cfg the provider's configuration, keeping its own copy of
// the escrow passes so the caller's slice can change after, and the proof a
// pass needs under cfg's passphrase; key is the key-file master key, nil over
// a key service, whose gate needs no pass, and cost the key file's cost,
// which an escrow copy must match.
func (p *Provider) setConfig(cfg Config, key []byte, cost keyfile.Cost) {
	cfg.Escrowed = slices.Clone(cfg.Escrowed)
	c := &config{Config: cfg, cost: cost}
	if p.kf != nil {
		c.proof = escrowProof(key, p.kf.masterKeyID, cfg.Passphrase)
	}
	p.cfg.Store(c)
}

// VerifyEscrow checks copy, an off-host copy of the master key's file handed
// back by the operator (RFC 5 Appendix B.2): it refuses a copy whose recorded
// KDF cost is not the key file's, opens the copy with the configured
// passphrase, compares the copy's ID and fingerprint with the
// master key's, then wraps a fresh test record under the master key it holds
// and unwraps it with the copy's key under the copy's ID. On a pass it returns
// the ID, the fingerprint and the pass's proof; a copy that fails any step is
// ErrNotEscrowed, naming the master key. The test record's wrap raises the
// master key's wrap count by one, and only a copy whose ID and fingerprint
// match spends it. The check proves the operator holds the key's bytes, not
// where the copy is kept.
//
// decision: VerifyEscrow records nothing and opens no gate. The pass is kept
// by the store configuration, which hands it back through Config.Escrowed at
// New or Reconfigure, so only a committed pass opens the gate and a pass
// survives a restart; RFC 16 has no row for it. Withdraw this split if RFC 16
// gains a row the provider writes itself.
func (p *Provider) VerifyEscrow(ctx context.Context, copy []byte) (Escrow, error) {
	if p.kf == nil {
		return Escrow{}, errors.New("provider: a key-service master key lives off the host and has no key file to escrow")
	}
	notEscrowed := func(why error) error {
		return fmt.Errorf("%w: master key %x: %w", keys.ErrNotEscrowed, p.kf.masterKeyID, why)
	}

	cfg := p.cfg.Load()
	passphrase := cfg.Passphrase
	// decision: a copy whose recorded cost is not the key file's is refused
	// before its KDF runs, so the copy's bytes never choose what a check
	// costs. An escrow copy is the key file's bytes, so it records the same
	// cost; a copy re-protected at another cost is refused, and the operator
	// hands back the file as it is. Withdraw it if escrow ever accepts a copy
	// in another form, and cap the cost on this path instead. The bound is
	// per call: concurrent checks each run one KDF at that cost, so a caller
	// that exposes VerifyEscrow bounds how many run at once.
	cost, err := keyfile.CostOf(copy)
	if err != nil {
		return Escrow{}, notEscrowed(fmt.Errorf("the copy does not open: %w", err))
	}
	if cost != cfg.cost {
		return Escrow{}, notEscrowed(errors.New("the copy's KDF cost is not the key file's"))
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
	if copyID != p.kf.masterKeyID {
		return Escrow{}, notEscrowed(fmt.Errorf("the copy holds master key %x", copyID))
	}
	// copied serves only its unwrap and its fingerprint; it never walks, so
	// its zero Store is never read.
	copied, err := build(copyID, key, Deps{})
	if err != nil {
		return Escrow{}, notEscrowed(fmt.Errorf("the copy: %w", err))
	}
	if copied.kf.masterKeyFP != p.kf.masterKeyFP {
		return Escrow{}, notEscrowed(errors.New("the copy's fingerprint is not the master key's"))
	}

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
	stored, err := p.wrap(ctx, sealIn{aad: aad, key: testKey})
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

	return Escrow{MasterKeyID: id, Fingerprint: copied.kf.masterKeyFP, Proof: escrowProof(key, copyID, passphrase)}, nil
}

// checkEscrow is the escrow gate: nil when a pass naming the master key's ID
// and fingerprint, with the proof under the current passphrase, is in the
// Config last given to New or Reconfigure, and ErrNotEscrowed naming the key
// otherwise. A pass made under an older passphrase opens nothing, since the
// copy it vouches for no longer opens.
// A key-service master key lives off the host and passes it (RFC 5 Appendix
// B.2).
func (p *Provider) checkEscrow() error {
	if p.kf == nil {
		return nil
	}
	// ValidateConfig admits only a UUID's canonical text, so text compares.
	id := uuid.UUID(p.kf.masterKeyID).String()
	cfg := p.cfg.Load()
	for _, e := range cfg.Escrowed {
		if e.MasterKeyID == id && e.Fingerprint == p.kf.masterKeyFP && hmac.Equal(e.Proof[:], cfg.proof[:]) {
			return nil
		}
	}
	return fmt.Errorf("%w: master key %x has no passed escrow check", keys.ErrNotEscrowed, p.kf.masterKeyID)
}

// Reconfigure takes a changed configuration without a restart: it checks
// cfg's shape and, over a key file, reads the key file cfg names and replaces
// the passphrase and the escrow passes, a pass made under an old passphrase no
// longer opening the gate; a key file holding another master key is refused,
// naming both IDs. Over a key service it takes the new way to reach the
// server, refusing a new client whose primary-version read fails, and an
// unchanged one is taken without a call. A refused call changes nothing.
// Calls take effect in
// the order they return, so the caller makes them in its commits' order.
//
// decision: Reconfigure never changes the master key. Every key record is
// wrapped under the one the provider holds, so a swap here would leave them
// under a key it no longer has; a master-key rotation, which re-wraps them,
// is the one path to another. Withdraw the refusal only for that rotation.
func (p *Provider) Reconfigure(ctx context.Context, cfg Config) error {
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
		p.setConfig(cfg, nil, keyfile.Cost{})
		return nil
	}
	if cfg.KMIP.Endpoint != "" {
		return errors.New("provider: a key-file master key cannot move to a key service; a rotation changes master key")
	}
	_, masterKeyID, key, cost, err := openKeyFile(cfg)
	if err != nil {
		return err
	}
	defer clear(key)
	switch {
	case masterKeyID != p.kf.masterKeyID:
		return fmt.Errorf("provider: key file %s holds master key %x, not %x, the one the key records are wrapped under; a rotation changes master key", cfg.KeyFile, masterKeyID, p.kf.masterKeyID)
	case fingerprint(key) != p.kf.masterKeyFP:
		return fmt.Errorf("provider: key file %s holds other bytes under master key %x, whose fingerprint they do not match; a rotation changes master key", cfg.KeyFile, p.kf.masterKeyID)
	}

	p.setConfig(cfg, key, cost)
	return nil
}
