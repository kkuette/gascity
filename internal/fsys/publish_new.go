package fsys

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
)

// link is os.Link, replaced by tests that need a filesystem refusing hard
// links.
var link = os.Link

// PublishNew makes newPath hold the content of srcPath, and fails with an
// error that wraps fs.ErrExist when newPath already exists, so that of two
// concurrent publishers exactly one wins.
//
// It hard-links srcPath to newPath, which publishes the whole file at once.
// A filesystem that refuses hard links (an SMB share such as Azure Files
// answers "operation not supported") gets an exclusive create of newPath and
// a copy of srcPath into it instead: the winner is still unique, but a reader
// racing the copy can see a short file, and a crash in the middle of the copy
// leaves one. A failed copy removes the partial newPath it made.
func PublishNew(srcPath, newPath string) error {
	err := link(srcPath, newPath)
	if err == nil || !linkUnsupported(err) {
		return err
	}
	return copyExclusive(srcPath, newPath)
}

func copyExclusive(srcPath, newPath string) (err error) {
	src, err := os.Open(srcPath)
	if err != nil {
		return fmt.Errorf("publishing %s: %w", newPath, err)
	}
	defer src.Close() //nolint:errcheck // read-only source
	info, err := src.Stat()
	if err != nil {
		return fmt.Errorf("publishing %s: %w", newPath, err)
	}
	dst, err := os.OpenFile(newPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, info.Mode().Perm())
	if err != nil {
		if errors.Is(err, fs.ErrExist) {
			// Return the *PathError untouched: it already names newPath, and
			// os.IsExist, which does not unwrap, recognizes it as it does the
			// error of the hard-link path.
			return err
		}
		return fmt.Errorf("publishing %s without a hard link: %w", newPath, err)
	}
	defer func() {
		if err != nil {
			_ = os.Remove(newPath)
		}
	}()
	if _, err = io.Copy(dst, src); err != nil {
		_ = dst.Close()
		return fmt.Errorf("publishing %s without a hard link: %w", newPath, err)
	}
	if err = dst.Sync(); err != nil {
		_ = dst.Close()
		return fmt.Errorf("publishing %s without a hard link: %w", newPath, err)
	}
	if err = dst.Close(); err != nil {
		return fmt.Errorf("publishing %s without a hard link: %w", newPath, err)
	}
	return nil
}

// errLinkUnsupported stands for the platform errors that mean "this
// filesystem does not make hard links"; linkUnsupported maps them to it.
var errLinkUnsupported = errors.New("hard links not supported")
