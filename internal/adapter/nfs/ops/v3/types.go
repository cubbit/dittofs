package v3

import "github.com/cubbit/dittofs/pkg/vfs"

// nfsFH3 is nfs_fh3 (RFC 1813 section 2.5): the service's handle, opaque and
// returned as the service minted it, at most NFS3_FHSIZE, 64 bytes.
type nfsFH3 struct {
	Data []byte `xdr:"max=64"`
}

// handle is the handle's bytes as the service minted them: never parsed here.
func (fh *nfsFH3) handle() (vfs.Handle, bool) { return vfs.Handle(fh.Data), true }

// fsroot3Args is FSSTAT3args, FSINFO3args and PATHCONF3args (RFC 1813
// sections 3.3.18 to 3.3.20): each one handle, which the service admits.
type fsroot3Args struct {
	Object nfsFH3
}
