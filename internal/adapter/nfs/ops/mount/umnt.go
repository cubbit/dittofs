package mount

import (
	"context"

	"github.com/cubbit/dittofs/internal/adapter/core"
)

// umnt answers UMNT: nothing changes, since the service keeps no mount table
// (RFC 17 section 4.9), and no call is made.
func umnt(context.Context, *core.Request, mntArgs) (void, error) {
	return void{}, nil
}
