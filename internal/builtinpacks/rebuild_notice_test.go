package builtinpacks

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReportInvalidCacheRebuildNamesDirectoryAndError(t *testing.T) {
	dir := t.TempDir()
	var out strings.Builder
	t.Cleanup(SetRebuildNoticeOutput(&out))

	ReportInvalidCacheRebuild(dir, errors.New("file pack.toml has mode -rw-rw-r--, expected -rw-r--r--"))

	got := out.String()
	for _, want := range []string{dir, "pack.toml", "-rw-rw-r--", "-rw-r--r--"} {
		if !strings.Contains(got, want) {
			t.Errorf("notice %q does not contain %q", got, want)
		}
	}
	if strings.Count(got, "\n") != 1 || !strings.HasSuffix(got, "\n") {
		t.Errorf("notice %q is not exactly one line", got)
	}
}

func TestReportInvalidCacheRebuildIsSilentForAbsentCache(t *testing.T) {
	var out strings.Builder
	t.Cleanup(SetRebuildNoticeOutput(&out))

	ReportInvalidCacheRebuild(filepath.Join(t.TempDir(), "missing"), errors.New("missing bundled pack cache marker"))

	if out.Len() != 0 {
		t.Fatalf("absent cache produced output %q, want none", out.String())
	}
}

func TestReportInvalidCacheRebuildIsSilentWithoutError(t *testing.T) {
	var out strings.Builder
	t.Cleanup(SetRebuildNoticeOutput(&out))

	ReportInvalidCacheRebuild(t.TempDir(), nil)

	if out.Len() != 0 {
		t.Fatalf("nil error produced output %q, want none", out.String())
	}
}

func TestReportInvalidCacheRebuildReportsPresentFile(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "cache")
	if err := os.WriteFile(dir, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	t.Cleanup(SetRebuildNoticeOutput(&out))

	ReportInvalidCacheRebuild(dir, errors.New("bundled pack cache root is not a directory"))

	if !strings.Contains(out.String(), dir) {
		t.Fatalf("notice %q does not name %q", out.String(), dir)
	}
}
