//go:build linux

package filelock

import (
	"os"
	"syscall"
)

// The statfs magic numbers of the Linux SMB client: CIFS_SUPER_MAGIC for
// SMB1 mounts and SMB2_SUPER_MAGIC for SMB2 and SMB3 mounts (an Azure Files
// share among them).
const (
	cifsSuperMagic = 0xFF534D42
	smb2SuperMagic = 0xFE534D42
)

// mandatoryByteRangeLocks reports whether f is on an SMB mount. The Linux SMB
// client sends flock as a byte-range lock over the whole file, which the
// server enforces: a read through another handle of the locked range fails
// with EACCES. A file whose file system cannot be read is reported as not
// mandatory, which is the behaviour of every other Linux file system.
func mandatoryByteRangeLocks(f *os.File) bool {
	var st syscall.Statfs_t
	if err := syscall.Fstatfs(int(f.Fd()), &st); err != nil {
		return false
	}
	switch uint32(st.Type) { //nolint:gosec // the magic numbers are 32-bit
	case cifsSuperMagic, smb2SuperMagic:
		return true
	}
	return false
}
