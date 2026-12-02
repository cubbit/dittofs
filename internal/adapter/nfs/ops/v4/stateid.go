package v4

import (
	"errors"

	"github.com/cubbit/dittofs/pkg/vfs"
)

// stateid4 is stateid4 (RFC 8881 section 3.3.12): a sequence ID and the
// server's other field.
type stateid4 struct {
	Seqid uint32
	Other [12]byte
}

// errBadStateid is a stateid this server never issued, or a special one an
// operation refuses: NFS4ERR_BAD_STATEID (RFC 8881 section 8.2.3).
var errBadStateid = errors.New("nfs4: a stateid this server never issued")

// The special stateids' other field: all zeros and all ones (RFC 8881 section
// 8.2.3).
var (
	otherZeros = [12]byte{}
	otherOnes  = [12]byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff}
)

// openRef is the open s names on h for an operation that changes the file's
// data where changesData, a WRITE or a SETATTR of size, and for one that does
// not otherwise: the all-zeros stateid, other and seqid both zero, is the
// anonymous open, and so is the all-ones stateid, other and seqid both all
// ones, where the operation changes no data; every other stateid is
// errBadStateid, the current stateid, other zero and seqid one, among them
// (RFC 8881 section 8.2.3, RFC 21 section 5.2).
//
// decision: no stateid but the two special ones is accepted, since this
// server issues none: no OPEN is served, so any other value names state that
// was never granted. Overturned by stateids issued by OPEN, which this
// function then maps to their opens, and by the current stateid, which it
// then reads from the request.
func openRef(s stateid4, h vfs.Handle, changesData bool) (vfs.OpenRef, error) {
	switch {
	case s.Other == otherZeros && s.Seqid == 0:
		return vfs.Anonymous(h), nil
	case s.Other == otherOnes && s.Seqid == 0xffffffff:
		// decision: all ones is refused where the operation changes data, a
		// WRITE or a SETATTR of size, though RFC 8881 section 8.2.3 treats it
		// as the anonymous stateid there too: it is the stateid that bypasses
		// share reservations and mandatory locks, so no change of data goes
		// through it. A SETATTR not setting size takes it as anonymous, as RFC
		// 8881 does. Overturned if a client is seen setting size or writing
		// under all ones.
		if changesData {
			return vfs.OpenRef{}, errBadStateid
		}
		return vfs.Anonymous(h), nil
	}
	return vfs.OpenRef{}, errBadStateid
}
