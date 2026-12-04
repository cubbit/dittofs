// Package entity imports a store and a library, which its importers then reach.
package entity

import (
	"example.com/lib"
	"github.com/cubbit/dittofs/pkg/metadata"
)

// Hash is what the carver uses.
var Hash = metadata.Open

var _ = lib.Sum
