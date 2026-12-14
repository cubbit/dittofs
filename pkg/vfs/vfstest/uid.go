package vfstest

import "strconv"

const (
	firstUID     = 60000 // the lowest uid UnclaimedUID names
	anonymousUID = 65534 // the uid a store refuses as anonymous's, beside root's 0
)

// UnclaimedUID is the uid a test gives the nth user it makes for itself. The
// uids rise from firstUID with n, skipping anonymousUID, so no two counts name
// one uid and none names one the store refuses. A test that names a uid itself
// uses a number below firstUID, so an allocated one never takes it.
func UnclaimedUID(n uint64) string {
	uid := firstUID + n
	if uid >= anonymousUID {
		uid++
	}
	return strconv.FormatUint(uid, 10)
}
