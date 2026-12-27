package vfs

import (
	"testing"

	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest/suite"
)

func TestConformance(t *testing.T) {
	suite.Run(t, func(t *testing.T) vfs.Service { return newFilesystem(t) })
}

func TestConformanceOnFile(t *testing.T) {
	suite.RunOnFile(t, func(t *testing.T) suite.File {
		s := newShares(t, nil, nil)
		h, _ := s.fs.Create(t, s.fs.Admin, s.fs.Root, "f", metadata.Regular(0o644))
		return suite.File{Service: s.Filesystem, Call: proven(s.fs.Admin.Principal, inLab), H: h, Dir: s.fs.Root}
	})
}
