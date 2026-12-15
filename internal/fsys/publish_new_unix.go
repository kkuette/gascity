//go:build !windows

package fsys

import (
	"errors"
	"syscall"
)

// linkUnsupported reports whether err from link(2) means the filesystem does
// not make hard links: EOPNOTSUPP (ENOTSUP on Linux) from CIFS/SMB, and EPERM,
// which link(2) documents for a filesystem that does not support them.
func linkUnsupported(err error) bool {
	return errors.Is(err, errLinkUnsupported) ||
		errors.Is(err, syscall.EOPNOTSUPP) ||
		errors.Is(err, syscall.ENOTSUP) ||
		errors.Is(err, syscall.EPERM)
}
