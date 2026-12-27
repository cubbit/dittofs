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

// File is a serving service, a regular file it holds, the directory that
// holds the file, and a call the service admits to read and change the file
// and to add names to the directory.
type File struct {
	vfs.Service
	Call vfs.Call
	H    vfs.Handle
	Dir  vfs.Handle
	// Lose loses the file's run [off, off+n), which one Write wrote, as a
	// record that no longer verifies does: a Read stops before it. nil: the
	// case reading up to a lost run is skipped, naming it.
	Lose func(t *testing.T, off, n int64)
	// Carve makes [off, off+n) of the file, past its end or over a hole, a
	// run another writer's chunk holds, which the service cannot fetch: a
	// Read stops before it. nil: the case reading up to a carved run is
	// skipped, naming it.
	Carve func(t *testing.T, off, n int64)
}

// Listing is a serving service whose share asks access-based enumeration, a
// call under SMB's profile that may list and traverse Dir, a directory of the
// share, and the names Dir holds: those the caller can read, and those it
// cannot.
type Listing struct {
	vfs.Service
	Call          vfs.Call
	Dir           vfs.Handle
	Shown, Hidden []string
}

// RunOnListing runs the cases that list a directory holding entries the
// caller cannot read against the listings newListing makes: a fresh one, its
// service serving, for each case.
func RunOnListing(t *testing.T, newListing func(t *testing.T) Listing) {
	t.Run("AccessBasedEnumeration", func(t *testing.T) { accessBasedEnumeration(t, newListing) })
}

// RunOnFile runs the cases that act on one file against the files newFile
// makes: a fresh one, its service serving, for each case.
func RunOnFile(t *testing.T, newFile func(t *testing.T) File) {
	t.Run("Attributes", func(t *testing.T) { attributes(t, newFile) })
	t.Run("Clients", func(t *testing.T) { clients(t, newFile) })
	t.Run("Data", func(t *testing.T) { data(t, newFile) })
	t.Run("Opens", func(t *testing.T) { opens(t, newFile) })
	t.Run("Shares", func(t *testing.T) { shares(t, newFile) })
}
