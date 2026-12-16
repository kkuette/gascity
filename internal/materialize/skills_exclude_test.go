package materialize

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"
)

const (
	testExcludeStartMarker = "# >>> gas city generated skill entries"
	testExcludeEndMarker   = "# <<< gas city generated skill entries"
)

func requireGitBinary(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skipf("git binary not available: %v", err)
	}
}

func runGitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s in %s: %v\n%s", strings.Join(args, " "), dir, err, out)
	}
	return string(out)
}

func initExcludeTestRepo(t *testing.T) string {
	t.Helper()
	requireGitBinary(t)
	repo := filepath.Join(t.TempDir(), "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	runGitIn(t, repo, "init", "-q")
	return repo
}

func excludeTestSource(t *testing.T, names ...string) (string, []SkillEntry) {
	t.Helper()
	root := filepath.Join(t.TempDir(), "skills-src")
	entries := make([]SkillEntry, 0, len(names))
	for _, name := range names {
		mkSkill(t, root, name)
		entries = append(entries, SkillEntry{Name: name, Source: filepath.Join(root, name), Origin: "test"})
	}
	return root, entries
}

func excludeTestSink(repo, provider string) string {
	rel, ok := VendorSink(provider)
	if !ok {
		panic("provider has no sink: " + provider)
	}
	return filepath.Join(repo, filepath.FromSlash(rel))
}

func readExcludeTestFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading %s: %v", path, err)
	}
	return string(data)
}

func excludeBlockEntries(t *testing.T, content string) []string {
	t.Helper()
	inBlock := false
	var out []string
	for _, line := range strings.Split(content, "\n") {
		switch line {
		case testExcludeStartMarker:
			if inBlock {
				t.Fatalf("duplicate start marker in exclude file:\n%s", content)
			}
			inBlock = true
		case testExcludeEndMarker:
			if !inBlock {
				t.Fatalf("end marker without start in exclude file:\n%s", content)
			}
			inBlock = false
		default:
			if inBlock {
				out = append(out, line)
			}
		}
	}
	if inBlock {
		t.Fatalf("unterminated block in exclude file:\n%s", content)
	}
	return out
}

func assertExcludeBlock(t *testing.T, excludePath string, want []string) {
	t.Helper()
	got := excludeBlockEntries(t, readExcludeTestFile(t, excludePath))
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("exclude block entries at %s:\n got: %#v\nwant: %#v", excludePath, got, want)
	}
}

func assertStatusCleanOf(t *testing.T, dir string, forbidden ...string) {
	t.Helper()
	status := runGitIn(t, dir, "status", "--porcelain")
	for _, bad := range forbidden {
		if strings.Contains(status, bad) {
			t.Errorf("git status in %s lists %q:\n%s", dir, bad, status)
		}
	}
}

// Plan verification test 1: simple repository, link mode, two providers.
func TestRunGitExcludeSimpleRepoLinkModeTwoProviders(t *testing.T) {
	t.Parallel()
	repo := initExcludeTestRepo(t)
	gitignorePath := filepath.Join(repo, ".gitignore")
	gitignoreBefore := []byte(".gc/\n.beads/*\n!.beads/identity.toml\nhooks/\n")
	if err := os.WriteFile(gitignorePath, gitignoreBefore, 0o644); err != nil {
		t.Fatal(err)
	}
	src, desired := excludeTestSource(t, "core.gc-city", "core.gc-work")

	for _, provider := range []string{"claude", "gemini"} {
		res, err := Run(Request{
			SinkDir:    excludeTestSink(repo, provider),
			Desired:    desired,
			OwnedRoots: []string{src},
		})
		if err != nil {
			t.Fatalf("Run(%s): %v", provider, err)
		}
		if len(res.Warnings) != 0 {
			t.Errorf("Run(%s) warnings = %v", provider, res.Warnings)
		}
	}

	wantBlock := []string{
		"/.claude/skills/.gc-skill-ownership.json",
		"/.claude/skills/core.gc-city",
		"/.claude/skills/core.gc-work",
		"/.gemini/skills/.gc-skill-ownership.json",
		"/.gemini/skills/core.gc-city",
		"/.gemini/skills/core.gc-work",
	}
	assertExcludeBlock(t, filepath.Join(repo, ".git", "info", "exclude"), wantBlock)
	if got := readExcludeTestFile(t, gitignorePath); got != string(gitignoreBefore) {
		t.Errorf(".gitignore changed:\n got: %q\nwant: %q", got, string(gitignoreBefore))
	}
	assertStatusCleanOf(t, repo, ".claude", ".gemini")
}

// Plan verification test 2: copy mode, two providers, and link/copy switch.
func TestRunGitExcludeCopyModeAndModeSwitch(t *testing.T) {
	t.Parallel()
	t.Run("two providers in copy mode", func(t *testing.T) {
		t.Parallel()
		repo := initExcludeTestRepo(t)
		src, desired := excludeTestSource(t, "skill-one")
		sinkClaude := excludeTestSink(repo, "claude")
		sinkCodex := excludeTestSink(repo, "codex")
		if _, err := Run(Request{
			SinkDir:    sinkClaude,
			Desired:    desired,
			OwnedRoots: []string{src},
			Delivery:   DeliverCopy,
		}); err != nil {
			t.Fatalf("Run(claude copy): %v", err)
		}
		if _, err := Run(Request{
			SinkDir:    sinkCodex,
			Desired:    desired,
			OwnedRoots: []string{src},
			Delivery:   DeliverCopy,
		}); err != nil {
			t.Fatalf("Run(codex copy): %v", err)
		}
		for _, sink := range []string{sinkClaude, sinkCodex} {
			info, err := os.Lstat(filepath.Join(sink, "skill-one"))
			if err != nil {
				t.Fatalf("lstat copy %s: %v", sink, err)
			}
			if !info.IsDir() {
				t.Errorf("copy entry in %s is not a directory (mode %v)", sink, info.Mode())
			}
		}
		excludePath := filepath.Join(repo, ".git", "info", "exclude")
		assertExcludeBlock(t, excludePath, []string{
			"/.agents/skills/.gc-skill-ownership.json",
			"/.agents/skills/skill-one",
			"/.claude/skills/.gc-skill-ownership.json",
			"/.claude/skills/skill-one",
		})
		for _, line := range excludeBlockEntries(t, readExcludeTestFile(t, excludePath)) {
			for _, whole := range []string{"/.claude/skills/", "/.agents/skills/"} {
				if line == whole || line == strings.TrimSuffix(whole, "/") {
					t.Errorf("block contains whole-sink line %q", line)
				}
			}
		}
		assertStatusCleanOf(t, repo, ".claude", ".agents")
	})

	t.Run("link and copy switch keeps one line", func(t *testing.T) {
		t.Parallel()
		repo := initExcludeTestRepo(t)
		src, desired := excludeTestSource(t, "skill-one")
		sink := excludeTestSink(repo, "claude")
		excludePath := filepath.Join(repo, ".git", "info", "exclude")
		want := []string{
			"/.claude/skills/.gc-skill-ownership.json",
			"/.claude/skills/skill-one",
		}
		run := func(delivery Delivery) {
			t.Helper()
			if _, err := Run(Request{
				SinkDir:    sink,
				Desired:    desired,
				OwnedRoots: []string{src},
				Delivery:   delivery,
			}); err != nil {
				t.Fatalf("Run(delivery=%v): %v", delivery, err)
			}
			assertExcludeBlock(t, excludePath, want)
			assertStatusCleanOf(t, repo, ".claude")
		}
		run(DeliverCopy)
		run(DeliverLink)
		if info, err := os.Lstat(filepath.Join(sink, "skill-one")); err != nil || info.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("after copy->link entry is not a symlink: info=%v err=%v", info, err)
		}
		run(DeliverCopy)
		if info, err := os.Lstat(filepath.Join(sink, "skill-one")); err != nil || !info.IsDir() {
			t.Fatalf("after link->copy entry is not a directory: info=%v err=%v", info, err)
		}
	})
}

