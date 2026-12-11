package filelock

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// An SMB mount, where the Linux answer is true, cannot be made in a unit
// test; this pins the answer for the local file system of the test machine.
func TestMandatoryByteRangeLocksOnALocalFile(t *testing.T) {
	f, err := os.Create(filepath.Join(t.TempDir(), "data"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close() //nolint:errcheck // test cleanup

	want := runtime.GOOS == "windows"
	if got := MandatoryByteRangeLocks(f); got != want {
		t.Fatalf("MandatoryByteRangeLocks(local file) on %s = %v, want %v", runtime.GOOS, got, want)
	}
	if MandatoryByteRangeLocks(nil) {
		t.Fatal("MandatoryByteRangeLocks(nil) = true, want false")
	}
}

// On a file system with advisory locks, AcquireAdvisoryFile still locks the
// data file itself, so a process that locks only the data file is excluded.
func TestAcquireAdvisoryFileStillLocksTheDataFileWhereLocksAreAdvisory(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows locks the sidecar only")
	}
	path := filepath.Join(t.TempDir(), "data")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close() //nolint:errcheck // test cleanup
	lock, err := AcquireAdvisoryFile(f, path, Options{Mode: Exclusive})
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Release() //nolint:errcheck // test cleanup

	other, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close() //nolint:errcheck // test cleanup
	if _, err := Acquire(other, Options{Mode: Exclusive, NonBlocking: true}); err == nil {
		t.Fatal("the data file was not locked")
	}
}
