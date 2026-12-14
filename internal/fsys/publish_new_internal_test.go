package fsys

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func writeSource(t *testing.T, dir, content string, mode os.FileMode) string {
	t.Helper()
	src := filepath.Join(dir, ".tmp-src")
	if err := os.WriteFile(src, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(src, mode); err != nil {
		t.Fatal(err)
	}
	return src
}

func refuseHardLinks(t *testing.T) {
	t.Helper()
	saved := link
	link = func(_, _ string) error {
		return &os.LinkError{Op: "link", Err: errLinkUnsupported}
	}
	t.Cleanup(func() { link = saved })
}

func TestPublishNewLinks(t *testing.T) {
	dir := t.TempDir()
	src := writeSource(t, dir, "id\n", 0o644)
	dst := filepath.Join(dir, "published")

	if err := PublishNew(src, dst); err != nil {
		t.Fatalf("PublishNew: %v", err)
	}
	if got, err := os.ReadFile(dst); err != nil || string(got) != "id\n" {
		t.Fatalf("published content = %q, %v; want %q", got, err, "id\n")
	}
}

func TestPublishNewRefusesAnExistingTarget(t *testing.T) {
	for _, tc := range []struct {
		name   string
		noLink bool
	}{{"hard link", false}, {"copy fallback", true}} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.noLink {
				refuseHardLinks(t)
			}
			dir := t.TempDir()
			src := writeSource(t, dir, "second\n", 0o644)
			dst := filepath.Join(dir, "published")
			if err := os.WriteFile(dst, []byte("first\n"), 0o644); err != nil {
				t.Fatal(err)
			}

			err := PublishNew(src, dst)
			if !errors.Is(err, fs.ErrExist) {
				t.Fatalf("PublishNew over an existing file: err = %v, want fs.ErrExist", err)
			}
			if got, _ := os.ReadFile(dst); string(got) != "first\n" {
				t.Fatalf("existing file now holds %q, want it untouched", got)
			}
		})
	}
}

func TestPublishNewCopiesWhenTheFilesystemRefusesHardLinks(t *testing.T) {
	refuseHardLinks(t)
	dir := t.TempDir()
	src := writeSource(t, dir, "id\n", 0o640)
	dst := filepath.Join(dir, "published")

	if err := PublishNew(src, dst); err != nil {
		t.Fatalf("PublishNew without hard links: %v", err)
	}
	if got, err := os.ReadFile(dst); err != nil || string(got) != "id\n" {
		t.Fatalf("published content = %q, %v; want %q", got, err, "id\n")
	}
	if _, err := os.Stat(src); err != nil {
		t.Fatalf("source must stay for the caller to remove: %v", err)
	}
	if left, _ := filepath.Glob(filepath.Join(dir, ".*.publish-*")); len(left) != 0 {
		t.Fatalf("temporaries left behind: %v", left)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(dst)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o640 {
			t.Fatalf("published mode = %v, want the source's 0640", info.Mode().Perm())
		}
	}
}

func TestPublishNewReportsOtherLinkErrors(t *testing.T) {
	dir := t.TempDir()
	err := PublishNew(filepath.Join(dir, "missing"), filepath.Join(dir, "published"))
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("PublishNew from a missing source: err = %v, want fs.ErrNotExist", err)
	}
	if _, statErr := os.Stat(filepath.Join(dir, "published")); !errors.Is(statErr, fs.ErrNotExist) {
		t.Fatalf("a failed publish left a target behind: %v", statErr)
	}
}

// os.IsExist does not unwrap, unlike errors.Is: callers that test the result
// of PublishNew with it (the historical form of the check) must still see an
// existing target on both paths.
func TestPublishNewExistingTargetSatisfiesOsIsExist(t *testing.T) {
	for _, tc := range []struct {
		name   string
		noLink bool
	}{{"hard link", false}, {"copy fallback", true}} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.noLink {
				refuseHardLinks(t)
			}
			dir := t.TempDir()
			src := writeSource(t, dir, "second\n", 0o644)
			dst := filepath.Join(dir, "published")
			if err := os.WriteFile(dst, []byte("first\n"), 0o644); err != nil {
				t.Fatal(err)
			}

			err := PublishNew(src, dst)
			if !os.IsExist(err) {
				t.Fatalf("os.IsExist(%v) = false, want true", err)
			}
			if !errors.Is(err, fs.ErrExist) {
				t.Fatalf("errors.Is(%v, fs.ErrExist) = false, want true", err)
			}
		})
	}
}
