package nlm

import "github.com/cubbit/dittofs/internal/adapter/nfs/wire"

// NLM version 4's procedures (RFC 1813 section 6.2). TEST, GRANTED, SHARE and
// NM_LOCK are wire's, whose bounds tell the results that open with a cookie.
const (
	procNull       uint32 = 0
	procTest              = wire.ProcNLMTest
	procLock       uint32 = 2
	procCancel     uint32 = 3
	procUnlock     uint32 = 4
	procGranted           = wire.ProcNLMGranted
	procTestMsg    uint32 = 6
	procLockMsg    uint32 = 7
	procCancelMsg  uint32 = 8
	procUnlockMsg  uint32 = 9
	procGrantedMsg uint32 = 10
	procTestRes    uint32 = 11
	procLockRes    uint32 = 12
	procCancelRes  uint32 = 13
	procUnlockRes  uint32 = 14
	procGrantedRes uint32 = 15
	procShare             = wire.ProcNLMShare
	procUnshare    uint32 = 21
	procNMLock            = wire.ProcNLMNMLock
	procFreeAll    uint32 = 23
)

// nlm4_stats, NLM version 4's ten statuses (RFC 1813 section 6.1.4).
const (
	nlm4Granted           uint32 = 0 // NLM4_GRANTED
	nlm4Denied            uint32 = 1 // NLM4_DENIED
	nlm4DeniedNoLocks     uint32 = 2 // NLM4_DENIED_NOLOCKS
	nlm4Blocked           uint32 = 3 // NLM4_BLOCKED
	nlm4DeniedGracePeriod uint32 = 4 // NLM4_DENIED_GRACE_PERIOD
	nlm4Deadlck           uint32 = 5 // NLM4_DEADLCK
	nlm4ROFS              uint32 = 6 // NLM4_ROFS
	nlm4StaleFH           uint32 = 7 // NLM4_STALE_FH
	nlm4FBig              uint32 = 8 // NLM4_FBIG
	nlm4Failed            uint32 = 9 // NLM4_FAILED
)

// fsh4_mode, a share reservation's deny mode, and fsh4_access, its access
// (RFC 1813 section 6.1.4, X/Open XNFS's fsh_mode and fsh_access).
const (
	fsmDN  uint32 = 0 // deny none
	fsmDR  uint32 = 1 // deny read
	fsmDW  uint32 = 2 // deny write
	fsmDRW uint32 = 3 // deny read and write

	fsaNone uint32 = 0
	fsaR    uint32 = 1
	fsaW    uint32 = 2
	fsaRW   uint32 = 3
)

// The bounds on the strings and netobjs below are X/Open XNFS's (the NLM
// protocol's "Sizes of XDR Structures"). A struct tag cannot name them, so a
// test compares each tag to its constant. A string is held as its bytes,
// which a host name is compared by.
const (
	lmMaxStrLen  = 1024            // LM_MAXSTRLEN: a caller_name
	lmMaxNameLen = lmMaxStrLen + 1 // LM_MAXNAMELEN: nlm4_notify's name
	maxNetobjSz  = 1024            // MAXNETOBJ_SZ: a cookie, a handle and an owner handle
)

// nlm4Lock is nlm4_lock: the host, the file, the owner and the range. svid is
// an int32 on the wire, held as its bits.
type nlm4Lock struct {
	CallerName []byte `xdr:"max=1024"`
	FH         []byte `xdr:"max=1024"`
	OH         []byte `xdr:"max=1024"`
	Svid       uint32
	Offset     uint64
	Length     uint64
}

// nlm4Share is nlm4_share: a DOS share reservation's host, file, owner, deny
// mode and access.
type nlm4Share struct {
	CallerName []byte `xdr:"max=1024"`
	FH         []byte `xdr:"max=1024"`
	OH         []byte `xdr:"max=1024"`
	Mode       uint32 // fsh4_mode
	Access     uint32 // fsh4_access
}

// nlm4Holder is nlm4_holder: the lock that refused a TEST.
type nlm4Holder struct {
	Exclusive bool
	Svid      uint32
	OH        []byte `xdr:"max=1024"`
	Offset    uint64
	Length    uint64
}

// nlm4TestArgs is nlm4_testargs: TEST's, TEST_MSG's, GRANTED's and
// GRANTED_MSG's arguments.
type nlm4TestArgs struct {
	Cookie    []byte `xdr:"max=1024"`
	Exclusive bool
	Lock      nlm4Lock
}

// nlm4LockArgs is nlm4_lockargs: LOCK's, LOCK_MSG's and NM_LOCK's arguments,
// State the host's NSM state number.
type nlm4LockArgs struct {
	Cookie    []byte `xdr:"max=1024"`
	Block     bool
	Exclusive bool
	Lock      nlm4Lock
	Reclaim   bool
	State     uint32
}

// nlm4CancArgs is nlm4_cancargs: CANCEL's and CANCEL_MSG's arguments.
type nlm4CancArgs struct {
	Cookie    []byte `xdr:"max=1024"`
	Block     bool
	Exclusive bool
	Lock      nlm4Lock
}

// nlm4UnlockArgs is nlm4_unlockargs: UNLOCK's and UNLOCK_MSG's arguments.
type nlm4UnlockArgs struct {
	Cookie []byte `xdr:"max=1024"`
	Lock   nlm4Lock
}

// nlm4ShareArgs is nlm4_shareargs: SHARE's and UNSHARE's arguments.
type nlm4ShareArgs struct {
	Cookie  []byte `xdr:"max=1024"`
	Share   nlm4Share
	Reclaim bool
}

// nlm4Notify is nlm4_notify: FREE_ALL's arguments, the host's name and its
// new NSM state number.
type nlm4Notify struct {
	Name  []byte `xdr:"max=1025"`
	State uint32
}

// nlm4TestRply is nlm4_testrply: the holder on NLM4_DENIED, nothing on any
// other status. TEST_RES carries it whole, its status as its discriminant.
type nlm4TestRply struct {
	Stat   uint32     `xdr:"union"`
	Holder nlm4Holder `xdr:"case=1"` // NLM4_DENIED
	_      struct{}   `xdr:"default"`
}

// nlm4TestRes is nlm4_testres as TEST_RES's and GRANTED_MSG's host sends it:
// the cookie, then the status and its holder.
type nlm4TestRes struct {
	Cookie []byte `xdr:"max=1024"`
	Test   nlm4TestRply
}

// nlm4Res is nlm4_res as a *_RES call carries it: the cookie and the status.
type nlm4Res struct {
	Cookie []byte `xdr:"max=1024"`
	Stat   uint32
}

// testReply is TEST's result past the cookie and status the header writes:
// the holder, on NLM4_DENIED alone.
type testReply struct {
	Holder *nlm4Holder `xdr:"arm"`
}

// shareReply is SHARE's and UNSHARE's result past the cookie and status the
// header writes: nlm4_shareres's sequence, an int on the wire.
type shareReply struct {
	Sequence uint32
}

// ownerSvid is an NLM lock owner's Name up to its oh: the svid, big-endian
// (RFC 21 section 11.4).
type ownerSvid struct {
	Svid uint32
}

// bootState is an NLM host's client Boot: four zero bytes, then the NSM
// state big-endian, so the bytes order as the numbers do (RFC 21 section
// 11.4).
type bootState struct {
	Zero  uint32
	State uint32
}
