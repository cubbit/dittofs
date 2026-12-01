package nsm

// procNotify is SM_NOTIFY, the procedure a restarted host's status monitor
// calls (X/Open XNFS's status monitor protocol).
const procNotify uint32 = 6

// statChge is stat_chge, SM_NOTIFY's argument: the restarted host's name, at
// most SM_MAXSTRLEN, 1,024, bytes, held as its bytes, which a host's name is
// compared by, and its new NSM state number, an int on the wire.
type statChge struct {
	MonName []byte `xdr:"max=1024"`
	State   uint32
}
