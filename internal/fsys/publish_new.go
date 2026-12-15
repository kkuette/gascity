package fsys

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/gastownhall/gascity/internal/platform/filelock"
)

// link is os.Link, replaced by tests that need a filesystem refusing hard
// links.
var link = os.Link

// publishLockTimeout bounds the wait for the directory's publish lock.
const publishLockTimeout = 10 * time.Second

// PublishNew makes newPath hold the content of srcPath, and fails with an
// error that wraps fs.ErrExist when newPath already exists, so that of two
// concurrent publishers exactly one wins.
//
// It hard-links srcPath to newPath, which publishes the whole file at once.
// A filesystem that refuses hard links (an SMB share such as Azure Files
// answers "operation not supported") gets a copy of srcPath into a temporary
// file next to newPath, renamed to newPath once complete: newPath only ever
// exists with the whole content, so a reader never sees a short file and a
// writer that dies mid-copy leaves a ".publish-*" temporary, never a partial
// newPath. A rename replaces its target, so the existence check and the
// rename run under an exclusive lock on ".publish.lock" in newPath's
// directory; that serializes the publishers sharing the directory, which is
// what makes the winner unique. The lock file and an interrupted copy's
// temporary stay in the directory.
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

	dir := filepath.Dir(newPath)
	lockFile, err := os.OpenFile(filepath.Join(dir, ".publish.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return fmt.Errorf("publishing %s without a hard link: opening the publish lock: %w", newPath, err)
	}
	defer lockFile.Close() //nolint:errcheck // nothing was written to it
	lock, err := filelock.Acquire(lockFile, filelock.Options{
		Mode:       filelock.Exclusive,
		Timeout:    publishLockTimeout,
		RetryEvery: 50 * time.Millisecond,
		Label:      newPath,
	})
	if err != nil {
		return fmt.Errorf("publishing %s without a hard link: %w", newPath, err)
	}
	defer func() { _ = lock.Release() }()

	switch _, statErr := os.Lstat(newPath); {
	case statErr == nil:
		return &fs.PathError{Op: "publish", Path: newPath, Err: fs.ErrExist}
	case !errors.Is(statErr, fs.ErrNotExist):
		return fmt.Errorf("publishing %s without a hard link: %w", newPath, statErr)
	}

	tmp, err := os.CreateTemp(dir, "."+filepath.Base(newPath)+".publish-*")
	if err != nil {
		return fmt.Errorf("publishing %s without a hard link: %w", newPath, err)
	}
	tmpPath := tmp.Name()
	defer func() {
		if err != nil {
			_ = os.Remove(tmpPath)
		}
	}()
	// CreateTemp makes the file 0600 under the umask; the copy keeps the
	// source's mode whatever the umask is.
	if err = tmp.Chmod(info.Mode().Perm()); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("publishing %s without a hard link: %w", newPath, err)
	}
	if _, err = io.Copy(tmp, src); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("publishing %s without a hard link: %w", newPath, err)
	}
	if err = tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("publishing %s without a hard link: %w", newPath, err)
	}
	if err = tmp.Close(); err != nil {
		return fmt.Errorf("publishing %s without a hard link: %w", newPath, err)
	}
	if err = os.Rename(tmpPath, newPath); err != nil {
		return fmt.Errorf("publishing %s without a hard link: %w", newPath, err)
	}
	return nil
}

// errLinkUnsupported stands for the platform errors that mean "this
// filesystem does not make hard links"; linkUnsupported maps them to it.
var errLinkUnsupported = errors.New("hard links not supported")
