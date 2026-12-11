//go:build windows

package filelock

import "os"

// mandatoryByteRangeLocks reports true: LockFileEx byte-range locks are
// mandatory on Windows.
func mandatoryByteRangeLocks(*os.File) bool { return true }
