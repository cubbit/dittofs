//go:build !linux && !darwin && !windows

package engine

import (
	"fmt"
	"runtime"
)

// salvagePathID cannot identify a directory on this platform.
//
// decision: a salvage path is refused on every platform but Linux, macOS and
// Windows, the journal's platforms (RFC 28 Appendix A), since nothing here
// reads what shares a device or free space elsewhere. Withdraw it when a
// platform joins that appendix, with a reader of its own.
func salvagePathID(string) (pathID, error) {
	return pathID{}, fmt.Errorf("the salvage path check does not support %s", runtime.GOOS)
}
