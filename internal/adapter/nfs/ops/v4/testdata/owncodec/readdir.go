package v4

import "encoding/binary"

// readdirArgs is a handler's arguments that decode themselves, outside the
// generated file: what codec_test.go's check finds.
type readdirArgs struct {
	Cookie uint64
}

func (a *readdirArgs) DecodeWire(b []byte, _ uint32) (int, error) {
	a.Cookie = binary.BigEndian.Uint64(b)
	return 8, nil
}

// IsZero is a name any type may have: the check leaves it alone.
func (a *readdirArgs) IsZero() bool { return a.Cookie == 0 }
