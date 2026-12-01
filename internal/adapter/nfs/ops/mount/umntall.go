package mount

import (
	"context"

	"github.com/cubbit/dittofs/internal/adapter/core"
)

// umntAll answers UMNTALL: nothing changes, since the service keeps no mount
// table (RFC 17 section 4.9), and no call is made.
func umntAll(context.Context, *core.Request, void) (void, error) {
	return void{}, nil
}
