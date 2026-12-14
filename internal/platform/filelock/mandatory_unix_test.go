//go:build !windows

package filelock

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// Where locks are mandatory (an SMB mount on Linux), AcquireAdvisoryFile takes
// the sidecar only: a lock on the data file would fail every read through
// another handle. The mount cannot be made in a unit test, so the predicate is
// replaced by one that answers true. The test must not run in parallel: the
// replacement is seen by every test of the package until Cleanup restores it.
func TestAcquireAdvisoryFileTakesOnlyTheSidecarWhereLocksAreMandatory(t *testing.T) {
	saved := mandatoryByteRangeLocks
	mandatoryByteRangeLocks = func(*os.File) bool { return true }
	t.Cleanup(func() { mandatoryByteRangeLocks = saved })

	path := filepath.Join(t.TempDir(), "data")
	f := openAppend(t, path)

	lock, err := AcquireAdvisoryFile(f, path, Options{Mode: Exclusive, NonBlocking: true, Label: path})
	if err != nil {
		t.Fatalf("AcquireAdvisoryFile: %v", err)
	}
	released := false
	defer func() {
		if !released {
			_ = lock.Release()
		}
	}()

	// The data file is free: another handle locks it without waiting.
	data, err := Acquire(openAppend(t, path), Options{Mode: Exclusive, NonBlocking: true, Label: path})
	if err != nil {
		t.Fatalf("the data file was locked although locks are mandatory: %v", err)
	}
	if err := data.Release(); err != nil {
		t.Fatalf("Release: %v", err)
	}

	// The sidecar, the neighbouring file the lock names, is held.
	sidecar := AdvisoryLockPath(path)
	if _, err := Acquire(openAppend(t, sidecar), Options{Mode: Exclusive, NonBlocking: true, Label: sidecar}); !errors.Is(err, ErrBusy) {
		t.Fatalf("locking the sidecar: err = %v, want %v", err, ErrBusy)
	}

	released = true
	if err := lock.Release(); err != nil {
		t.Fatalf("Release: %v", err)
	}
}
