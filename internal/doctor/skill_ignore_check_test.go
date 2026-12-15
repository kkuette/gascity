package doctor

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gastownhall/gascity/internal/materialize"
)

// setupDoctorGitFixture prepares an isolated git environment for a test: it
// skips when git is unavailable, clears repository overrides inherited from
// the caller, points global config at a throwaway file, and returns a temp
// root below which git discovery cannot escape. Every fixture repo or plain
// directory created by the test lives under that root.
func setupDoctorGitFixture(t *testing.T) string {
	t.Helper()
	if _, err := runGit("", "--version"); err != nil {
		t.Skipf("git binary not available: %v", err)
	}
	for _, name := range []string{"GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_COMMON_DIR"} {
		if v, ok := os.LookupEnv(name); ok && v != "" {
			t.Setenv(name, "")
			if err := os.Unsetenv(name); err != nil {
				t.Fatal(err)
			}
		}
	}
	home := t.TempDir()
	base := t.TempDir()
	ceiling, err := filepath.EvalSymlinks(base)
	if err != nil {
		ceiling = base
	}
	t.Setenv("HOME", home)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(home, ".gitconfig"))
	t.Setenv("GIT_CEILING_DIRECTORIES", ceiling)
	return base
}

// doctorGit runs a git command expected to succeed in dir.
func doctorGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := runGit(dir, args...)
	if err != nil {
		t.Fatalf("git %s in %s: %v", strings.Join(args, " "), dir, err)
	}
	return out
}

// initDoctorGitRepo creates a git repository at dir and returns dir.
func initDoctorGitRepo(t *testing.T, dir string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	doctorGit(t, dir, "init", "-q")
	return dir
}

