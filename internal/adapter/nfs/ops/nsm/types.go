package nsm

// smMaxStrLen is SM_MAXSTRLEN, the most bytes a monitored host's name holds
// (X/Open XNFS's status monitor, "Sizes of XDR Structures"). A struct tag
// cannot name it, so a test compares statChge's tag to it.
const smMaxStrLen = 1024

// statChge is stat_chge, SM_NOTIFY's argument: the restarted host's name, at
// most smMaxStrLen bytes, held as its bytes, which a host's name is
// compared by, and its new NSM state number, an int on the wire.
type statChge struct {
	MonName []byte `xdr:"max=1024"`
	State   uint32
}
