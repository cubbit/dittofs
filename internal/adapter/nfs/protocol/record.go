package protocol

import (
	"encoding/binary"
	"fmt"
	"net/netip"

	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// ReadRecord is the NFSv4 record the adapter bytes b of client id hold: the
// ops files touch no bytes, so the codec of the record is called from here.
func ReadRecord(id vfs.ClientID, b []byte) (wire.ClientRec, error) {
	rec, err := wire.DecodeClientRec(b)
	if err != nil {
		return wire.ClientRec{}, fmt.Errorf("decode the client record of %d: %w", id, err)
	}

	if rec.Kind != wire.ClientRecKindNFS4 {
		return wire.ClientRec{}, fmt.Errorf(
			"client %d: %w: kind %d",
			id,
			wire.ErrRecCorrupt,
			rec.Kind,
		)
	}

	return rec, nil
}

// ReadNLMRecord is the NLM host's record the adapter bytes b hold: the ops
// files touch no bytes, so the codec of the record is called from here.
func ReadNLMRecord(b []byte) (wire.ClientRecNLM, error) {
	rec, err := wire.DecodeClientRec(b)
	if err != nil {
		return wire.ClientRecNLM{}, fmt.Errorf("decode an NLM host's record: %w", err)
	}
	if rec.Kind != wire.ClientRecKindNLM {
		return wire.ClientRecNLM{}, fmt.Errorf("an NLM host's record: %w: kind %d", wire.ErrRecCorrupt, rec.Kind)
	}
	return rec.NLM, nil
}

// WriteRecord is the adapter bytes of rec.
func WriteRecord(rec wire.ClientRec) ([]byte, error) {
	b, err := wire.AppendClientRec(nil, &rec)
	if err != nil {
		return nil, fmt.Errorf("encode the client record: %w", err)
	}

	return b, nil
}

// NLMHostName is an NLM host's client Name, wire.NLMHostName's: the ops
// files touch no bytes, so the encoding is called from here.
func NLMHostName(caller []byte, src netip.Addr) ([]byte, error) {
	return wire.NLMHostName(caller, src)
}

// SequenceOf is the low half of a confirm read as a big-endian number: the
// sequence ID a client answers its CREATE_SESSION with.
func SequenceOf(confirm [8]byte) uint32 {
	return binary.BigEndian.Uint32(confirm[4:])
}
