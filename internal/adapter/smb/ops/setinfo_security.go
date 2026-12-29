package ops

import (
	"context"
	"fmt"

	"github.com/cubbit/dittofs/internal/adapter/translate"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// securitySet is how a SET_INFO for security is served, whatever class it names,
// which is to be 0. The service judges the right to each part.
var securitySet = setClass{run: setting.security}

// security sets the parts of the file's security descriptor that the request
// names, all of them or none, by one change through the open, whose grant decides
// it (RFC 22 §11). It reads nothing first: the store folds the owner's and the
// group's entries against the ones the file has after the set. A set that names
// no part makes no call, once its bytes are found to be a whole descriptor.
//
// ponytail: what was cleared or left out to fit the model is not counted. Pass
// the counts on once a series takes them.
func (c setting) security(ctx context.Context) error {
	if c.named&unheldInformation != 0 {
		return fmt.Errorf("%w: a set of the parts %#x", errDescriptor, c.named&unheldInformation)
	}
	set, _, err := translate.ACLFromDescriptor(ctx, c.info, securityParts(c.named), sidNames{c.vfs, c.call, c.s.Session.Lookups})
	if err != nil {
		return descriptorError(err)
	}
	ch := vfs.AttrChange{Attrs: owned(vfs.Attrs{}, set), ACL: set.ACL}
	if ch == (vfs.AttrChange{}) {
		return nil
	}
	return c.change(ctx, ch)
}

// owned is a with the owner and the group that set sets.
func owned(a vfs.Attrs, set translate.DescriptorSet) vfs.Attrs {
	if set.Owner != nil {
		a = a.WithOwner(*set.Owner)
	}
	if set.Group != nil {
		a = a.WithGroup(*set.Group)
	}
	return a
}
