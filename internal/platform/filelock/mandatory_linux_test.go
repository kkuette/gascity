//go:build linux

package filelock

import (
	"os"
	"path/filepath"
	"testing"
)

// The statfs magic numbers below are the ones Linux reports for each file
// system; an SMB mount cannot be made in a unit test, so the decision is
// tested on the number alone.
func TestSMBFilesystemTypes(t *testing.T) {
	for _, tc := range []struct {
		name   string
		fsType uint32
		want   bool
	}{
		{"cifs (SMB1)", 0xFF534D42, true},
		{"smb2 (SMB2 and SMB3)", 0xFE534D42, true},
		{"ext4", 0xEF53, false},
		{"tmpfs", 0x01021994, false},
		{"nfs", 0x6969, false},
		{"overlay", 0x794C7630, false},
		{"xfs", 0x58465342, false},
		{"zero", 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := smbFilesystemType(tc.fsType); got != tc.want {
				t.Fatalf("smbFilesystemType(%#x) = %v, want %v", tc.fsType, got, tc.want)
			}
		})
	}
}

// A file whose file system cannot be read is not mandatory, like every other
// Linux file system: fstatfs on a closed file fails.
func TestMandatoryByteRangeLocksOnAClosedFile(t *testing.T) {
	f, err := os.Create(filepath.Join(t.TempDir(), "data"))
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if MandatoryByteRangeLocks(f) {
		t.Fatal("MandatoryByteRangeLocks(closed file) = true, want false")
	}
}
