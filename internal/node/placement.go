package node

import (
	"fmt"

	"github.com/cubbit/dittofs/internal/node/content"
	"github.com/cubbit/dittofs/pkg/journal"
)

// placed is one journal device as the placement check reads it: its path,
// the filesystem it is on and the maximum footprint its journal opens with,
// zero for none.
type placed struct {
	Path     string
	Dev      uint64
	MaxBytes int64
}

// judgePlacement returns the journals on dev, the filesystem of the metadata
// store, for the start to check. Badger maps its write-ahead log into memory,
// so a journal that fills the filesystem under it kills the process with
// SIGBUS rather than answering no space.
func judgePlacement(dev uint64, journals []placed) (beside []placed) {
	for _, j := range journals {
		if j.Dev == dev {
			beside = append(beside, j)
		}
	}
	return beside
}

// checkPlacement runs judgePlacement over the filesystems the store's
// directory and each journal device are on. It refuses a journal that shares
// the store's filesystem and has no maximum, and logs a warning for each
// sharing it that has one. A store with no directory, a replicated one, is
// not checked.
//
// decision: the check bounds a journal by 80% of the device, not the
// filesystem's free space, and judges each journal alone: a filesystem
// already more than 20% full can still fill under the store, and two
// journals on one filesystem each derive 80%. The refusal fires only when a
// journal's resolved maximum is zero, which no platform storage reports.
// Overturn by deriving the default from free space, reserving the store's
// room, or judging the journals together.
func (n *Node) checkPlacement() error {
	b := &n.cfg.Bootstrap
	store := b.Metadata.Badger.Path
	if store == "" || (b.Metadata.Backend != "" && b.Metadata.Backend != "badger") {
		return nil
	}
	dev, ok, err := deviceOf(store)
	if err != nil || !ok {
		return err
	}
	settings := journalSettingsByPath(b.Journals)
	journals := make([]placed, 0, len(b.Journals))
	for _, j := range b.Journals {
		d, _, err := deviceOf(j.Path)
		if err != nil {
			return err
		}
		opts := n.cfg.Journal
		if over, ok := settings[j.Path]; ok {
			opts = content.WithSettings(opts, over)
		}
		maxBytes, err := journal.MaxBytesFor(j.Path, opts...)
		if err != nil {
			return err
		}
		journals = append(journals, placed{Path: j.Path, Dev: d, MaxBytes: maxBytes})
	}
	for _, j := range judgePlacement(dev, journals) {
		if j.MaxBytes <= 0 {
			return fmt.Errorf("the metadata store %s shares a filesystem with the journal %s, which has no maximum; "+
				"a journal that fills the filesystem faults the store: set a maximum on the journal, "+
				"or move the store or the journal to a filesystem of its own", store, j.Path)
		}
		n.cfg.Logger.Warn("node: the metadata store shares a filesystem with a journal; "+
			"the journal's maximum must leave the store room on it",
			"store", store, "journal", j.Path, "journal_max_bytes", j.MaxBytes)
	}
	return nil
}
