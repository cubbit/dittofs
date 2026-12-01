package mount

import (
	"context"

	"github.com/cubbit/dittofs/internal/adapter/core"
)

// mountList is DUMP's result, mountlist: a linked list of mountbody (RFC 1813
// Appendix I), bounded as a 64 KiB reply of the least entries holds.
type mountList struct {
	Mounts []mountBody `xdr:"list,max=5461"`
}

// mountBody is mountbody, its ml_next the list's own link.
type mountBody struct {
	Host string `xdr:"max=255"`  // name, MNTNAMLEN
	Dir  string `xdr:"max=1024"` // dirpath, MNTPATHLEN
}

// dump answers DUMP with the empty list: the service keeps no mount table
// (RFC 17 section 4.9), and makes no call.
func dump(context.Context, *core.Request, void) (mountList, error) {
	return mountList{}, nil
}
