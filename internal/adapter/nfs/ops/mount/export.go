package mount

import (
	"cmp"
	"context"
	"log/slog"
	"slices"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// exports is EXPORT's result: a linked list of exportnode (RFC 1813 Appendix
// I), bounded as a 64 KiB reply of the least entries holds, 12 bytes each.
type exports struct {
	Nodes []exportNode `xdr:"list,max=5461"`
}

// exportNode is exportnode, its ex_next the list's own link. ex_groups is
// the share's client rules that admit a mount, each as the client it names;
// a share with no rule lists none, which a client reads as everyone.
type exportNode struct {
	Dir string `xdr:"max=1024"` // dirpath, MNTPATHLEN
	// decision: a group list is bounded at 1024 names, short of what 64 KiB
	// holds, so the largest exports stays within MaxWire's 2^31 bytes.
	Groups []groupNode `xdr:"list,max=1024"`
}

// groupNode is groupnode, its gr_next the list's own link.
type groupNode struct {
	Name string `xdr:"max=255"` // name, MNTNAMLEN
}

// groupNameMax and groupListMax are groupnode's name length and the group
// list's length (RFC 1813 Appendix I; the list's bound also keeps the largest
// EXPORT reply within MaxWire's 2^31 bytes).
const (
	groupNameMax = 255
	groupListMax = 1024
)

// export answers EXPORT: the shares ListShares lets the caller see, sorted by
// path in byte order, as the longest prefix of whole entries whose reply fits
// 64 KiB, with no error, EXPORT having no status to carry one (RFC 21 section
// 6.3). A share left out still mounts by path. A share with no path, or one
// past a dirpath's 1024 bytes, cannot be mounted and is not listed.
func (h *Handlers) export(ctx context.Context, r *core.Request, _ void) (exports, error) {
	shares, err := h.VFS.ListShares(ctx, r.Call)
	if err != nil {
		return exports{}, err
	}
	slices.SortFunc(shares, func(a, b vfs.ShareInfo) int { return cmp.Compare(a.Path, b.Path) })
	var res exports
	n := 4 // the FALSE that ends the list
	for i, s := range shares {
		if s.Path == "" || len(s.Path) > 1024 {
			continue
		}
		groups, ok := clientGroups(s.Clients)
		if !ok {
			continue
		}
		// Its TRUE, ex_dir's length, path and padding, then each group's TRUE
		// and name, and ex_groups' FALSE (RFC 4506 sections 4.11 and 4.19).
		size := 4 + 4 + len(s.Path) + (4-len(s.Path)%4)%4 + 4
		for _, g := range groups {
			size += 4 + 4 + len(g.Name) + (4-len(g.Name)%4)%4
		}
		if n+size > maxListReply {
			h.logCut(ctx, len(shares)-i)
			break
		}
		n += size
		res.Nodes = append(res.Nodes, exportNode{Dir: s.Path, Groups: groups})
	}

	return res, nil
}

// logCut logs a cut list with the number of shares left out, at most once a
// minute on h's clock: a cut list is a noisy event, not a count (RFC 25
// section 5.2). No path is logged.
func (h *Handlers) logCut(ctx context.Context, left int) {
	now := time.Now
	if h.Now != nil {
		now = h.Now
	}
	at, next := now().UnixNano(), h.cutAt.Load()
	if at < next || !h.cutAt.CompareAndSwap(next, at+int64(time.Minute)) {
		return
	}
	if h.Log != nil {
		h.Log.LogAttrs(ctx, slog.LevelWarn, "EXPORT's list cut to fit its 64 KiB reply", slog.Int("left_out", left))
	}
}

// clientGroups is a share's client rules as groupnode names, each rule with
// an access admitting a mount, a CIDR rule named as its network or, for a
// single host, its address (knfsd lists an export's clients the same way).
// It answers false where a rule cannot be listed whole, a name past
// groupnode's 255 bytes or more than the list's 1024: such a share is left
// out rather than listed with a group set that claims a client it does not
// name may not mount.
//
// Only a share the caller would be admitted to reaches here, as ListShares
// answers no other: so a policy that refuses every client by its rules, every
// one of them none, is never listed, and the empty answer is the policy with
// no rule at all, which admits every client.
//
// decision: a refusing rule before a broader one is left out, so the groups
// can claim a client admission refuses, as a deny of 10.0.0.5 before an allow
// of 10.0.0.0/24 lists the /24: ex_groups cannot say "except", and knfsd
// lists an export the same way, so the list is never narrower than admission
// but may be wider. Withdrawn if a client is found to act on a listed group
// instead of on its own mount attempt's refusal.
func clientGroups(rules []entity.ClientRule) ([]groupNode, bool) {
	var groups []groupNode
	for _, r := range rules {
		if r.Access == entity.AccessNone {
			continue
		}
		var name string
		if r.Match.CIDR.IsValid() {
			name = r.Match.CIDR.Addr().String()
			if bits := r.Match.CIDR.Bits(); bits != r.Match.CIDR.Addr().BitLen() {
				name = r.Match.CIDR.Masked().String()
			}
		} else {
			name = r.Match.Netgroup
		}
		if name == "" || len(name) > groupNameMax || len(groups) == groupListMax {
			return nil, false
		}
		groups = append(groups, groupNode{Name: name})
	}
	return groups, true
}
