//go:build windows

package fsys

import "errors"

// linkUnsupported reports whether err from CreateHardLink means the
// filesystem does not make hard links. Only the package's own sentinel, used
// by tests, counts on Windows: NTFS makes hard links, and the Windows error
// for a filesystem that does not is not mapped here.
func linkUnsupported(err error) bool {
	return errors.Is(err, errLinkUnsupported)
}
