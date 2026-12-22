package metadata

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv"
	"github.com/cubbit/dittofs/pkg/metadata/kv/codec"
	"github.com/cubbit/dittofs/pkg/metadata/kv/keys"
)

// idempotencyLife is how long a request's answer is kept for its retries.
const idempotencyLife = 24 * time.Hour

// Write runs fn over the control plane's writes and tracked reads in one
// transaction, then writes meta's audit records and, when meta names a key,
// its idempotency record, so the change and both records commit together or
// none of them does. Before fn, the key's record is read tracked: one with
// the same digest answers *entity.IdempotentReplay with the recorded answer,
// one with another digest entity.ErrIdempotencyMismatch, and fn does not
// run. Two requests that both miss the record conflict on its key, and the
// retried one then finds it.
//
// A conflict reruns the whole transaction, the key's read included, so fn
// keeps no state between attempts; each attempt starts from meta's records
// as they were passed in. An error from fn, entity.ErrGenerationMismatch
// among them, commits nothing and is not retried.
func (c ControlPlane) Write(ctx context.Context, meta entity.WriteMeta, fn func(entity.ControlPlaneTx) error) error {
	audit, more, idem := reset(meta.Audit), resetEach(meta.More), reset(meta.Idempotency)
	return c.s.kv.Update(ctx, func(tx kv.Txn) error {
		audit()
		more()
		idem()
		if i := meta.Idempotency; i != nil {
			if err := replay(tx, *i); err != nil {
				return err
			}
		}
		if err := fn(controlTx{tx: tx, pgen: new(uint64), settingSchema: c.s.settingSchema}); err != nil {
			return err
		}
		if meta.Audit != nil {
			if err := putAudit(tx, meta.Audit); err != nil {
				return err
			}
		}
		if more := meta.More; more != nil {
			for i := range *more {
				if err := putAudit(tx, &(*more)[i]); err != nil {
					return err
				}
			}
		}
		if i := meta.Idempotency; i != nil {
			i.Expires = tx.Now().Add(idempotencyLife)
			if err := tx.Set(idempotencyKey(i.Account, i.Key), encodeIdempotency(*i)); err != nil {
				return err
			}
			return tx.Set(idempotencyExpiryKey(*i), nil)
		}
		return nil
	})
}

// reset returns a function that puts *p back as it is now; a nil p has
// nothing to put back.
func reset[T any](p *T) func() {
	if p == nil {
		return func() {}
	}
	v := *p
	return func() { *p = v }
}

// resetEach returns a function that puts *p back as it is now, each record
// in it included; a nil p has nothing to put back.
func resetEach[T any](p *[]T) func() {
	if p == nil {
		return func() {}
	}
	v := slices.Clone(*p)
	return func() { *p = slices.Clone(v) }
}

// update runs fn as one Write recording nothing: the view's own writes.
func (c ControlPlane) update(ctx context.Context, fn func(entity.ControlPlaneTx) error) error {
	return c.Write(ctx, entity.WriteMeta{}, fn)
}

// updateGen runs fn as update does and returns the generation fn's write
// returned in the attempt that committed.
func (c ControlPlane) updateGen(ctx context.Context, fn func(entity.ControlPlaneTx) (uint64, error)) (uint64, error) {
	var gen uint64
	err := c.update(ctx, func(tx entity.ControlPlaneTx) (err error) {
		gen, err = fn(tx)
		return err
	})
	return gen, err
}

// replay refuses a request whose key its account already used: with the
// answer it was given, or as a mismatch when the digest differs.
//
// decision: a record past its Expires still replays until the expiry sweep
// deletes it, so a key is held for 24 hours plus the sweep's lag. Honouring
// Expires here would let a new request write a record under the same key,
// which the sweep would then delete on reaching the old record's XP row.
//
// decision: the key is read tracked, as the store's contract asks, but no
// test can observe that: the record's Set already conflicts with any
// concurrent write of the key, since the kv contract conflicts blind writes,
// so the tracked read is redundant today. It decides only on a backend that
// stops conflicting blind writes.
func replay(r kv.Reader, i entity.IdempotencyRecord) error {
	b, ok, err := get(r, idempotencyKey(i.Account, i.Key))
	if err != nil || !ok {
		return err
	}
	rec, err := decodeIdempotency(i.Account, i.Key, b)
	if err != nil {
		return err
	}
	if rec.Digest != i.Digest {
		return entity.ErrIdempotencyMismatch
	}
	return &entity.IdempotentReplay{Answer: rec.Answer}
}

