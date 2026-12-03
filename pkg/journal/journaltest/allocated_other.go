//go:build !unix

package journaltest

import "errors"

// allocated is not implemented where the filesystem's allocation is not read
// through stat: the checks that need it run on unix only.
func allocated(dir string) (int64, error) {
	return 0, errors.New("allocated storage is read on unix only")
}

// allocatedLargest is not implemented where allocated is not.
func allocatedLargest(dir string) (int64, int64, error) {
	return 0, 0, errors.New("allocated storage is read on unix only")
}

// blockSize is not implemented where allocated is not.
func blockSize(dir string) (int64, error) {
	return 0, errors.New("the block size is read on unix only")
}

// allocatedOf is not implemented where allocated is not.
func allocatedOf(dir, name string) (int64, error) {
	return 0, errors.New("allocated storage is read on unix only")
}