// makeDoctorSkillSource creates a source skill directory with a SKILL.md.
func makeDoctorSkillSource(t *testing.T, root, name string) string {
	t.Helper()
	dir := filepath.Join(root, name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	body := "---\nname: " + name + "\ndescription: test skill\n---\nbody\n"
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

// materializeDoctorSkill runs a real materialize pass for one skill into sink.
func materializeDoctorSkill(t *testing.T, sink, srcRoot, name string, delivery materialize.Delivery) {
	t.Helper()
	if _, err := materialize.Run(materialize.Request{
		SinkDir:    sink,
		Desired:    []materialize.SkillEntry{{Name: name, Source: filepath.Join(srcRoot, name), Origin: "test"}},
		OwnedRoots: []string{srcRoot},
		Delivery:   delivery,
	}); err != nil {
		t.Fatalf("materialize.Run(%s): %v", sink, err)
	}
}

// materializeDoctorSkillBeforeGit creates the generated entries with the real
// materializer in a directory that is not a git repository yet, then turns it
// into a git repository. That leaves generated entries with no exclude block,
// the state an existing city has after upgrading.
func materializeDoctorSkillBeforeGit(t *testing.T, repo, sink, srcRoot, name string, delivery materialize.Delivery) {
	t.Helper()
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	materializeDoctorSkill(t, sink, srcRoot, name, delivery)
	doctorGit(t, repo, "init", "-q")
}

func TestSkillIgnoreCheckReportsUnignoredLinkEntries(t *testing.T) {
	base := setupDoctorGitFixture(t)
	repo := filepath.Join(base, "repo")
	sink := filepath.Join(repo, ".claude", "skills")
	srcRoot := filepath.Join(base, "skills-src")
	makeDoctorSkillSource(t, srcRoot, "core.gc-work")

	materializeDoctorSkillBeforeGit(t, repo, sink, srcRoot, "core.gc-work", materialize.DeliverLink)

	c := NewSkillIgnoreCheck([]string{sink}, nil)
	r := c.Run(&CheckContext{})
	if r.Status != StatusWarning {
		t.Fatalf("status = %v, want StatusWarning (%s)", r.Status, r.Message)
	}
	if r.Severity != SeverityAdvisory {
		t.Errorf("severity = %v, want SeverityAdvisory", r.Severity)
	}
	details := strings.Join(r.Details, "\n")
	for _, want := range []string{
		filepath.Join(sink, "core.gc-work"),
		filepath.Join(sink, ".gc-skill-ownership.json"),
	} {
		if !strings.Contains(details, want) {
			t.Errorf("details missing %q: %s", want, details)
		}
	}
	if r.FixHint == "" {
		t.Error("FixHint is empty with unignored generated entries")
	}
	if c.CanFix() {
		t.Error("CanFix = true, want false (warning-only check)")
	}
	if err := c.Fix(&CheckContext{}); err != nil {
		t.Errorf("Fix returned error: %v", err)
	}

	// The next real materialization pass reconciles the local exclude block;
	// the check must then be silent.
	materializeDoctorSkill(t, sink, srcRoot, "core.gc-work", materialize.DeliverLink)
	if r := c.Run(&CheckContext{}); r.Status != StatusOK {
		t.Fatalf("after materialize pass: status = %v, want StatusOK (%s; %v)", r.Status, r.Message, r.Details)
	}
}

func TestSkillIgnoreCheckReportsUnignoredCopyEntries(t *testing.T) {
	base := setupDoctorGitFixture(t)
	repo := filepath.Join(base, "repo")
	sink := filepath.Join(repo, ".codex", "skills")
	srcRoot := filepath.Join(base, "skills-src")
	makeDoctorSkillSource(t, srcRoot, "core.gc-work")

	materializeDoctorSkillBeforeGit(t, repo, sink, srcRoot, "core.gc-work", materialize.DeliverCopy)

	c := NewSkillIgnoreCheck([]string{sink}, nil)
	r := c.Run(&CheckContext{})
	if r.Status != StatusWarning {
		t.Fatalf("status = %v, want StatusWarning (%s)", r.Status, r.Message)
	}
	details := strings.Join(r.Details, "\n")
	if !strings.Contains(details, filepath.Join(sink, "core.gc-work")) {
		t.Errorf("details missing copied skill: %s", details)
	}

	materializeDoctorSkill(t, sink, srcRoot, "core.gc-work", materialize.DeliverCopy)
	if r := c.Run(&CheckContext{}); r.Status != StatusOK {
		t.Fatalf("after materialize pass: status = %v, want StatusOK (%s; %v)", r.Status, r.Message, r.Details)
	}
}

func TestSkillIgnoreCheckReportsOnlyUnignoredEntry(t *testing.T) {
	base := setupDoctorGitFixture(t)
	repo := filepath.Join(base, "repo")
	sink := filepath.Join(repo, ".claude", "skills")
	srcRoot := filepath.Join(base, "skills-src")
	makeDoctorSkillSource(t, srcRoot, "core.gc-work")

	materializeDoctorSkillBeforeGit(t, repo, sink, srcRoot, "core.gc-work", materialize.DeliverLink)
	excludePath := filepath.Join(repo, ".git", "info", "exclude")
	if err := os.WriteFile(excludePath, []byte("/.claude/skills/core.gc-work\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	c := NewSkillIgnoreCheck([]string{sink}, nil)
	r := c.Run(&CheckContext{})
	if r.Status != StatusWarning {
		t.Fatalf("status = %v, want StatusWarning (%s)", r.Status, r.Message)
	}
	details := strings.Join(r.Details, "\n")
	if !strings.Contains(details, filepath.Join(sink, ".gc-skill-ownership.json")) {
		t.Errorf("details missing unignored manifest: %s", details)
	}
	if strings.Contains(details, filepath.Join(sink, "core.gc-work")) {
		t.Errorf("details lists ignored skill entry: %s", details)
	}
}

func TestSkillIgnoreCheckIgnoresHandPlacedSkills(t *testing.T) {
	base := setupDoctorGitFixture(t)
	repo := filepath.Join(base, "repo")
	sink := filepath.Join(repo, ".claude", "skills")
	srcRoot := filepath.Join(base, "skills-src")
	makeDoctorSkillSource(t, srcRoot, "core.gc-work")

	materializeDoctorSkillBeforeGit(t, repo, sink, srcRoot, "core.gc-work", materialize.DeliverLink)
	materializeDoctorSkill(t, sink, srcRoot, "core.gc-work", materialize.DeliverLink)
	handPlaced := filepath.Join(sink, "my-skill")
	if err := os.MkdirAll(handPlaced, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(handPlaced, "SKILL.md"), []byte("mine\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	c := NewSkillIgnoreCheck([]string{sink}, nil)
	r := c.Run(&CheckContext{})
	if r.Status != StatusOK {
		t.Fatalf("status = %v, want StatusOK (%s; %v)", r.Status, r.Message, r.Details)
	}
	if strings.Contains(strings.Join(r.Details, "\n"), "my-skill") {
		t.Errorf("hand-placed skill reported in details: %v", r.Details)
	}
}

func TestSkillIgnoreCheckIgnoresSinkWithoutManifest(t *testing.T) {
	base := setupDoctorGitFixture(t)
	repo := initDoctorGitRepo(t, filepath.Join(base, "repo"))
	sink := filepath.Join(repo, ".claude", "skills")
	handPlaced := filepath.Join(sink, "my-skill")
	if err := os.MkdirAll(handPlaced, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(handPlaced, "SKILL.md"), []byte("mine\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	r := NewSkillIgnoreCheck([]string{sink}, nil).Run(&CheckContext{})
	if r.Status != StatusOK {
		t.Fatalf("status = %v, want StatusOK (%s); details=%v", r.Status, r.Message, r.Details)
	}
}

func TestSkillIgnoreCheckSilentOutsideGit(t *testing.T) {
	base := setupDoctorGitFixture(t)
	root := filepath.Join(base, "plain")
	sink := filepath.Join(root, ".claude", "skills")
	srcRoot := filepath.Join(base, "skills-src")
	makeDoctorSkillSource(t, srcRoot, "core.gc-work")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	materializeDoctorSkill(t, sink, srcRoot, "core.gc-work", materialize.DeliverLink)

	c := NewSkillIgnoreCheck([]string{sink, filepath.Join(base, "missing-sink")}, nil)
	r := c.Run(&CheckContext{})
	if r.Status != StatusOK {
		t.Fatalf("status = %v, want StatusOK (%s); details=%v", r.Status, r.Message, r.Details)
	}
	if len(r.Details) != 0 {
		t.Errorf("details = %v, want none outside git", r.Details)
	}
}

// TestSkillIgnoreCheckIgnoresLeakedGitEnv: a GIT_DIR/GIT_WORK_TREE leaked
// from a parent repository must not redirect the check's git answers.
func TestSkillIgnoreCheckIgnoresLeakedGitEnv(t *testing.T) {
	base := setupDoctorGitFixture(t)
	repoA := filepath.Join(base, "repo-a")
	sinkA := filepath.Join(repoA, ".claude", "skills")
	srcRoot := filepath.Join(base, "skills-src")
	makeDoctorSkillSource(t, srcRoot, "core.gc-work")
	materializeDoctorSkillBeforeGit(t, repoA, sinkA, srcRoot, "core.gc-work", materialize.DeliverLink)
	repoB := initDoctorGitRepo(t, filepath.Join(base, "repo-b"))

	t.Setenv("GIT_DIR", filepath.Join(repoB, ".git"))
	t.Setenv("GIT_WORK_TREE", repoB)

	c := NewSkillIgnoreCheck([]string{sinkA}, nil)
	r := c.Run(&CheckContext{})
	if r.Status != StatusWarning {
		t.Fatalf("status = %v, want StatusWarning with leaked GIT_DIR pointing at another repo (%s)", r.Status, r.Message)
	}
	if details := strings.Join(r.Details, "\n"); !strings.Contains(details, filepath.Join(sinkA, "core.gc-work")) {
		t.Errorf("details missing unignored entry in repo A: %s", details)
	}
}

// TestSkillIgnoreCheckScansLiveSessionSinks: sinks supplied only through the
// live enumerator are scanned, paths present in both lists are reported once,
// and a nil live list leaves the static result unchanged.
func TestSkillIgnoreCheckScansLiveSessionSinks(t *testing.T) {
	base := setupDoctorGitFixture(t)
	liveRepo := filepath.Join(base, "live-repo")
	liveSink := filepath.Join(liveRepo, ".claude", "skills")
	srcRoot := filepath.Join(base, "skills-src")
	makeDoctorSkillSource(t, srcRoot, "core.gc-live")
	materializeDoctorSkillBeforeGit(t, liveRepo, liveSink, srcRoot, "core.gc-live", materialize.DeliverLink)
	wantEntry := filepath.Join(liveSink, "core.gc-live")

	t.Run("live only", func(t *testing.T) {
		calls := 0
		c := NewSkillIgnoreCheck(nil, func() []string {
			calls++
			return []string{liveSink}
		})
		if calls != 0 {
			t.Fatal("liveSinksFn evaluated during construction")
		}
		r := c.Run(&CheckContext{})
		if r.Status != StatusWarning {
			t.Fatalf("status = %v, want StatusWarning (%s)", r.Status, r.Message)
		}
		if details := strings.Join(r.Details, "\n"); !strings.Contains(details, wantEntry) {
			t.Errorf("details missing live sink entry: %s", details)
		}
	})
	t.Run("deduplicated against static", func(t *testing.T) {
		c := NewSkillIgnoreCheck([]string{liveSink}, func() []string { return []string{liveSink} })
		r := c.Run(&CheckContext{})
		if r.Status != StatusWarning {
			t.Fatalf("status = %v, want StatusWarning (%s)", r.Status, r.Message)
		}
		details := strings.Join(r.Details, "\n")
		if got := strings.Count(details, wantEntry); got != 1 {
			t.Errorf("entry listed %d times, want once:\n%s", got, details)
		}
	})
	t.Run("nil live leaves result unchanged", func(t *testing.T) {
		c := NewSkillIgnoreCheck([]string{liveSink}, func() []string { return nil })
		r := c.Run(&CheckContext{})
		if r.Status != StatusWarning {
			t.Fatalf("status = %v, want StatusWarning (%s)", r.Status, r.Message)
		}
		if details := strings.Join(r.Details, "\n"); !strings.Contains(details, wantEntry) {
			t.Errorf("details missing static sink entry: %s", details)
		}
	})
}
