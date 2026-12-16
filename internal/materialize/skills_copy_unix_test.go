//go:build !windows

package materialize

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestRunCopyModeFIFOInSourceSkipsTheSkill(t *testing.T) {
	f := newCopyFixture(t)
	good := f.skill("good", skillFiles("good\n"))
	piped := f.skill("piped", skillFiles("piped\n"))
	if err := syscall.Mkfifo(filepath.Join(piped.Source, "pipe"), 0o644); err != nil {
		t.Fatal(err)
	}
	res := f.run(f.request(DeliverCopy, good, piped))
	if len(res.Created) != 1 || res.Created[0] != "good" {
		t.Errorf("Created = %v", res.Created)
	}
	if len(res.Skipped) != 1 || res.Skipped[0].Name != "piped" || !strings.Contains(res.Skipped[0].Reason, "not a regular file") {
		t.Errorf("Skipped = %+v", res.Skipped)
	}
	if len(res.Warnings) != 1 {
		t.Errorf("Warnings = %v", res.Warnings)
	}
	if _, err := os.Lstat(filepath.Join(f.sink, "piped")); !os.IsNotExist(err) {
		t.Errorf("piped left an entry: %v", err)
	}
	assertNoTempNames(t, f.sink)
}

func TestRunCopyModeWriteFailureLeavesNoTempName(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("directory permissions do not bind root")
	}
	f := newCopyFixture(t)
	alpha := f.skill("alpha", skillFiles("alpha\n"))
	if err := os.MkdirAll(f.sink, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(f.sink, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(f.sink, 0o755) })

	res := f.run(f.request(DeliverCopy, alpha))
	if len(res.Created) != 0 || len(res.Warnings) == 0 {
		t.Errorf("result = %+v, want a warning and nothing created", res)
	}
	if err := os.Chmod(f.sink, 0o755); err != nil {
		t.Fatal(err)
	}
	assertNoTempNames(t, f.sink)
	if _, err := os.Lstat(filepath.Join(f.sink, "alpha")); !os.IsNotExist(err) {
		t.Errorf("a half-written entry exists: %v", err)
	}
}