// Replay is what Write would answer i before running its function, read
// untracked outside any write: *entity.IdempotentReplay with the recorded
// answer when i's account recorded the same digest under its key,
// entity.ErrIdempotencyMismatch when it recorded another, and nil when the key
// holds no record. A caller checks it before a step it must not repeat; a
// request that misses here may still meet the record inside Write.
func (c ControlPlane) Replay(ctx context.Context, i entity.IdempotencyRecord) error {
	return c.s.kv.View(ctx, func(r kv.Reader) error { return replay(r, i) })
}

func idempotencyKey(account entity.Principal, key string) []byte {
	return keys.String(keys.ID([]byte{keys.KindIK}, account.ID[:]), []byte(key))
}

// expiryKey is a row of the expiry index: at, then the tagged record.
func expiryKey(at time.Time, tag byte, tail []byte) []byte {
	return keys.ID(append(keys.Uint64([]byte{keys.KindXP}, uint64(at.UnixNano())), tag), tail)
}

// idempotencyExpiryKey is the record's row in the expiry index: its expiry,
// then its tag, account and key.
func idempotencyExpiryKey(i entity.IdempotencyRecord) []byte {
	return keys.String(expiryKey(i.Expires, keys.XPIdempotency, i.Account.ID[:]), []byte(i.Key))
}

func encodeIdempotency(i entity.IdempotencyRecord) []byte {
	return putTime(codec.NewWriter(v1).Fixed(i.Digest[:]).Bytes(i.Answer), i.Expires).Encode()
}

func decodeIdempotency(account entity.Principal, key string, b []byte) (entity.IdempotencyRecord, error) {
	r, err := open(b)
	if err != nil {
		return entity.IdempotencyRecord{}, err
	}
	i := entity.IdempotencyRecord{Account: account, Key: key}
	copy(i.Digest[:], r.Fixed(32))
	i.Answer, i.Expires = cloneOrNil(r.Bytes()), readTime(r)
	return i, r.Done()
}

// controlTx is entity.ControlPlaneTx over one transaction; the view's
// methods run their writes through it. The transaction is a named field, not
// embedded, so a caller holding a ControlPlaneTx cannot assert it back to a
// kv.Txn and write rows no method checks. pgen is the principals generation
// the transaction raised, zero until it raises one.
type controlTx struct {
	tx   kv.Txn
	pgen *uint64

	settingSchema uint32 // the newest settings schema PutSetting writes
}

var _ entity.ControlPlaneTx = controlTx{}

// principals raises the principals generation for this transaction, once.
func (c controlTx) principals() (uint64, error) { return raisePrincipals(c.tx, c.pgen) }

func (c controlTx) Setting(scope entity.SettingScope, key string) (entity.Setting, bool, error) {
	return settingIn(c.tx, scope, key)
}

func (c controlTx) User(p entity.Principal) (entity.User, bool, error) {
	u, ok, err := userIn(c.tx, p)
	if err != nil || !ok {
		return entity.User{}, false, err
	}
	u.Primary, err = primaryIn(c.tx, u)
	return u, err == nil, err
}

func (c controlTx) Group(p entity.Principal) (entity.Group, bool, error) { return groupIn(c.tx, p) }

func (c controlTx) Grant(share entity.ShareID, p entity.Principal) (entity.ShareGrant, bool, error) {
	return grantIn(c.tx, share, p.ID)
}

func (c controlTx) Member(m entity.Membership) (bool, error) {
	_, ok, err := get(c.tx, memberKey(m.Group.ID, m.Member.ID))
	return ok, err
}

func (c controlTx) Netgroup(name string) (entity.Netgroup, bool, error) {
	g, err := netgroupIn(c.tx, name)
	return g, err == nil && g.Version != 0, err
}

func (c controlTx) Quota(share entity.ShareID, p entity.Principal) (entity.Quota, bool, error) {
	return quotaIn(c.tx, share, QuotaTarget{Principal: p})
}

