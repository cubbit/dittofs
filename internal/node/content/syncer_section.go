package content

import (
	"fmt"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/settings"
)

// Keys of the syncer's two pools (RFC 3 §2.10, RFC 13 Appendix B), bare as
// Appendix B writes them.
const (
	KeyUploadWorkers = "upload_workers"
	KeyFetchWorkers  = "fetch_workers"
)

// defaultWorkers is each pool's size when no row sets it (RFC 3 §2.10).
const defaultWorkers = 128

// workers is one pool's size, the one field of each of the two sections.
type workers struct {
	Count int `json:"count" class:"restart"`
}

// Validate refuses a count below one, the rule pool.New refuses it by.
//
// decision: the rule is copied here rather than calling the syncer's own
// validator, which RFC 13 §6 asks for, since pool exports only New; a test
// runs each count through both so the copies cannot drift. Export the
// validator from pool and call it here once a second rule on the counts
// lands, the fit of both pools into the transfers pool (RFC 3 §2.10).
func (w workers) Validate() error {
	if w.Count < 1 {
		return fmt.Errorf("count is %d, want at least 1", w.Count)
	}
	return nil
}

// SyncerSections declares upload_workers and fetch_workers (RFC 3 §2.10, RFC
// 13 Appendix B): each a section of its own key at node scope, class restart.
func SyncerSections() []settings.Section {
	return []settings.Section{
		settings.Of(KeyUploadWorkers, settings.At(entity.ScopeNode), workers{Count: defaultWorkers}, settings.SelfKey()),
		settings.Of(KeyFetchWorkers, settings.At(entity.ScopeNode), workers{Count: defaultWorkers}, settings.SelfKey()),
	}
}

// SyncerWorkers reads the two counts from snap, as node runs them, or the
// refusal of either; it never answers a default in place of a refused row.
func SyncerWorkers(snap *settings.Snapshot, node entity.NodeID) (upload, fetch int, err error) {
	u, err := settings.Get[workers](snap, KeyUploadWorkers, node)
	if err != nil {
		return 0, 0, err
	}
	f, err := settings.Get[workers](snap, KeyFetchWorkers, node)
	if err != nil {
		return 0, 0, err
	}
	return u.Count, f.Count, nil
}
