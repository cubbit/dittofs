package engine

import (
	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/metadata"
)

// The components the root will pass satisfy the interfaces Deps declares, so
// a signature that drifts from its component fails to build here rather than
// at the first composition. The journal's own are checked where it is
// wrapped, in the test fixture.
var (
	_ Existence = metadata.Existence{}
	_ Lifecycle = metadata.Lifecycle{}
	_ Content   = metadata.Content{}
	_ Clock     = journal.Clock(nil)
)
