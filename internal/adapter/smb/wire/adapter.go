package wire

import (
	"errors"
	"fmt"
)

// The Adapter bytes are the SMB adapter's own state in a record of the
// service's: one version byte, then that version's fields (RFC 22 section
// 16.4). Version 1 has none, and a record with nothing to carry holds no bytes
// at all, as every SMB record does today.
//
// decision: a new field is a new version, which every node must read before any
// node writes it, since a node that read a newer version as its own would act
// on state it misunderstands.
const adapterVersion = 1

// The two reasons Adapter bytes do not decode.
var (
	ErrAdapterVersion = errors.New("smb: Adapter bytes of an unknown version")
	ErrAdapterCorrupt = errors.New("smb: Adapter bytes past their version's fields")
)

// AppendAdapter appends version 1's Adapter bytes to dst.
func AppendAdapter(dst []byte) []byte { return append(dst, adapterVersion) }

// DecodeAdapter reads the Adapter bytes in b, nil for the empty state, the one
// there is: that of no bytes and of version 1.
func DecodeAdapter(b []byte) error {
	switch {
	case len(b) == 0:
		return nil
	case b[0] != adapterVersion:
		return fmt.Errorf("%w: %d", ErrAdapterVersion, b[0])
	case len(b) > 1:
		return fmt.Errorf("%w: %d left over", ErrAdapterCorrupt, len(b)-1)
	}
	return nil
}
