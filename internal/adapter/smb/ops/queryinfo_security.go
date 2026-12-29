package ops

import (
	"context"
	"errors"

	"github.com/cubbit/dittofs/internal/adapter/translate"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// The parts of a security descriptor a request names in its
// AdditionalInformation (MS-SMB2 2.2.37). No other bit names one.
const (
	ownerInformation     = 0x00000001
	groupInformation     = 0x00000002
	daclInformation      = 0x00000004
	saclInformation      = 0x00000008
	labelInformation     = 0x00000010
	attributeInformation = 0x00000020
	scopeInformation     = 0x00000040

	// unheldInformation is the parts no descriptor here has.
	unheldInformation = labelInformation | attributeInformation | scopeInformation
)

// errDescriptorRoom is the refusal of a query whose buffer does not take the
// descriptor whole.
var errDescriptorRoom = errors.New("smb: a buffer shorter than the security descriptor")

// securityQuery is how a QUERY_INFO for security is answered, whatever class it
// names, which is to be 0. The service judges the right to each part.
var securityQuery = infoClass{most: translate.MaxDescriptor, whole: true, run: query.security}

// securityParts is the parts named holds that a descriptor has here.
func securityParts(named uint32) translate.DescriptorParts {
	p := translate.DescriptorParts{Owner: named&ownerInformation != 0, Group: named&groupInformation != 0}
	if named&daclInformation != 0 {
		p.ACL |= vfs.ACLAccess
	}
	if named&saclInformation != 0 {
		p.ACL |= vfs.ACLAudit
	}
	return p
}

// securityDescriptor is a security descriptor's bytes.
type securityDescriptor []byte

// EncodeWire appends x.
func (x securityDescriptor) EncodeWire(_ uint32, out *resources.Buf) error {
	out.B = append(out.B, x...)
	return nil
}

// security answers the parts of the file's security descriptor that the query
// names, by one read through the open, whose grant decides it (RFC 22 §11). The
// owner and the group come with the access list, and asking for either, or for a
// part no descriptor here has, asks the right to read that list. A query naming
// no part reads nothing. The longest descriptor is charged, since the length of
// this one is known once it is read.
//
// decision: a query is so refused while the reply budget has a queue, however
// short its descriptor. Overturned if clients are seen failing short security
// queries under load: the charge then joins the reply's own, which may wait.
func (q query) security(ctx context.Context) (information, error) {
	const asksAccess = ownerInformation | groupInformation | daclInformation | unheldInformation
	named := q.req.AdditionalInformation
	parts := securityParts(named)
	read := parts.ACL
	if named&asksAccess != 0 {
		read |= vfs.ACLAccess
	}
	var v vfs.ACLView
	if read != 0 {
		err := q.charge(ctx, translate.MaxDescriptor)
		if err != nil {
			return nil, err
		}
		if v, err = q.vfs.GetACL(ctx, q.call, vfs.Target{H: q.open.Ref.Handle, Open: &q.open.Ref}, read|vfs.ACLListFlags); err != nil {
			return nil, err
		}
	}
	sd, err := translate.DescriptorFromACL(ctx, v.ACL, v.Owner, v.Group, parts, sidNames{q.vfs, q.call, q.s.Session.Lookups})
	q.beside.length = len(sd)
	return securityDescriptor(sd), err
}
