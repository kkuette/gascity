package packman

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/gastownhall/gascity/internal/builtinpacks"
)

// Several gc processes validate the same bundled-pack cache at once whenever a
// session starts. They serialize on the repo-cache lock, and the ones that wait
// must find the cache the first one finished, not write it again: every rewrite
// is a window in which a script running from the cache has its files replaced.

func countingMaterialize(t *testing.T, calls *atomic.Int64) {
	t.Helper()
	prev := materializeSyntheticRepo
	materializeSyntheticRepo = func(dst, repository, commit string) error {
		calls.Add(1)
		return builtinpacks.MaterializeSyntheticRepo(dst, repository, commit)
	}
	t.Cleanup(func() { materializeSyntheticRepo = prev })
	prevGit := runGit
	runGit = func(_ string, args ...string) (string, error) {
		return "", fmt.Errorf("unexpected git call for bundled pack: %v", args)
	}
	t.Cleanup(func() { runGit = prevGit })
}

func ensureConcurrently(t *testing.T, workers int, source, commit string) {
	t.Helper()
	var wg sync.WaitGroup
	errs := make([]error, workers)
	for i := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = EnsureRepoInCache("", source, commit)
		}()
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("EnsureRepoInCache worker %d: %v", i, err)
		}
	}
}

func TestEnsureRepoInCacheMaterializesOnceUnderConcurrentValidation(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("GC_HOME", filepath.Join(home, ".gc"))
	source := builtinpacks.MustSource("gastown")
	commit := canonicalBundledCommit(source)
	var calls atomic.Int64
	countingMaterialize(t, &calls)

	ensureConcurrently(t, 8, source, commit)

	if got := calls.Load(); got != 1 {
		t.Fatalf("materializations = %d, want 1 for 8 concurrent callers on an absent cache", got)
	}
}

func TestEnsureRepoInCacheDoesNotRewriteValidCacheUnderConcurrentValidation(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("GC_HOME", filepath.Join(home, ".gc"))
	source := builtinpacks.MustSource("gastown")
	commit := canonicalBundledCommit(source)
	cachePath, err := RepoCachePath(source, commit)
	if err != nil {
		t.Fatalf("RepoCachePath: %v", err)
	}
	if err := builtinpacks.MaterializeSyntheticRepo(cachePath, builtinpacks.Repository, commit); err != nil {
		t.Fatalf("MaterializeSyntheticRepo: %v", err)
	}
	before, err := os.Stat(cachePath)
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	var calls atomic.Int64
	countingMaterialize(t, &calls)

	ensureConcurrently(t, 8, source, commit)

	if got := calls.Load(); got != 0 {
		t.Fatalf("materializations = %d, want 0 for a valid cache", got)
	}
	after, err := os.Stat(cachePath)
	if err != nil {
		t.Fatalf("Stat after: %v", err)
	}
	if !os.SameFile(before, after) {
		t.Fatal("the cache directory was replaced although it was valid")
	}
}