// ShareLive reads the share's state row once, tracked: false when there is
// none, true for an enabled or quiesced share, ErrStale for any other state.
//
// decision: the states that pass are listed, so a state this binary does not
// know is refused as ShareState.Gate refuses it, not admitted as liveShare,
// which names only the removing and retired ones, would. A quiesced share
// passes: Gate would delay it, but a setting write is not held by it.
func (c controlTx) ShareLive(id entity.ShareID) (bool, error) {
	b, ok, err := get(c.tx, shareKey(id, keys.SSt))
	if err != nil || !ok {
		return false, err
	}

	st, err := decodeState(b)
	if err != nil {
		return false, err
	}

	if st.State != entity.ShareEnabled && st.State != entity.ShareQuiesced {
		return false, entity.ErrStale
	}

	return true, nil
}

func (c controlTx) Share(id entity.ShareID) (entity.Share, bool, error) {
	s, err := shareIn(c.tx, id)
	if errors.Is(err, kv.ErrNotFound) {
		return entity.Share{}, false, nil
	}
	return s, err == nil, err
}

func (c controlTx) EnabledAdmins() (int, error) {
	prefix := []byte{keys.KindUA}
	if err := c.tx.GuardRange(prefix); err != nil {
		return 0, err
	}
	n := 0
	for _, err := range c.tx.Scan(prefix, nil) {
		if err != nil {
			return 0, err
		}
		n++
	}
	return n, nil
}

func (c controlTx) IDHighWater() (uid, gid uint32, err error) {
	u, err := counterIn(c.tx, idKey(idUID))
	if err != nil {
		return 0, 0, err
	}
	g, err := counterIn(c.tx, idKey(idGID))
	if err != nil {
		return 0, 0, err
	}
	// draw raises each counter only to an ID inside a uint32 range.
	return uint32(u), uint32(g), nil
}

func (c controlTx) Installation() (entity.Installation, error) {
	b, err := c.tx.Get(installationKey)
	if err != nil {
		return entity.Installation{}, err
	}
	return decodeInstallation(b)
}

// setInstallation rewrites the installation record with change applied to
// it, read tracked in the same transaction.
func (c controlTx) setInstallation(change func(*entity.Installation)) error {
	in, err := c.Installation()
	if err != nil {
		return err
	}
	change(&in)
	return c.tx.Set(installationKey, encodeInstallation(in))
}

func (c controlTx) SetNTLMOff(gen uint64) error {
	return c.setInstallation(func(in *entity.Installation) {
		in.NTLMOff.Off, in.NTLMOff.Deleted = gen, entity.OperationID{}
	})
}

func (c controlTx) SetNTHashDeleted(op entity.OperationID) error {
	return c.setInstallation(func(in *entity.Installation) { in.NTLMOff.Deleted = op })
}

func (c controlTx) SetMachineJoin(j entity.MachineJoin) error {
	if _, err := raiseCfgGen(c.tx); err != nil {
		return err
	}
	return c.setInstallation(func(in *entity.Installation) { in.Join = j })
}

func (c controlTx) SetMachinePassword(ref entity.SecretRef) error {
	return c.setInstallation(func(in *entity.Installation) { in.MachinePassword = ref })
}

func (c controlTx) SetSigningKey(ref entity.SecretRef) error {
	return c.setInstallation(func(in *entity.Installation) { in.SigningKey = ref })
}

func (c controlTx) SetIDMapDomainSID(sid string) error {
	in, err := c.Installation()
	if err != nil || in.IDMap.DomainSID == sid {
		return err
	}
	in.IDMap = entity.IDMap{DomainSID: sid}
	return c.tx.Set(installationKey, encodeInstallation(in))
}

// raisePastTable raises each k of past in IDMap.PastTable to its RID when
// that is higher, writing only when one rises.
func (c controlTx) raisePastTable(past map[uint32]uint32) error {
	if len(past) == 0 {
		return nil
	}
	in, err := c.Installation()
	if err != nil {
		return err
	}
	raised := false
	for k, rid := range past {
		if old, ok := in.IDMap.PastTable[k]; !ok || rid > old {
			if in.IDMap.PastTable == nil {
				in.IDMap.PastTable = map[uint32]uint32{}
			}
			in.IDMap.PastTable[k], raised = rid, true
		}
	}
	if !raised {
		return nil
	}
	return c.tx.Set(installationKey, encodeInstallation(in))
}

func (c controlTx) Now() time.Time { return c.tx.Now() }
