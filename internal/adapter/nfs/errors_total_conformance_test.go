//go:build adapter_conformance

package nfs

import (
	"slices"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// Every error table New builds has a row for every error of vfs.Errors() and
// core.Errors(), sentinels and typed values alike, with no operation at every
// version it answers and for every operation at every version it serves: a
// service error added with no NFS row fails here until NFS says what it means
// on its wire (RFC 20 section 7.3, RFC 21 sections 11.5 and 11.6).
func TestConformanceEveryNFSTableIsTotal(t *testing.T) {
	errs := slices.Concat(vfs.Errors(), core.Errors())
	for _, tb := range nfsErrorTables(t) {
		for _, g := range tb.errs.Gaps(errs, tb.ops, tb.none) {
			op := "no operation"
			if g.Op != nil {
				op = g.Op.Name
			}
			t.Errorf("%s: %v on %s at version %d has no row, want one", tb.name, g.Err, op, g.Version)
		}
	}
}
