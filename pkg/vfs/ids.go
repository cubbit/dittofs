package vfs

import (
	"encoding/binary"
	"fmt"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
)

// The codecs of every name of state a client presents back. Each is a pure
// function shared by every adapter: decoding never touches the store, refuses
// only malformed bytes, and leaves stale against bad to the service, when the
// decoded value is used. Encoding refuses, with ErrInvalid, a value whose
// fields do not fit, rather than spell another one. A Handle needs none, being
// opaque, and a ClientID, a Cursor and an SMB lease key are carried on the
// wire as they are.

// openIDBits is the width of an OpenID: the store issues every one below
// 2^40, so with a shard below entity.ShardLimit it fills the persistent half
// of an SMB FileId.
const openIDBits = 40

// instanceBits is how many low bits of a grace instance a stateid carries.
const instanceBits = 5

// typeBits is how many low bits of a stateid other's byte 0 hold its type,
// the grace instance's bits above them.
const typeBits = 3

// tokenAt is where a stateid other's token starts, past the type byte and the
// shard's three bytes.
const tokenAt = 4

// EncodeStateID spells r as an NFSv4 stateid's seqid and other: the seqid is
// r.Seq; byte 0 of other holds the type in its low 3 bits and the grace
// instance's low 5 bits in its high 5, bytes 1-3 the shard, big-endian, and
// bytes 4-11 the token, big-endian. The zero StateRef is the anonymous
// stateid, all zeros. A type no stateid names, a shard at or past
// entity.ShardLimit or an instance past 5 bits is ErrInvalid.
func EncodeStateID(r StateRef) (seq uint32, other [12]byte, err error) {
	switch {
	case r == StateRef{}:
		return 0, other, nil
	case r.Type != StateOpen && r.Type != StateLock && r.Type != StateGrant:
		return 0, other, fmt.Errorf("vfs: no stateid names state of type %d: %w", r.Type, ErrInvalid)
	case r.Shard >= entity.ShardLimit:
		return 0, other, fmt.Errorf("vfs: shard %d does not fit a stateid: %w", r.Shard, ErrInvalid)
	case r.Instance >= 1<<instanceBits:
		return 0, other, fmt.Errorf("vfs: grace instance bits %d do not fit a stateid: %w", r.Instance, ErrInvalid)
	}
	other[0] = uint8(r.Type) | r.Instance<<typeBits
	other[1], other[2], other[3] = byte(r.Shard>>16), byte(r.Shard>>8), byte(r.Shard)
	binary.BigEndian.PutUint64(other[tokenAt:], r.Token)
	return r.Seq, other, nil
}

// DecodeStateID reads a stateid's seqid and other as EncodeStateID spells
// them, the seqid as State.Seq. All zeros is the anonymous open. Any other
// stateid whose type is not an open, a lock state or a delegation is
// StateError BadState: the special stateids other than all zeros are the
// adapter's to recognise before decoding.
func DecodeStateID(seq uint32, other [12]byte) (OpenRef, error) {
	if seq == 0 && other == ([12]byte{}) {
		return OpenRef{Kind: RefAnonymous}, nil
	}
	r := StateRef{
		Type:     StateType(other[0] & (1<<typeBits - 1)),
		Instance: other[0] >> typeBits,
		Shard:    ShardID(other[1])<<16 | ShardID(other[2])<<8 | ShardID(other[3]),
		Token:    binary.BigEndian.Uint64(other[tokenAt:]),
		Seq:      seq,
	}
	switch r.Type {
	case StateOpen:
		return OpenRef{Kind: RefOpened, State: r}, nil
	case StateLock:
		return OpenRef{Kind: RefLocked, State: r}, nil
	case StateGrant:
		return OpenRef{Kind: RefDelegated, State: r}, nil
	}
	return OpenRef{}, &StateError{Kind: StateBadState}
}

// EncodeFileID spells an SMB open as its FileId's persistent half: the
// shard in the high 24 bits, the OpenID in the low 40. A ref that is not an
// open with nothing in its State but the shard, OpenID zero, which names no
// open, a shard at or past entity.ShardLimit or an OpenID past 40 bits is
// ErrInvalid.
func EncodeFileID(ref OpenRef) (uint64, error) {
	switch {
	case ref.Kind != RefOpened || ref.State != StateRef{Shard: ref.State.Shard}:
		return 0, fmt.Errorf("vfs: only an SMB open has a FileId: %w", ErrInvalid)
	case ref.Open == 0:
		return 0, fmt.Errorf("vfs: OpenID zero names no open: %w", ErrInvalid)
	case ref.State.Shard >= entity.ShardLimit:
		return 0, fmt.Errorf("vfs: shard %d does not fit a FileId: %w", ref.State.Shard, ErrInvalid)
	case ref.Open >= 1<<openIDBits:
		return 0, fmt.Errorf("vfs: OpenID %d does not fit a FileId: %w", ref.Open, ErrInvalid)
	}
	return uint64(ref.State.Shard)<<openIDBits | uint64(ref.Open), nil
}

// DecodeFileID reads a FileId's persistent half as EncodeFileID spells it.
// One naming OpenID zero, which no SMB open has, is StateError BadState.
//
// decision: the persistent half has no room for grace-instance bits, so the
// decoded State.Instance is always zero and a FileId cannot say which grace
// instance its open was minted under. Take bits from the shard or the OpenID
// if a missing open's FileId must be told stale from bad by instance.
func DecodeFileID(persistent uint64) (OpenRef, error) {
	id := OpenID(persistent & (1<<openIDBits - 1))
	if id == 0 {
		return OpenRef{}, &StateError{Kind: StateBadState}
	}
	return OpenRef{Kind: RefOpened, State: StateRef{Shard: ShardID(persistent >> openIDBits)}, Open: id}, nil
}
