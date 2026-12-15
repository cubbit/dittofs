package content

import (
	"errors"
	"fmt"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/settings"
)

// Keys of the syncer's two pools (RFC 3 §2.10, RFC 13 Appendix B), bare as
// Appendix B writes them.
const (
	keyUploadWorkers = "upload_workers"
	keyFetchWorkers  = "fetch_workers"
)

// defaultWorkers is each pool's size when no row sets it (RFC 3 §2.10), and
// maxWorkers the largest pool.New accepts.
const (
	defaultWorkers = 128
	maxWorkers     = 4096
)

// workers is one pool's size, the one field of each of the two sections.
type workers struct {
	Count int `json:"count" class:"restart"`
}

// Validate refuses a count below one or above maxWorkers, the rule pool.New
// refuses it by.
//
// decision: the rule is copied here rather than calling the syncer's own
// validator, which RFC 13 §6 asks for, since pool exports only New; a test
// runs each count through both so the copies cannot drift. Export the
// validator from pool and call it here once a second rule on the counts
// lands, the fit of both pools into the transfers pool (RFC 3 §2.10).
func (w workers) Validate() error {
	if w.Count < 1 || w.Count > maxWorkers {
		return fmt.Errorf("is %d, want 1 to %d", w.Count, maxWorkers)
	}
	return nil
}

// SyncerSections declares upload_workers and fetch_workers (RFC 3 §2.10, RFC
// 13 Appendix B): each a section of its own key at node scope, class restart.
//
// decision: the node's settings table leaves these sections out, so no user
// can set a count that nothing reads. Withdraw this when the offload flag
// registers these sections; register them only under that flag.
func SyncerSections() []settings.Section {
	return []settings.Section{
		settings.Of(keyUploadWorkers, settings.At(entity.ScopeNode), workers{Count: defaultWorkers}, settings.SelfKey()),
		settings.Of(keyFetchWorkers, settings.At(entity.ScopeNode), workers{Count: defaultWorkers}, settings.SelfKey()),
	}
}

// SyncerWorkers reads the two counts from snap, as node runs them, or the
// refusals of both, joined, so an operator sees every bad key at once; it
// never answers a default in place of a refused row.
func SyncerWorkers(snap *settings.Snapshot, node entity.NodeID) (upload, fetch int, err error) {
	u, uErr := settings.Get[workers](snap, keyUploadWorkers, node)
	f, fErr := settings.Get[workers](snap, keyFetchWorkers, node)
	if err := errors.Join(uErr, fErr); err != nil {
		return 0, 0, err
	}
	return u.Count, f.Count, nil
}
