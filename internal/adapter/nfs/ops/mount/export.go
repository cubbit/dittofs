package mount

import (
	"cmp"
	"context"
	"log/slog"
	"slices"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// exports is EXPORT's result: a linked list of exportnode (RFC 1813 Appendix
// I), bounded as a 64 KiB reply of the least entries holds, 12 bytes each.
type exports struct {
	Nodes []exportNode `xdr:"list,max=5461"`
}

// exportNode is exportnode, its ex_next the list's own link. ex_groups is
// empty: which clients may mount is admission's to say, not EXPORT's.
type exportNode struct {
	Dir string `xdr:"max=1024"` // dirpath, MNTPATHLEN
	// decision: a group list is bounded at 1024 names, short of what 64 KiB
	// holds, so the largest exports stays within MaxWire's 2^31 bytes; only
	// the scripted client decodes one, since the server sends none.
	// Overturned if a client needs a longer list decoded.
	Groups []groupNode `xdr:"list,max=1024"`
}

// groupNode is groupnode, its gr_next the list's own link.
type groupNode struct {
	Name string `xdr:"max=255"` // name, MNTNAMLEN
}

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
		// Its TRUE, ex_dir's length, path and padding, and an empty ex_groups'
		// FALSE (RFC 4506 sections 4.11 and 4.19).
		size := 4 + 4 + len(s.Path) + (4-len(s.Path)%4)%4 + 4
		if n+size > maxListReply {
			h.logCut(ctx, len(shares)-i)
			break
		}
		n += size
		res.Nodes = append(res.Nodes, exportNode{Dir: s.Path})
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
