package syncer

import "errors"

// ErrDrift is an error value the first release defers.
var ErrDrift = errors.New("syncer: drift")
