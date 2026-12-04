// Package suite is the filesystem service's conformance suite: Run drives
// any Service, a filesystem or a gateway, through what every one must do, one
// file per area of the Service.
package suite

import (
	"testing"

	"github.com/cubbit/dittofs/pkg/vfs"
)

// Run runs the suite against the services newService builds: a fresh one,
// serving, for each case.
//
// ponytail: Run holds only the cases a service passes with nothing set up,
// and RunOnFile those that need one file, which the caller makes: no Service
// call makes a share, so the suite builds none of its own. Each area gains
// its cases, in its own file, with the piece of the filesystem that first
// answers them.
func Run(t *testing.T, newService func(t *testing.T) vfs.Service) {
	t.Run("Errors", func(t *testing.T) { neutralErrors(t, newService) })
}

// File is a serving service, a regular file it holds, and a call the service
// admits to read and change that file.
type File struct {
	vfs.Service
	Call vfs.Call
	H    vfs.Handle
}

// RunOnFile runs the cases that act on one file against the files newFile
// makes: a fresh one, its service serving, for each case.
func RunOnFile(t *testing.T, newFile func(t *testing.T) File) {
	t.Run("Attributes", func(t *testing.T) { attributes(t, newFile) })
	t.Run("Clients", func(t *testing.T) { clients(t, newFile) })
}
