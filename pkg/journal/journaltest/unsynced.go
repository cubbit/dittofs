package journaltest

import (
	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/platform"
	"github.com/cubbit/dittofs/pkg/journal/internal/storage"
)

// UnsyncedStorage returns the option that opens every journal on the
// platform's storage over its own directory with every sync dropped
// (platform.NewUnsyncedOS): what is written survives a close and reopen but
// not a power loss. One set of options with it serves journals in different
// directories. WithStorage, when also given, wins.
//
// decision: the option lives in the test component, not in the journal's
// public option set, because a caller outside the tree that set it would get
// a journal that acknowledges writes no sync made durable.
func UnsyncedStorage() journal.Option {
	return journal.NewOption(func(cfg *core.Config) {
		cfg.StorageOf = func(dir string) storage.FS { return platform.NewUnsyncedOS(dir) }
	})
}
