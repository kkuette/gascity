//go:build !linux && !windows

package filelock

import "os"

// mandatoryByteRangeLocks reports false: flock is advisory on the Unix file
// systems Gas City runs on outside Linux.
func mandatoryByteRangeLocks(*os.File) bool { return false }
