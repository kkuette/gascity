//go:build windows

package filelock

import "os"

// mandatoryByteRangeLocks reports true: LockFileEx byte-range locks are
// mandatory on Windows. It is a variable for symmetry with the other systems;
// production never reassigns it.
var mandatoryByteRangeLocks = func(*os.File) bool { return true }
