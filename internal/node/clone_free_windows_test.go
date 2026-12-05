//go:build windows

package node_test

import "errors"

// freeBytes is not measured here: the large clone steps skip under -short,
// which every Windows run passes.
func freeBytes(string) (int64, error) {
	return 0, errors.New("free space is not measured on this platform")
}