// Plan verification test 3: a hand-placed skill stays visible and committable.
func TestRunGitExcludeHandPlacedSkillStaysVisible(t *testing.T) {
	t.Parallel()
	repo := initExcludeTestRepo(t)
	src, desired := excludeTestSource(t, "gc-generated")
	sink := excludeTestSink(repo, "claude")
	handRel := filepath.Join(".claude", "skills", "my-skill", "SKILL.md")
	handPath := filepath.Join(repo, handRel)
	if err := os.MkdirAll(filepath.Dir(handPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(handPath, []byte("---\nname: my-skill\n---\nhand placed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Run(Request{SinkDir: sink, Desired: desired, OwnedRoots: []string{src}}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	excludePath := filepath.Join(repo, ".git", "info", "exclude")
	for _, line := range excludeBlockEntries(t, readExcludeTestFile(t, excludePath)) {
		if strings.Contains(line, "my-skill") {
			t.Errorf("hand-placed skill listed in block: %q", line)
		}
	}
	status := runGitIn(t, repo, "status", "--porcelain")
	if !strings.Contains(status, ".claude") {
		t.Errorf("status does not show the hand-placed skill:\n%s", status)
	}
	statusAll := runGitIn(t, repo, "status", "--porcelain", "-uall")
	if !strings.Contains(statusAll, "my-skill") {
		t.Errorf("status -uall does not show the hand-placed skill:\n%s", statusAll)
	}
	if strings.Contains(status, "gc-generated") {
		t.Errorf("status lists the generated entry:\n%s", status)
	}
	if err := exec.Command("git", "-C", repo, "add", "--", filepath.ToSlash(handRel)).Run(); err != nil {
		t.Fatalf("git add hand-placed skill: %v", err)
	}
}

// Plan verification test 4: pruning removes paths and an empty block.
func TestRunGitExcludePruningRemovesLinesAndEmptyBlock(t *testing.T) {
	t.Parallel()
	repo := initExcludeTestRepo(t)
	excludePath := filepath.Join(repo, ".git", "info", "exclude")
	userContent := "# mine\n*.log\n"
	if err := os.WriteFile(excludePath, []byte(userContent), 0o644); err != nil {
		t.Fatal(err)
	}
	src, desired := excludeTestSource(t, "alpha", "beta")
	sink := excludeTestSink(repo, "claude")

	if _, err := Run(Request{SinkDir: sink, Desired: desired, OwnedRoots: []string{src}}); err != nil {
		t.Fatalf("Run(both): %v", err)
	}
	assertExcludeBlock(t, excludePath, []string{
		"/.claude/skills/.gc-skill-ownership.json",
		"/.claude/skills/alpha",
		"/.claude/skills/beta",
	})

	if _, err := Run(Request{SinkDir: sink, Desired: desired[:1], OwnedRoots: []string{src}}); err != nil {
		t.Fatalf("Run(alpha): %v", err)
	}
	assertExcludeBlock(t, excludePath, []string{
		"/.claude/skills/.gc-skill-ownership.json",
		"/.claude/skills/alpha",
	})
	if !strings.Contains(readExcludeTestFile(t, excludePath), userContent) {
		t.Errorf("user lines changed after pruning beta")
	}

	if _, err := Run(Request{SinkDir: sink, OwnedRoots: []string{src}}); err != nil {
		t.Fatalf("Run(none): %v", err)
	}
	got := readExcludeTestFile(t, excludePath)
	if got != userContent {
		t.Errorf("exclude after pruning all = %q, want only user content %q", got, userContent)
	}
	if _, err := os.Stat(filepath.Join(sink, ownershipManifestFile)); !os.IsNotExist(err) {
		t.Errorf("empty ownership manifest still present: err=%v", err)
	}
	assertStatusCleanOf(t, repo, ".claude")
}

// Plan verification test 5: a second pass leaves bytes and mtime unchanged.
func TestRunGitExcludeSecondPassIsIdempotent(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		delivery Delivery
	}{
		{"link", DeliverLink},
		{"copy", DeliverCopy},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			repo := initExcludeTestRepo(t)
			src, desired := excludeTestSource(t, "alpha")
			sink := excludeTestSink(repo, "claude")
			req := Request{SinkDir: sink, Desired: desired, OwnedRoots: []string{src}, Delivery: tc.delivery}
			if _, err := Run(req); err != nil {
				t.Fatalf("first Run: %v", err)
			}
			excludePath := filepath.Join(repo, ".git", "info", "exclude")
			infoDir := filepath.Dir(excludePath)
			beforeBytes := readExcludeTestFile(t, excludePath)
			past := time.Now().Add(-48 * time.Hour)
			if err := os.Chtimes(excludePath, past, past); err != nil {
				t.Fatal(err)
			}
			beforeInfo, err := os.Stat(excludePath)
			if err != nil {
				t.Fatal(err)
			}
			entriesBefore, err := os.ReadDir(infoDir)
			if err != nil {
				t.Fatal(err)
			}

			res, err := Run(req)
			if err != nil {
				t.Fatalf("second Run: %v", err)
			}
			if len(res.Warnings) != 0 {
				t.Errorf("second Run warnings = %v", res.Warnings)
			}
			if got := readExcludeTestFile(t, excludePath); got != beforeBytes {
				t.Errorf("exclude bytes changed on second pass:\n got: %q\nwant: %q", got, beforeBytes)
			}
			afterInfo, err := os.Stat(excludePath)
			if err != nil {
				t.Fatal(err)
			}
			if !afterInfo.ModTime().Equal(beforeInfo.ModTime()) {
				t.Errorf("exclude mtime changed on second pass: %v -> %v", beforeInfo.ModTime(), afterInfo.ModTime())
			}
			entriesAfter, err := os.ReadDir(infoDir)
			if err != nil {
				t.Fatal(err)
			}
			var namesBefore, namesAfter []string
			for _, e := range entriesBefore {
				namesBefore = append(namesBefore, e.Name())
			}
			for _, e := range entriesAfter {
				namesAfter = append(namesAfter, e.Name())
				if strings.HasPrefix(e.Name(), "exclude.tmp.") {
					t.Errorf("temporary file left behind: %s", e.Name())
				}
			}
			if !reflect.DeepEqual(namesAfter, namesBefore) {
				t.Errorf("info dir entries changed: %v -> %v", namesBefore, namesAfter)
			}
		})
	}
}

// Plan verification test 6: user lines before and after the block survive in place.
func TestRunGitExcludeUserLinesSurvive(t *testing.T) {
	t.Parallel()
	repo := initExcludeTestRepo(t)
	src, desired := excludeTestSource(t, "alpha", "beta")
	sink := excludeTestSink(repo, "claude")
	excludePath := filepath.Join(repo, ".git", "info", "exclude")
	if _, err := Run(Request{SinkDir: sink, Desired: desired, OwnedRoots: []string{src}}); err != nil {
		t.Fatalf("first Run: %v", err)
	}
	block := readExcludeTestFile(t, excludePath)
	before := "# user top\n*.log\n\n"
	after := "\n# user bottom\nbuild/\n"
	if err := os.WriteFile(excludePath, []byte(before+block+after), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Run(Request{SinkDir: sink, Desired: desired[:1], OwnedRoots: []string{src}}); err != nil {
		t.Fatalf("second Run: %v", err)
	}
	got := readExcludeTestFile(t, excludePath)
	if !strings.HasPrefix(got, before) {
		t.Errorf("user lines before block changed:\n got: %q\nwant prefix: %q", got, before)
	}
	if !strings.HasSuffix(got, after) {
		t.Errorf("user lines after block changed:\n got: %q\nwant suffix: %q", got, after)
	}
	assertExcludeBlock(t, excludePath, []string{
		"/.claude/skills/.gc-skill-ownership.json",
		"/.claude/skills/alpha",
	})
}

// Plan verification test 7: user replacement of a recorded gc entry.
func TestRunGitExcludeStaleRecordAndUserReplacement(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		replace func(t *testing.T, entryPath string) string
		check   func(t *testing.T, entryPath, token string)
	}{
		{
			name: "regular file",
			replace: func(t *testing.T, entryPath string) string {
				t.Helper()
				if err := os.Remove(entryPath); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(entryPath, []byte("mine\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				return ""
			},
			check: func(t *testing.T, entryPath, _ string) {
				t.Helper()
				if got := readExcludeTestFile(t, entryPath); got != "mine\n" {
					t.Errorf("user file changed: %q", got)
				}
			},
		},
		{
			name: "directory",
			replace: func(t *testing.T, entryPath string) string {
				t.Helper()
				if err := os.Remove(entryPath); err != nil {
					t.Fatal(err)
				}
				if err := os.MkdirAll(entryPath, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(entryPath, "note.md"), []byte("mine\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				return ""
			},
			check: func(t *testing.T, entryPath, _ string) {
				t.Helper()
				if got := readExcludeTestFile(t, filepath.Join(entryPath, "note.md")); got != "mine\n" {
					t.Errorf("user directory content changed: %q", got)
				}
			},
		},
		{
			name: "external symlink",
			replace: func(t *testing.T, entryPath string) string {
				t.Helper()
				target := filepath.Join(t.TempDir(), "external-skill")
				if err := os.MkdirAll(target, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(target, "SKILL.md"), []byte("mine\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				if err := os.Remove(entryPath); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(target, entryPath); err != nil {
					t.Fatal(err)
				}
				return target
			},
			check: func(t *testing.T, entryPath, target string) {
				t.Helper()
				got, err := os.Readlink(entryPath)
				if err != nil {
					t.Fatalf("readlink user symlink: %v", err)
				}
				if got != target {
					t.Errorf("user symlink retargeted to %q, want %q", got, target)
				}
			},
		},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			repo := initExcludeTestRepo(t)
			src, desired := excludeTestSource(t, "alpha", "beta")
			sink := excludeTestSink(repo, "claude")
			excludePath := filepath.Join(repo, ".git", "info", "exclude")
			req := Request{SinkDir: sink, Desired: desired, OwnedRoots: []string{src}}
			if _, err := Run(req); err != nil {
				t.Fatalf("first Run: %v", err)
			}
			entryPath := filepath.Join(sink, "alpha")
			target := tc.replace(t, entryPath)

			res, err := Run(req)
			if err != nil {
				t.Fatalf("second Run: %v", err)
			}
			if got := skippedToNames(res.Skipped); !reflect.DeepEqual(got, []string{"alpha"}) {
				t.Errorf("Skipped = %v, want [alpha]", got)
			}
			for _, line := range excludeBlockEntries(t, readExcludeTestFile(t, excludePath)) {
				if line == "/.claude/skills/alpha" {
					t.Errorf("replaced user entry is still ignored: %q", line)
				}
			}
			assertExcludeBlock(t, excludePath, []string{
				"/.claude/skills/.gc-skill-ownership.json",
				"/.claude/skills/beta",
			})
			manifest := loadOwnershipManifest(sink)
			if _, ok := manifest.Targets["alpha"]; ok {
				t.Errorf("stale Targets record kept for alpha")
			}
			if _, ok := manifest.Copies["alpha"]; ok {
				t.Errorf("stale Copies record kept for alpha")
			}
			status := runGitIn(t, repo, "status", "--porcelain", "-uall")
			if !strings.Contains(status, "alpha") {
				t.Errorf("user replacement not visible in git status:\n%s", status)
			}
			if strings.Contains(status, "beta") {
				t.Errorf("generated beta appears in git status:\n%s", status)
			}
			tc.check(t, entryPath, target)
		})
	}
}

// Plan verification test 8: outside a git repository nothing is written or reported.
func TestRunGitExcludeOutsideRepoWritesNothing(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	src, desired := excludeTestSource(t, "alpha")
	sink := filepath.Join(base, "scope", ".claude", "skills")
	res, err := Run(Request{SinkDir: sink, Desired: desired, OwnedRoots: []string{src}})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(res.Warnings) != 0 {
		t.Errorf("warnings outside git = %v", res.Warnings)
	}
	if _, err := os.Lstat(filepath.Join(base, "scope", ".git")); !os.IsNotExist(err) {
		t.Errorf(".git created outside repository: err=%v", err)
	}
	if _, err := os.Lstat(filepath.Join(base, "scope", ".git", "info", "exclude")); !os.IsNotExist(err) {
		t.Errorf("info/exclude created outside repository: err=%v", err)
	}
	var excludeFiles []string
	err = filepath.WalkDir(base, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() && d.Name() == "exclude" {
			excludeFiles = append(excludeFiles, p)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(excludeFiles) != 0 {
		t.Errorf("exclude files created outside git: %v", excludeFiles)
	}
	checkSymlink(t, filepath.Join(sink, "alpha"), filepath.Join(src, "alpha"))
}

// Plan verification test 9: sink under a subdirectory of the repository.
func TestRunGitExcludeSubdirectoryOfRepo(t *testing.T) {
	t.Parallel()
	repo := initExcludeTestRepo(t)
	city := filepath.Join(repo, "city")
	if err := os.MkdirAll(city, 0o755); err != nil {
		t.Fatal(err)
	}
	src, desired := excludeTestSource(t, "alpha")
	sink := filepath.Join(city, ".claude", "skills")
	if _, err := Run(Request{SinkDir: sink, Desired: desired, OwnedRoots: []string{src}}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	assertExcludeBlock(t, filepath.Join(repo, ".git", "info", "exclude"), []string{
		"/city/.claude/skills/.gc-skill-ownership.json",
		"/city/.claude/skills/alpha",
	})
	assertStatusCleanOf(t, repo, ".claude")
	assertStatusCleanOf(t, city, ".claude")
}

// Plan verification test 10: linked worktree writes to the common git dir.
func TestRunGitExcludeLinkedWorktree(t *testing.T) {
	t.Parallel()
	requireGitBinary(t)
	mainRepo := initExcludeTestRepo(t)
	if err := os.WriteFile(filepath.Join(mainRepo, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitIn(t, mainRepo, "add", "--", "README.md")
	runGitIn(t, mainRepo, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "init")
	wt := filepath.Join(t.TempDir(), "wt")
	runGitIn(t, mainRepo, "worktree", "add", "-q", "--detach", wt)

	adminDir := filepath.Join(mainRepo, ".git", "worktrees", filepath.Base(wt))
	adminBefore := snapshotTree(t, adminDir)

	src, desired := excludeTestSource(t, "alpha")
	sink := filepath.Join(wt, ".claude", "skills")
	res, err := Run(Request{SinkDir: sink, Desired: desired, OwnedRoots: []string{src}})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(res.Warnings) != 0 {
		t.Errorf("warnings = %v", res.Warnings)
	}
	adminAfter := snapshotTree(t, adminDir)
	if !reflect.DeepEqual(adminBefore, adminAfter) {
		t.Errorf("worktree admin dir changed:\nbefore: %v\nafter:  %v", adminBefore, adminAfter)
	}
	excludePath := filepath.Join(mainRepo, ".git", "info", "exclude")
	assertExcludeBlock(t, excludePath, []string{
		"/.claude/skills/.gc-skill-ownership.json",
		"/.claude/skills/alpha",
	})
	assertStatusCleanOf(t, wt, ".claude")
}

// Plan verification test 11: a name with git pattern metacharacters.
func TestRunGitExcludeEscapesSpecialName(t *testing.T) {
	t.Parallel()
	repo := initExcludeTestRepo(t)
	src, desired := excludeTestSource(t, "a*b")
	sink := excludeTestSink(repo, "claude")
	sibling := filepath.Join(sink, "axb")
	if err := os.MkdirAll(sibling, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sibling, "SKILL.md"), []byte("hand placed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Run(Request{SinkDir: sink, Desired: desired, OwnedRoots: []string{src}}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	excludePath := filepath.Join(repo, ".git", "info", "exclude")
	assertExcludeBlock(t, excludePath, []string{
		"/.claude/skills/.gc-skill-ownership.json",
		`/.claude/skills/a\*b`,
	})
	status := runGitIn(t, repo, "status", "--porcelain", "-uall")
	if !strings.Contains(status, "axb") {
		t.Errorf("sibling axb hidden by escaped pattern:\n%s", status)
	}
	if strings.Contains(status, "a*b") {
		t.Errorf("generated a*b listed by status:\n%s", status)
	}
}

// Plan verification test 12: DryRun writes nothing and creates no info dir.
func TestRunGitExcludeDryRunWritesNothing(t *testing.T) {
	t.Parallel()
	repo := initExcludeTestRepo(t)
	infoDir := filepath.Join(repo, ".git", "info")
	if err := os.RemoveAll(infoDir); err != nil {
		t.Fatal(err)
	}
	src, desired := excludeTestSource(t, "alpha")
	sink := excludeTestSink(repo, "claude")
	res, err := Run(Request{
		SinkDir:    sink,
		Desired:    desired,
		OwnedRoots: []string{src},
		DryRun:     true,
	})
	if err != nil {
		t.Fatalf("DryRun: %v", err)
	}
	if len(res.Warnings) != 0 {
		t.Errorf("DryRun warnings = %v", res.Warnings)
	}
	if _, err := os.Lstat(infoDir); !os.IsNotExist(err) {
		t.Errorf("DryRun created .git/info: err=%v", err)
	}
	if _, err := os.Lstat(sink); !os.IsNotExist(err) {
		t.Errorf("DryRun created sink: err=%v", err)
	}
}

// Plan verification test 13: write failure and malformed inputs are non-fatal.
func TestRunGitExcludeFailuresAndMalformedInput(t *testing.T) {
	t.Parallel()

	t.Run("write failure leaves warning and delivers skills", func(t *testing.T) {
		t.Parallel()
		repo := initExcludeTestRepo(t)
		infoDir := filepath.Join(repo, ".git", "info")
		if err := os.RemoveAll(infoDir); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(infoDir, []byte("blocker\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		src, desired := excludeTestSource(t, "alpha")
		sink := excludeTestSink(repo, "claude")
		res, err := Run(Request{SinkDir: sink, Desired: desired, OwnedRoots: []string{src}})
		if err != nil {
			t.Fatalf("Run returned fatal error on exclude write failure: %v", err)
		}
		if len(res.Warnings) == 0 {
			t.Errorf("write failure produced no warning")
		}
		checkSymlink(t, filepath.Join(sink, "alpha"), filepath.Join(src, "alpha"))
		if got := readExcludeTestFile(t, infoDir); got != "blocker\n" {
			t.Errorf(".git/info changed despite being a regular file: %q", got)
		}
	})

	for _, tc := range []struct {
		name    string
		content string
	}{
		{"malformed git file", "not a gitdir pointer\n"},
		{"missing gitdir target", "gitdir: does-not-exist\n"},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			base := t.TempDir()
			if err := os.WriteFile(filepath.Join(base, ".git"), []byte(tc.content), 0o644); err != nil {
				t.Fatal(err)
			}
			src, desired := excludeTestSource(t, "alpha")
			sink := filepath.Join(base, ".claude", "skills")
			res, err := Run(Request{SinkDir: sink, Desired: desired, OwnedRoots: []string{src}})
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
			if len(res.Warnings) != 0 {
				t.Errorf("malformed .git produced warnings: %v", res.Warnings)
			}
			checkSymlink(t, filepath.Join(sink, "alpha"), filepath.Join(src, "alpha"))
			if _, err := os.Lstat(filepath.Join(base, "does-not-exist")); !os.IsNotExist(err) {
				t.Errorf("resolved missing gitdir target was created: err=%v", err)
			}
		})
	}

	for _, tc := range []struct {
		name    string
		content string
	}{
		{
			name:    "duplicate start marker",
			content: testExcludeStartMarker + "\n/.x/one\n" + testExcludeStartMarker + "\n" + testExcludeEndMarker + "\n",
		},
		{
			name:    "duplicate end marker",
			content: testExcludeStartMarker + "\n" + testExcludeEndMarker + "\n" + testExcludeEndMarker + "\n",
		},
		{
			name:    "unmatched start marker",
			content: "# mine\n" + testExcludeStartMarker + "\n/.x/one\n",
		},
		{
			name:    "unmatched end marker",
			content: "# mine\n" + testExcludeEndMarker + "\n",
		},
		{
			name:    "end before start",
			content: testExcludeEndMarker + "\n" + testExcludeStartMarker + "\n",
		},
	} {
		tc := tc
		t.Run("malformed markers: "+tc.name, func(t *testing.T) {
			t.Parallel()
			repo := initExcludeTestRepo(t)
			excludePath := filepath.Join(repo, ".git", "info", "exclude")
			if err := os.WriteFile(excludePath, []byte(tc.content), 0o644); err != nil {
				t.Fatal(err)
			}
			src, desired := excludeTestSource(t, "alpha")
			sink := excludeTestSink(repo, "claude")
			res, err := Run(Request{SinkDir: sink, Desired: desired, OwnedRoots: []string{src}})
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
			if len(res.Warnings) == 0 {
				t.Errorf("malformed markers produced no warning")
			}
			if got := readExcludeTestFile(t, excludePath); got != tc.content {
				t.Errorf("malformed exclude file was modified:\n got: %q\nwant: %q", got, tc.content)
			}
			checkSymlink(t, filepath.Join(sink, "alpha"), filepath.Join(src, "alpha"))
		})
	}
}

// Plan verification test 14: two sinks share one block without dropping lines.
func TestRunGitExcludeTwoSinksShareBlock(t *testing.T) {
	t.Parallel()
	repo := initExcludeTestRepo(t)
	src, desired := excludeTestSource(t, "alpha", "beta")
	sinkClaude := excludeTestSink(repo, "claude")
	sinkAgents := excludeTestSink(repo, "codex")

	if _, err := Run(Request{SinkDir: sinkClaude, Desired: desired[:1], OwnedRoots: []string{src}}); err != nil {
		t.Fatalf("Run(claude): %v", err)
	}
	if _, err := Run(Request{SinkDir: sinkAgents, Desired: desired[1:], OwnedRoots: []string{src}}); err != nil {
		t.Fatalf("Run(codex): %v", err)
	}
	if _, err := Run(Request{SinkDir: sinkClaude, Desired: desired[:1], OwnedRoots: []string{src}}); err != nil {
		t.Fatalf("Run(claude again): %v", err)
	}
	excludePath := filepath.Join(repo, ".git", "info", "exclude")
	assertExcludeBlock(t, excludePath, []string{
		"/.agents/skills/.gc-skill-ownership.json",
		"/.agents/skills/beta",
		"/.claude/skills/.gc-skill-ownership.json",
		"/.claude/skills/alpha",
	})
	assertStatusCleanOf(t, repo, ".claude", ".agents")
}

func TestEscapeGitignoreName(t *testing.T) {
	t.Parallel()
	cases := map[string]string{
		"":             "",
		"plain":        "plain",
		"core.gc-work": "core.gc-work",
		"a*b":          `a\*b`,
		"a?b":          `a\?b`,
		"a[b]c":        `a\[b\]c`,
		`a\b`:          `a\\b`,
		"!lead":        `\!lead`,
		"#lead":        `\#lead`,
		"mid#not":      "mid#not",
		"mid!not":      "mid!not",
		" lead":        " lead",
		"trail ":       `trail\ `,
		"trail  ":      `trail\ \ `,
	}
	for in, want := range cases {
		if got := escapeGitignoreName(in); got != want {
			t.Errorf("escapeGitignoreName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestUpdateExcludeBlockAppendsAndPreservesBytes(t *testing.T) {
	t.Parallel()
	t.Run("creates info directory and block", func(t *testing.T) {
		t.Parallel()
		excludePath := filepath.Join(t.TempDir(), "git", "info", "exclude")
		changed, warn := updateExcludeBlock(excludePath, "/.claude/skills/", []string{"beta", "alpha", "alpha"})
		if !changed || warn != "" {
			t.Fatalf("changed=%v warn=%q, want true and empty", changed, warn)
		}
		want := testExcludeStartMarker + "\n" +
			"/.claude/skills/alpha\n" +
			"/.claude/skills/beta\n" +
			testExcludeEndMarker + "\n"
		if got := readExcludeTestFile(t, excludePath); got != want {
			t.Errorf("exclude =\n%q\nwant\n%q", got, want)
		}
	})

	t.Run("missing trailing newline inserts one before block", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		excludePath := filepath.Join(dir, "exclude")
		if err := os.WriteFile(excludePath, []byte("# mine"), 0o644); err != nil {
			t.Fatal(err)
		}
		changed, warn := updateExcludeBlock(excludePath, "/.claude/skills/", []string{"alpha"})
		if !changed || warn != "" {
			t.Fatalf("changed=%v warn=%q", changed, warn)
		}
		want := "# mine\n" + testExcludeStartMarker + "\n/.claude/skills/alpha\n" + testExcludeEndMarker + "\n"
		if got := readExcludeTestFile(t, excludePath); got != want {
			t.Errorf("exclude = %q, want %q", got, want)
		}
	})
}

func TestUpdateExcludeBlockReplacesOnlyOwnSinkLines(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	excludePath := filepath.Join(dir, "exclude")
	before := "# top\n*.log\n"
	after := "# bottom\nbuild/\n"
	existing := before + testExcludeStartMarker + "\n" +
		"/.agents/skills/beta\n" +
		"/.claude/skills/old\n" +
		testExcludeEndMarker + "\n" + after
	if err := os.WriteFile(excludePath, []byte(existing), 0o644); err != nil {
		t.Fatal(err)
	}
	changed, warn := updateExcludeBlock(excludePath, "/.claude/skills/", []string{"a*b"})
	if !changed || warn != "" {
		t.Fatalf("changed=%v warn=%q", changed, warn)
	}
	want := before + testExcludeStartMarker + "\n" +
		"/.agents/skills/beta\n" +
		`/.claude/skills/a\*b` + "\n" +
		testExcludeEndMarker + "\n" + after
	if got := readExcludeTestFile(t, excludePath); got != want {
		t.Errorf("exclude =\n%q\nwant\n%q", got, want)
	}

	past := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(excludePath, past, past); err != nil {
		t.Fatal(err)
	}
	infoBefore, err := os.Stat(excludePath)
	if err != nil {
		t.Fatal(err)
	}
	changed, warn = updateExcludeBlock(excludePath, "/.claude/skills/", []string{"a*b"})
	if changed || warn != "" {
		t.Fatalf("second call changed=%v warn=%q, want false and empty", changed, warn)
	}
	infoAfter, err := os.Stat(excludePath)
	if err != nil {
		t.Fatal(err)
	}
	if !infoAfter.ModTime().Equal(infoBefore.ModTime()) {
		t.Errorf("unchanged update touched mtime: %v -> %v", infoBefore.ModTime(), infoAfter.ModTime())
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "exclude" {
		t.Errorf("unexpected files left in exclude dir: %v", entries)
	}
}

func TestUpdateExcludeBlockRemovesEmptyBlockAndKeepsUserLines(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	excludePath := filepath.Join(dir, "exclude")
	before := "# top\n"
	after := "# bottom\n"
	existing := before + testExcludeStartMarker + "\n" +
		"/.claude/skills/alpha\n" +
		testExcludeEndMarker + "\n" + after
	if err := os.WriteFile(excludePath, []byte(existing), 0o644); err != nil {
		t.Fatal(err)
	}
	changed, warn := updateExcludeBlock(excludePath, "/.claude/skills/", nil)
	if !changed || warn != "" {
		t.Fatalf("changed=%v warn=%q", changed, warn)
	}
	if got := readExcludeTestFile(t, excludePath); got != before+after {
		t.Errorf("exclude = %q, want %q", got, before+after)
	}
}

func TestUpdateExcludeBlockMalformedMarkersLeaveFileUntouched(t *testing.T) {
	t.Parallel()
	cases := map[string]string{
		"duplicate start":  testExcludeStartMarker + "\n/x\n" + testExcludeStartMarker + "\n" + testExcludeEndMarker + "\n",
		"unmatched start":  testExcludeStartMarker + "\n/x\n",
		"unmatched end":    testExcludeEndMarker + "\n",
		"end before start": testExcludeEndMarker + "\n" + testExcludeStartMarker + "\n",
	}
	for name, content := range cases {
		dir := t.TempDir()
		excludePath := filepath.Join(dir, "exclude")
		if err := os.WriteFile(excludePath, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		changed, warn := updateExcludeBlock(excludePath, "/.claude/skills/", []string{"alpha"})
		if changed || warn == "" {
			t.Errorf("%s: changed=%v warn=%q, want untouched with warning", name, changed, warn)
		}
		if got := readExcludeTestFile(t, excludePath); got != content {
			t.Errorf("%s: file modified: got %q want %q", name, got, content)
		}
	}
}

// sinkPrefixTestRepo is the repository root the sink prefix tests use.
const sinkPrefixTestRepo = "/tmp/example-repo"

// sinkPrefixInTestRepo is the block prefix reconcileGitExclude derives for
// absSink inside sinkPrefixTestRepo: sinkRepoRel, then
// escapeSinkRepoRelPrefix. A sink that is the repository root itself, or that
// escapes it, has no prefix.
func sinkPrefixInTestRepo(absSink string) (string, bool) {
	rel, ok := sinkRepoRel(sinkPrefixTestRepo, absSink)
	if !ok {
		return "", false
	}
	return escapeSinkRepoRelPrefix(rel), true
}

func TestSinkRepoRelPrefixRejectsRootAndOutside(t *testing.T) {
	t.Parallel()
	repo := sinkPrefixTestRepo
	if _, ok := sinkPrefixInTestRepo(repo); ok {
		t.Errorf("sink equal to repository root accepted")
	}
	if _, ok := sinkPrefixInTestRepo("/tmp/example-repo/../other"); ok {
		t.Errorf("sink outside repository accepted")
	}
	got, ok := sinkPrefixInTestRepo(filepath.Join(repo, "city", ".claude", "skills"))
	if !ok || got != "/city/.claude/skills/" {
		t.Errorf("nested sink prefix = %q ok=%v, want /city/.claude/skills/ true", got, ok)
	}
}

func TestFindEnclosingGitSubmoduleGitdirWithoutCommondir(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	sub := filepath.Join(base, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	gitdir := filepath.Join(base, ".git", "modules", "sub")
	if err := os.MkdirAll(gitdir, 0o755); err != nil {
		t.Fatal(err)
	}
	rel, err := filepath.Rel(sub, gitdir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, ".git"), []byte("gitdir: "+rel+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	repoTop, commonGitDir, ok := findEnclosingGit(filepath.Join(sub, "nested"))
	if !ok {
		t.Fatalf("findEnclosingGit returned ok=false for submodule gitdir without commondir")
	}
	if repoTop != sub {
		t.Errorf("repoTop = %q, want %q", repoTop, sub)
	}
	if commonGitDir != gitdir {
		t.Errorf("commonGitDir = %q, want %q", commonGitDir, gitdir)
	}
}

// setupLinkedWorktreeTestRepo creates a repository with one commit and adds a
// detached linked worktree beside it, returning both checkout roots.
func setupLinkedWorktreeTestRepo(t *testing.T) (mainRepo, wt string) {
	t.Helper()
	mainRepo = initExcludeTestRepo(t)
	if err := os.WriteFile(filepath.Join(mainRepo, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitIn(t, mainRepo, "add", "--", "README.md")
	runGitIn(t, mainRepo, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "init")
	wt = filepath.Join(t.TempDir(), "wt")
	runGitIn(t, mainRepo, "worktree", "add", "-q", "--detach", wt)
	return mainRepo, wt
}

func runExcludeTestPass(t *testing.T, sink string, desired []SkillEntry, roots []string) {
	t.Helper()
	res, err := Run(Request{SinkDir: sink, Desired: desired, OwnedRoots: roots})
	if err != nil {
		t.Fatalf("Run(%s): %v", sink, err)
	}
	if len(res.Warnings) != 0 {
		t.Errorf("Run(%s) warnings = %v", sink, res.Warnings)
	}
}

// TestRunGitExcludeMainAndLinkedWorktreesShareBlock: the main checkout and a
// linked worktree share one info/exclude file and one repository-relative
// sink prefix; after a pass in each tree, the block must hold every entry
// owned in either tree and both checkouts must be clean, in either order.
func TestRunGitExcludeMainAndLinkedWorktreesShareBlock(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		rootFirst bool
	}{
		{name: "root first", rootFirst: true},
		{name: "worktree first", rootFirst: false},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			mainRepo, wt := setupLinkedWorktreeTestRepo(t)
			rootSrc, rootDesired := excludeTestSource(t, "a", "b")
			wtSrc, wtDesired := excludeTestSource(t, "a", "c")
			rootSink := excludeTestSink(mainRepo, "claude")
			wtSink := excludeTestSink(wt, "claude")
			rootPass := func() { runExcludeTestPass(t, rootSink, rootDesired, []string{rootSrc}) }
			wtPass := func() { runExcludeTestPass(t, wtSink, wtDesired, []string{wtSrc}) }
			if tc.rootFirst {
				rootPass()
				wtPass()
			} else {
				wtPass()
				rootPass()
			}
			excludePath := filepath.Join(mainRepo, ".git", "info", "exclude")
			assertExcludeBlock(t, excludePath, []string{
				"/.claude/skills/.gc-skill-ownership.json",
				"/.claude/skills/a",
				"/.claude/skills/b",
				"/.claude/skills/c",
			})
			assertStatusCleanOf(t, mainRepo, ".claude")
			assertStatusCleanOf(t, wt, ".claude")
		})
	}
}

// TestRunGitExcludePrunesNameOnlyRemovedEverywhere: dropping a skill at the
// root removes it from the block while another worktree's skill stays ignored.
func TestRunGitExcludePrunesNameOnlyRemovedEverywhere(t *testing.T) {
	t.Parallel()
	mainRepo, wt := setupLinkedWorktreeTestRepo(t)
	rootSrc, rootDesired := excludeTestSource(t, "a", "b")
	wtSrc, wtDesired := excludeTestSource(t, "a", "c")
	rootSink := excludeTestSink(mainRepo, "claude")
	wtSink := excludeTestSink(wt, "claude")
	runExcludeTestPass(t, rootSink, rootDesired, []string{rootSrc})
	runExcludeTestPass(t, wtSink, wtDesired, []string{wtSrc})
	excludePath := filepath.Join(mainRepo, ".git", "info", "exclude")

	runExcludeTestPass(t, rootSink, rootDesired[:1], []string{rootSrc})
	assertExcludeBlock(t, excludePath, []string{
		"/.claude/skills/.gc-skill-ownership.json",
		"/.claude/skills/a",
		"/.claude/skills/c",
	})
	assertStatusCleanOf(t, mainRepo, ".claude")
	assertStatusCleanOf(t, wt, ".claude")

	runExcludeTestPass(t, wtSink, wtDesired, []string{wtSrc})
	assertExcludeBlock(t, excludePath, []string{
		"/.claude/skills/.gc-skill-ownership.json",
		"/.claude/skills/a",
		"/.claude/skills/c",
	})
	assertStatusCleanOf(t, mainRepo, ".claude")
	assertStatusCleanOf(t, wt, ".claude")
}

// TestRunGitExcludeStaleWorktreeDropsItsLines: a worktree whose directory is
// gone (stale gitdir) contributes no entries and raises no warning.
func TestRunGitExcludeStaleWorktreeDropsItsLines(t *testing.T) {
	t.Parallel()
	mainRepo, wt := setupLinkedWorktreeTestRepo(t)
	rootSrc, rootDesired := excludeTestSource(t, "a", "b")
	wtSrc, wtDesired := excludeTestSource(t, "a", "c")
	rootSink := excludeTestSink(mainRepo, "claude")
	wtSink := excludeTestSink(wt, "claude")
	runExcludeTestPass(t, rootSink, rootDesired, []string{rootSrc})
	runExcludeTestPass(t, wtSink, wtDesired, []string{wtSrc})
	excludePath := filepath.Join(mainRepo, ".git", "info", "exclude")
	assertExcludeBlock(t, excludePath, []string{
		"/.claude/skills/.gc-skill-ownership.json",
		"/.claude/skills/a",
		"/.claude/skills/b",
		"/.claude/skills/c",
	})

	if err := os.RemoveAll(wt); err != nil {
		t.Fatal(err)
	}
	runExcludeTestPass(t, rootSink, rootDesired, []string{rootSrc})
	assertExcludeBlock(t, excludePath, []string{
		"/.claude/skills/.gc-skill-ownership.json",
		"/.claude/skills/a",
		"/.claude/skills/b",
	})
	assertStatusCleanOf(t, mainRepo, ".claude")
}

// TestRunGitExcludeHandPlacedSkillStaysVisibleInBothWorkTrees: a hand-placed
// directory d in either checkout stays untracked and never enters the block.
func TestRunGitExcludeHandPlacedSkillStaysVisibleInBothWorkTrees(t *testing.T) {
	t.Parallel()
	mainRepo, wt := setupLinkedWorktreeTestRepo(t)
	rootSrc, rootDesired := excludeTestSource(t, "a", "b")
	wtSrc, wtDesired := excludeTestSource(t, "a", "c")
	rootSink := excludeTestSink(mainRepo, "claude")
	wtSink := excludeTestSink(wt, "claude")
	runExcludeTestPass(t, rootSink, rootDesired, []string{rootSrc})
	runExcludeTestPass(t, wtSink, wtDesired, []string{wtSrc})

	for _, sink := range []string{rootSink, wtSink} {
		hand := filepath.Join(sink, "d")
		if err := os.MkdirAll(hand, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(hand, "SKILL.md"), []byte("hand placed\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	runExcludeTestPass(t, rootSink, rootDesired, []string{rootSrc})
	runExcludeTestPass(t, wtSink, wtDesired, []string{wtSrc})

	excludePath := filepath.Join(mainRepo, ".git", "info", "exclude")
	assertExcludeBlock(t, excludePath, []string{
		"/.claude/skills/.gc-skill-ownership.json",
		"/.claude/skills/a",
		"/.claude/skills/b",
		"/.claude/skills/c",
	})
	for _, dir := range []string{mainRepo, wt} {
		status := runGitIn(t, dir, "status", "--porcelain", "-uall")
		if !strings.Contains(status, "d/SKILL.md") {
			t.Errorf("hand-placed skill not listed in %s:\n%s", dir, status)
		}
		for _, generated := range []string{"skills/a", "skills/b", "skills/c", ownershipManifestFile} {
			if strings.Contains(status, generated) {
				t.Errorf("generated entry %q listed in %s:\n%s", generated, dir, status)
			}
		}
	}
}

// TestRunGitExcludeEmptyWorktreeSinkKeepsMainLines: a worktree that removes
// its last skill keeps the main checkout's entries in the shared block.
func TestRunGitExcludeEmptyWorktreeSinkKeepsMainLines(t *testing.T) {
	t.Parallel()
	mainRepo, wt := setupLinkedWorktreeTestRepo(t)
	rootSrc, rootDesired := excludeTestSource(t, "a", "b")
	wtSrc, wtDesired := excludeTestSource(t, "c")
	rootSink := excludeTestSink(mainRepo, "claude")
	wtSink := excludeTestSink(wt, "claude")
	runExcludeTestPass(t, rootSink, rootDesired, []string{rootSrc})
	runExcludeTestPass(t, wtSink, wtDesired, []string{wtSrc})
	excludePath := filepath.Join(mainRepo, ".git", "info", "exclude")
	assertExcludeBlock(t, excludePath, []string{
		"/.claude/skills/.gc-skill-ownership.json",
		"/.claude/skills/a",
		"/.claude/skills/b",
		"/.claude/skills/c",
	})

	runExcludeTestPass(t, wtSink, nil, []string{wtSrc})
	if _, err := os.Lstat(filepath.Join(wtSink, ownershipManifestFile)); !os.IsNotExist(err) {
		t.Errorf("worktree manifest left behind after emptying sink: err=%v", err)
	}
	assertExcludeBlock(t, excludePath, []string{
		"/.claude/skills/.gc-skill-ownership.json",
		"/.claude/skills/a",
		"/.claude/skills/b",
	})
	assertStatusCleanOf(t, mainRepo, ".claude")
	assertStatusCleanOf(t, wt, ".claude")
}

// TestRepoWorkTreesEnumeratesMainAndLiveLinkedOnly checks the filesystem
// enumeration: main checkout, live linked worktree, skipped stale worktree,
// and a submodule-style gitdir named other than ".git" with no main tree.
func TestRepoWorkTreesEnumeratesMainAndLiveLinkedOnly(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	main := filepath.Join(base, "repo")
	commonGitDir := filepath.Join(main, ".git")
	if err := os.MkdirAll(commonGitDir, 0o755); err != nil {
		t.Fatal(err)
	}

	liveRoot := filepath.Join(base, "wt-live")
	liveAdmin := filepath.Join(commonGitDir, "worktrees", "live")
	if err := os.MkdirAll(liveRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(liveAdmin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(liveRoot, ".git"), []byte("gitdir: "+liveAdmin+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(liveAdmin, "gitdir"), []byte(filepath.Join(liveRoot, ".git")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	staleAdmin := filepath.Join(commonGitDir, "worktrees", "stale")
	if err := os.MkdirAll(staleAdmin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(staleAdmin, "gitdir"), []byte(filepath.Join(base, "wt-stale", ".git")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	got := repoWorkTrees(main, commonGitDir)
	want := []string{main, liveRoot}
	sort.Strings(want)
	if !reflect.DeepEqual(got, want) {
		t.Errorf("repoWorkTrees = %v, want %v", got, want)
	}

	subTop := filepath.Join(base, "sub")
	subCommon := filepath.Join(base, ".git", "modules", "sub")
	if err := os.MkdirAll(subTop, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(subCommon, 0o755); err != nil {
		t.Fatal(err)
	}
	got = repoWorkTrees(subTop, subCommon)
	if !reflect.DeepEqual(got, []string{subTop}) {
		t.Errorf("repoWorkTrees(submodule) = %v, want [%s]", got, subTop)
	}
}

// TestSinkRepoRelPrefixEscapesComponents: every slash-separated component of
// the sink's repository-relative path is escaped with the gitignore-name
// escaping, so pattern metacharacters match the literal directory.
func TestSinkRepoRelPrefixEscapesComponents(t *testing.T) {
	t.Parallel()
	repo := sinkPrefixTestRepo
	cases := []struct {
		name string
		rel  string
		want string
	}{
		{name: "plain", rel: filepath.Join("city", ".claude", "skills"), want: "/city/.claude/skills/"},
		{name: "brackets", rel: filepath.Join("rig[1]", ".claude", "skills"), want: `/rig\[1\]/.claude/skills/`},
		{name: "star", rel: filepath.Join("a*b", "skills"), want: `/a\*b/skills/`},
		{name: "trailing space", rel: filepath.Join("rig ", "skills"), want: `/rig\ /skills/`},
		{name: "leading bang", rel: filepath.Join("!rig", "skills"), want: `/\!rig/skills/`},
	}
	for _, tc := range cases {
		got, ok := sinkPrefixInTestRepo(filepath.Join(repo, tc.rel))
		if !ok || got != tc.want {
			t.Errorf("%s: sink prefix = %q ok=%v, want %q true", tc.name, got, ok, tc.want)
		}
	}
}

// TestRunGitExcludeEscapesSinkPrefix: a repository sub-directory named
// rig[1] must ignore only its own generated entries, not a sibling rig1.
func TestRunGitExcludeEscapesSinkPrefix(t *testing.T) {
	t.Parallel()
	repo := initExcludeTestRepo(t)
	sibling := filepath.Join(repo, "rig1", ".claude", "skills", "alpha")
	if err := os.MkdirAll(sibling, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sibling, "SKILL.md"), []byte("hand placed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	src, desired := excludeTestSource(t, "alpha")
	sink := filepath.Join(repo, "rig[1]", ".claude", "skills")
	runExcludeTestPass(t, sink, desired, []string{src})

	excludePath := filepath.Join(repo, ".git", "info", "exclude")
	assertExcludeBlock(t, excludePath, []string{
		`/rig\[1\]/.claude/skills/.gc-skill-ownership.json`,
		`/rig\[1\]/.claude/skills/alpha`,
	})
	status := runGitIn(t, repo, "status", "--porcelain", "-uall")
	if strings.Contains(status, "rig[1]") {
		t.Errorf("generated entries under rig[1] listed by status:\n%s", status)
	}
	if !strings.Contains(status, "rig1/.claude/skills/alpha/SKILL.md") {
		t.Errorf("sibling rig1 hand-placed entry hidden by prefix:\n%s", status)
	}
}

// TestRunGitExcludeEscapesTrailingSpaceInSinkPrefix: a directory name ending
// in a space is escaped so the anchored prefix matches its literal name.
func TestRunGitExcludeEscapesTrailingSpaceInSinkPrefix(t *testing.T) {
	t.Parallel()
	repo := initExcludeTestRepo(t)
	spaceDir := filepath.Join(repo, "rig ")
	if err := os.MkdirAll(spaceDir, 0o755); err != nil {
		t.Skipf("cannot create a directory with a trailing space here: %v", err)
	}
	src, desired := excludeTestSource(t, "alpha")
	sink := filepath.Join(spaceDir, ".claude", "skills")
	runExcludeTestPass(t, sink, desired, []string{src})

	excludePath := filepath.Join(repo, ".git", "info", "exclude")
	assertExcludeBlock(t, excludePath, []string{
		`/rig\ /.claude/skills/.gc-skill-ownership.json`,
		`/rig\ /.claude/skills/alpha`,
	})
	assertStatusCleanOf(t, repo, "rig ")
}

func TestOwnedSinkNamesFiltersOnDiskShape(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	ownedRoot := filepath.Join(base, "owned")
	if err := os.MkdirAll(filepath.Join(ownedRoot, "live"), 0o755); err != nil {
		t.Fatal(err)
	}
	external := filepath.Join(base, "external")
	if err := os.MkdirAll(external, 0o755); err != nil {
		t.Fatal(err)
	}
	danglingTarget := filepath.Join(base, "gone", "dangling-recorded")
	recordedOutside := filepath.Join(external, "recorded")
	sink := filepath.Join(base, "sink")
	if err := os.MkdirAll(sink, 0o755); err != nil {
		t.Fatal(err)
	}
	mustSymlink(t, filepath.Join(ownedRoot, "live"), filepath.Join(sink, "live"))
	mustSymlink(t, recordedOutside, filepath.Join(sink, "recorded"))
	mustSymlink(t, danglingTarget, filepath.Join(sink, "dangling-recorded"))
	mustSymlink(t, external, filepath.Join(sink, "external"))
	if err := os.WriteFile(filepath.Join(sink, "userfile"), []byte("u"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(sink, "userdir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(sink, "copied"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sink, "replaced"), []byte("u"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sink, ownershipManifestFile), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	manifest := ownershipManifest{
		Targets: map[string]string{
			"live":              filepath.Join(ownedRoot, "live"),
			"recorded":          recordedOutside,
			"dangling-recorded": danglingTarget,
			"external":          filepath.Join(external, "other"),
			"userfile":          filepath.Join(ownedRoot, "userfile"),
			"userdir":           filepath.Join(ownedRoot, "userdir"),
		},
		Copies: map[string]copyRecord{
			"copied":   {Fingerprint: "sha256:x"},
			"replaced": {Fingerprint: "sha256:y"},
		},
	}
	got := ownedSinkNames(sink, manifest, []string{ownedRoot})
	want := []string{
		ownershipManifestFile,
		"copied",
		"dangling-recorded",
		"live",
		"recorded",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("ownedSinkNames = %v, want %v", got, want)
	}
}
