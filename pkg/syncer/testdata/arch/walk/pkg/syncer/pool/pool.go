// Package pool imports a metrics library, a network package and a process
// package directly.
package pool

import (
	_ "net/http"
	_ "os/exec"

	_ "example.com/metrics"

	_ "github.com/cubbit/dittofs/pkg/syncer"
)
