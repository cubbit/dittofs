package api

import "github.com/cubbit/dittofs/pkg/metadata"

// Deps holds the store's view itself, every write of it reachable.
type Deps struct{ Store metadata.ControlPlane }
