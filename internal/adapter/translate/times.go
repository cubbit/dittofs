// Package translate is the neutral to wire values the protocols share: times,
// access masks, file types, file names, the fold of a share's ID and the room
// a limit leaves, each a pure function, so NFSv3, NFSv4 and SMB spell one value one
// way (RFC 20 section 4.9). It imports only the standard library and pkg/vfs;
// a handler is never shared between protocols, only these values.
package translate

import (
	"math"
	"time"
)

// Time32 is t as nfstime3 carries it: unsigned 32-bit seconds since 1970 and
// nanoseconds (RFC 1813 section 2.6).
//
// ponytail: a time before 1970 is written as 0 and one past 2106 as 2^32 - 1,
// with its nanoseconds, so a file dated outside the range reads back clamped
// over NFSv3, where Linux's encoders truncate to 32 bits instead. Nothing to
// upgrade to while NFSv3 is the protocol.
func Time32(t time.Time) (sec, nsec uint32) {
	switch s := t.Unix(); {
	case s < 0:
		return 0, 0
	case s > math.MaxUint32:
		return math.MaxUint32, uint32(t.Nanosecond())
	default:
		return uint32(s), uint32(t.Nanosecond())
	}
}

// FromTime32 is the time a client's nfstime3 names, as given, and false
// where its nanoseconds are a second or more, which no time is.
func FromTime32(sec, nsec uint32) (time.Time, bool) {
	if nsec >= uint32(time.Second) {
		return time.Time{}, false
	}
	return time.Unix(int64(sec), int64(nsec)), true
}

const (
	unixEpoch      = 11_644_473_600 // seconds from 1601 to 1970
	tick           = 100 * time.Nanosecond
	ticksPerSecond = int64(time.Second / tick)
)

// SnapshotToken is the token that names the snapshot a time warp's FILETIME
// asks for, its time to the second, UTC (RFC 12 §2.5).
func SnapshotToken(filetime uint64) []byte {
	seconds := int64(filetime/uint64(ticksPerSecond)) - unixEpoch //nolint:gosec // a tenth of a millionth of a uint64
	return time.Unix(seconds, 0).UTC().AppendFormat(nil, "@GMT-2006.01.02-15.04.05")
}

// Filetime is t as SMB's FILETIME: the 100-nanosecond intervals since 1601
// began, UTC (MS-DTYP 2.3.3). A time before 1601 is 0, and one past the year
// 30828 the most a client reads, which takes the number as signed.
func Filetime(t time.Time) uint64 {
	const last = math.MaxInt64/ticksPerSecond - unixEpoch // the second whose ticks may pass an int64
	switch s := t.Unix(); {
	case s < -unixEpoch:
		return 0
	case s >= last:
		return math.MaxInt64
	default:
		return uint64((s+unixEpoch)*ticksPerSecond + int64(t.Nanosecond())/int64(tick)) //nolint:gosec // from 1601 on, so not negative
	}
}
