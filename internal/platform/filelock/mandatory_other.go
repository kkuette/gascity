//go:build !linux && !windows

package filelock

import "os"

// mandatoryByteRangeLocks reports false: flock is advisory on the Unix file
// systems Gas City runs on outside Linux. It is a variable so a test can stand
// in for a file system with mandatory locks; production never reassigns it.
var mandatoryByteRangeLocks = func(*os.File) bool { return false }
