// A seed of the adapters' import check, read and never built: what RPC may
// import.
package dcerpc

import (
	_ "github.com/cubbit/dittofs/internal/adapter/core"
	_ "github.com/cubbit/dittofs/pkg/resources"
	_ "github.com/cubbit/dittofs/pkg/vfs"
)
