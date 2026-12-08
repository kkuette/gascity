package builtinpacks

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// A bundled-pack cache lives on whatever filesystem holds the gc home, and on a
// network filesystem deleting a file some process still has open renames it to
// a hidden .nfsXXXX entry in the same directory; the directory then cannot be
// removed until that process closes the file. Materialization used to empty the
// cache in place, so one running script left the cache without its marker for
// as long as it ran. These tests pin that the cache is replaced by a rename of
// a finished tree instead, and that a removal that fails changes nothing.

// listSiblings returns the names in dst's parent directory other than dst.
func listSiblings(t *testing.T, dst string) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Dir(dst))
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	var names []string
	for _, entry := range entries {
		if entry.Name() != filepath.Base(dst) {
			names = append(names, entry.Name())
		}
	}
	return names
}

// TestMaterializeSyntheticRepoSurvivesUndeletableLeftover simulates the NFS
// silly-rename: removing the replaced tree fails with EBUSY. The new cache must
// still be complete, marker included, and the leftover must be swept by the
// next materialization once it can be removed.
func TestMaterializeSyntheticRepoSurvivesUndeletableLeftover(t *testing.T) {
	dst := filepath.Join(t.TempDir(), "cache")
	if err := MaterializeSyntheticRepo(dst, Repository, "deadbeef"); err != nil {
		t.Fatalf("first MaterializeSyntheticRepo: %v", err)
	}
	// What a running script leaves behind in its directory.
	stray := filepath.Join(dst, "internal", "bootstrap", "packs", "core", "assets", "scripts", ".nfs0000000000019931000002f6")
	if err := os.MkdirAll(filepath.Dir(stray), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(stray, []byte("busy"), 0o644); err != nil {
		t.Fatalf("WriteFile(stray): %v", err)
	}
	if err := ValidateSyntheticRepo(dst, Repository, "deadbeef"); err == nil {
		t.Fatal("cache with a stray file validated; the test needs an invalid cache to replace")
	}

	prev := removeAll
	removeAll = func(path string) error {
		if strings.HasPrefix(filepath.Base(path), syntheticAsidePrefix) {
			return &os.PathError{Op: "unlinkat", Path: path, Err: syscall.EBUSY}
		}
		return prev(path)
	}
	t.Cleanup(func() { removeAll = prev })

	if err := MaterializeSyntheticRepo(dst, Repository, "deadbeef"); err != nil {
		t.Fatalf("MaterializeSyntheticRepo with a removal that fails: %v", err)
	}
	if err := ValidateSyntheticRepo(dst, Repository, "deadbeef"); err != nil {
		t.Fatalf("cache is not valid after replacing a tree that could not be removed: %v", err)
	}
	if _, err := os.Lstat(stray); !os.IsNotExist(err) {
		t.Fatalf("stray file is still in the new cache: %v", err)
	}
	leftovers := listSiblings(t, dst)
	if len(leftovers) != 1 || !strings.HasPrefix(leftovers[0], syntheticAsidePrefix) {
		t.Fatalf("siblings = %v, want exactly the renamed-aside tree", leftovers)
	}

	removeAll = prev
	if err := MaterializeSyntheticRepo(dst, Repository, "deadbeef"); err != nil {
		t.Fatalf("MaterializeSyntheticRepo after the file closed: %v", err)
	}
	if left := listSiblings(t, dst); len(left) != 0 {
		t.Fatalf("siblings = %v, want the leftover swept", left)
	}
}

// TestMaterializeSyntheticRepoKeepsOpenFilesOfReplacedTreeReadable pins what a
// running script needs: the file it holds open is not deleted or truncated by
// the replacement, so it keeps reading its own content.
func TestMaterializeSyntheticRepoKeepsOpenFilesOfReplacedTreeReadable(t *testing.T) {
	dst := filepath.Join(t.TempDir(), "cache")
	if err := MaterializeSyntheticRepo(dst, Repository, "deadbeef"); err != nil {
		t.Fatalf("first MaterializeSyntheticRepo: %v", err)
	}
	open, err := os.Open(filepath.Join(dst, syntheticMarkerFile))
	if err != nil {
		t.Fatalf("Open marker: %v", err)
	}
	defer open.Close() //nolint:errcheck
	want, err := os.ReadFile(filepath.Join(dst, syntheticMarkerFile))
	if err != nil {
		t.Fatalf("ReadFile marker: %v", err)
	}

	if err := MaterializeSyntheticRepo(dst, Repository, "deadbeef"); err != nil {
		t.Fatalf("second MaterializeSyntheticRepo: %v", err)
	}
	got, err := io.ReadAll(open)
	if err != nil {
		t.Fatalf("read through the old descriptor: %v", err)
	}
	if string(got) != string(want) {
		t.Fatalf("old descriptor read %q, want %q", got, want)
	}
	if err := ValidateSyntheticRepo(dst, Repository, "deadbeef"); err != nil {
		t.Fatalf("ValidateSyntheticRepo: %v", err)
	}
}

// TestMaterializeSyntheticRepoLeavesOnlyTheCache pins the nominal case: a fresh
// destination and a replaced one both end as a valid cache with nothing beside
// it.
func TestMaterializeSyntheticRepoLeavesOnlyTheCache(t *testing.T) {
	dst := filepath.Join(t.TempDir(), "cache")
	for i, step := range []string{"fresh destination", "replaced destination"} {
		if err := MaterializeSyntheticRepo(dst, Repository, "deadbeef"); err != nil {
			t.Fatalf("%s (%d): MaterializeSyntheticRepo: %v", step, i, err)
		}
		if err := ValidateSyntheticRepo(dst, Repository, "deadbeef"); err != nil {
			t.Fatalf("%s: ValidateSyntheticRepo: %v", step, err)
		}
		if left := listSiblings(t, dst); len(left) != 0 {
			t.Fatalf("%s: siblings = %v, want none", step, left)
		}
	}
}

// TestMaterializeSyntheticRepoRefusalLeavesExistingCache pins that an attempt
// refused up front never touches the cache it was meant to replace and leaves
// no staging directory behind.
func TestMaterializeSyntheticRepoRefusalLeavesExistingCache(t *testing.T) {
	dst := filepath.Join(t.TempDir(), "cache")
	if err := MaterializeSyntheticRepo(dst, Repository, "deadbeef"); err != nil {
		t.Fatalf("first MaterializeSyntheticRepo: %v", err)
	}
	err := MaterializeSyntheticRepo(dst, "https://example.invalid/unknown.git", "deadbeef")
	if err == nil {
		t.Fatal("MaterializeSyntheticRepo(unknown repository) succeeded, want a refusal")
	}
	if err := ValidateSyntheticRepo(dst, Repository, "deadbeef"); err != nil {
		t.Fatalf("the existing cache was damaged by a refused materialization: %v", err)
	}
	if left := listSiblings(t, dst); len(left) != 0 {
		t.Fatalf("siblings = %v, want none", left)
	}
}
