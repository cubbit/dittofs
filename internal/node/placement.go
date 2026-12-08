package node

import (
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
// store, for the start to warn about. Badger maps its write-ahead log into
// memory, so a journal that fills the filesystem under it kills the process
// with SIGBUS rather than answering no space.
func judgePlacement(dev uint64, journals []placed) (beside []placed) {
	for _, j := range journals {
		if j.Dev == dev {
			beside = append(beside, j)
		}
	}
	return beside
}

// checkPlacement runs judgePlacement over the filesystems the store's
// directory and each journal device are on, and logs a warning for each
// journal that shares the store's filesystem. A store with no directory, a
// replicated one, is not checked.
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
	// Every journal opens with the node's one set of journal options.
	maxBytes := journal.MaxBytesOf(n.cfg.Journal...)
	journals := make([]placed, 0, len(b.Journals))
	for _, j := range b.Journals {
		d, _, err := deviceOf(j.Path)
		if err != nil {
			return err
		}
		journals = append(journals, placed{Path: j.Path, Dev: d, MaxBytes: maxBytes})
	}
	for _, j := range judgePlacement(dev, journals) {
		if j.MaxBytes > 0 {
			n.cfg.Logger.Warn("node: the metadata store shares a filesystem with a journal; "+
				"the journal's maximum must leave the store room on it",
				"store", store, "journal", j.Path, "journal_max_bytes", j.MaxBytes)
			continue
		}
		// decision: a store beside a journal with no maximum only warns,
		// because no journal derives its default maximum yet (the ponytail at
		// MaxBytes's resolution in pkg/journal/open.go), so every co-located
		// layout would be refused with no maximum the operator could set. It
		// becomes a refusal in the change that derives that default; the end
		// state is to refuse unless the journal is bounded.
		n.cfg.Logger.Warn("node: the metadata store shares a filesystem with a journal that has no maximum, "+
			"and a journal that fills it faults the store; set a maximum on the journal, "+
			"or move the store or the journal to a filesystem of its own",
			"store", store, "journal", j.Path)
	}
	return nil
}
