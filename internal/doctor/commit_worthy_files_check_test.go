package doctor

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gastownhall/gascity/internal/config"
)

func writeDoctorTestFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func commitDoctorTestFiles(t *testing.T, dir string, paths ...string) {
	t.Helper()
	addArgs := append([]string{"add", "--"}, paths...)
	doctorGit(t, dir, addArgs...)
	doctorGit(t, dir,
		"-c", "user.name=Doctor Test",
		"-c", "user.email=doctor-test@example.invalid",
		"commit", "-q", "-m", "initial")
}

func TestCommitWorthyFilesCheckReportsUntrackedCityAndRigFiles(t *testing.T) {
	base := setupDoctorGitFixture(t)
	cityRoot := initDoctorGitRepo(t, filepath.Join(base, "city"))
	rigRoot := initDoctorGitRepo(t, filepath.Join(base, "rig"))
	cityPacksLock := filepath.Join(cityRoot, "packs.lock")
	cityIdentity := filepath.Join(cityRoot, ".beads", "identity.toml")
	rigIdentity := filepath.Join(rigRoot, ".beads", "identity.toml")
	writeDoctorTestFile(t, cityPacksLock, "lock\n")
	writeDoctorTestFile(t, cityIdentity, "id\n")
	writeDoctorTestFile(t, rigIdentity, "id\n")

	c := NewCommitWorthyFilesCheck(cityRoot, []config.Rig{{Name: "testrig", Path: rigRoot}})
	r := c.Run(&CheckContext{})
	if r.Status != StatusWarning {
		t.Fatalf("status = %v, want StatusWarning (%s)", r.Status, r.Message)
	}
	if r.Severity != SeverityAdvisory {
		t.Errorf("severity = %v, want SeverityAdvisory", r.Severity)
	}
	details := strings.Join(r.Details, "\n")
	for _, want := range []string{cityPacksLock, cityIdentity, rigIdentity} {
		if !strings.Contains(details, want) {
			t.Errorf("details missing %q: %s", want, details)
		}
	}
	if r.FixHint == "" {
		t.Error("FixHint is empty with untracked commit-worthy files")
	}
	if c.CanFix() {
		t.Error("CanFix = true, want false (warning-only check)")
	}
	if err := c.Fix(&CheckContext{}); err != nil {
		t.Errorf("Fix returned error: %v", err)
	}
}

func TestCommitWorthyFilesCheckReportsIgnoredFile(t *testing.T) {
	base := setupDoctorGitFixture(t)
	cityRoot := initDoctorGitRepo(t, filepath.Join(base, "city"))
	writeDoctorTestFile(t, filepath.Join(cityRoot, ".gitignore"), "packs.lock\n")
	packsLock := filepath.Join(cityRoot, "packs.lock")
	writeDoctorTestFile(t, packsLock, "lock\n")

	c := NewCommitWorthyFilesCheck(cityRoot, nil)
	r := c.Run(&CheckContext{})
	if r.Status != StatusWarning {
		t.Fatalf("status = %v, want StatusWarning (%s)", r.Status, r.Message)
	}
	if details := strings.Join(r.Details, "\n"); !strings.Contains(details, packsLock) {
		t.Errorf("details missing ignored packs.lock: %s", details)
	}
}

func TestCommitWorthyFilesCheckSilentWhenTracked(t *testing.T) {
	base := setupDoctorGitFixture(t)
	cityRoot := initDoctorGitRepo(t, filepath.Join(base, "city"))
	rigRoot := initDoctorGitRepo(t, filepath.Join(base, "rig"))
	writeDoctorTestFile(t, filepath.Join(cityRoot, "packs.lock"), "lock\n")
	writeDoctorTestFile(t, filepath.Join(cityRoot, ".beads", "identity.toml"), "id\n")
	writeDoctorTestFile(t, filepath.Join(rigRoot, ".beads", "identity.toml"), "id\n")
	commitDoctorTestFiles(t, cityRoot, "packs.lock", ".beads/identity.toml")
	commitDoctorTestFiles(t, rigRoot, ".beads/identity.toml")

	c := NewCommitWorthyFilesCheck(cityRoot, []config.Rig{{Name: "testrig", Path: rigRoot}})
	r := c.Run(&CheckContext{})
	if r.Status != StatusOK {
		t.Fatalf("status = %v, want StatusOK (%s); details=%v", r.Status, r.Message, r.Details)
	}
	if len(r.Details) != 0 {
		t.Errorf("details = %v, want none for tracked files", r.Details)
	}
}

func TestCommitWorthyFilesCheckSilentWhenFilesMissing(t *testing.T) {
	base := setupDoctorGitFixture(t)
	cityRoot := initDoctorGitRepo(t, filepath.Join(base, "city"))
	rigRoot := initDoctorGitRepo(t, filepath.Join(base, "rig"))

	c := NewCommitWorthyFilesCheck(cityRoot, []config.Rig{{Name: "testrig", Path: rigRoot}})
	r := c.Run(&CheckContext{})
	if r.Status != StatusOK {
		t.Fatalf("status = %v, want StatusOK (%s); details=%v", r.Status, r.Message, r.Details)
	}
}

func TestCommitWorthyFilesCheckSilentOutsideGit(t *testing.T) {
	base := setupDoctorGitFixture(t)
	cityRoot := filepath.Join(base, "plain-city")
	rigRoot := filepath.Join(base, "plain-rig")
	writeDoctorTestFile(t, filepath.Join(cityRoot, "packs.lock"), "lock\n")
	writeDoctorTestFile(t, filepath.Join(cityRoot, ".beads", "identity.toml"), "id\n")
	writeDoctorTestFile(t, filepath.Join(rigRoot, ".beads", "identity.toml"), "id\n")

	c := NewCommitWorthyFilesCheck(cityRoot, []config.Rig{{Name: "testrig", Path: rigRoot}})
	r := c.Run(&CheckContext{})
	if r.Status != StatusOK {
		t.Fatalf("status = %v, want StatusOK (%s); details=%v", r.Status, r.Message, r.Details)
	}
	if len(r.Details) != 0 {
		t.Errorf("details = %v, want none outside git", r.Details)
	}
}

// TestCommitWorthyFilesCheckIgnoresLeakedGitEnv: a GIT_DIR/GIT_WORK_TREE
// leaked from a parent repository must not redirect the check's git answers.
// Repo B tracks a file of the same relative name, so the unsanitized call
// would report repo A's untracked packs.lock as tracked.
func TestCommitWorthyFilesCheckIgnoresLeakedGitEnv(t *testing.T) {
	base := setupDoctorGitFixture(t)
	repoA := initDoctorGitRepo(t, filepath.Join(base, "repo-a"))
	packsLockA := filepath.Join(repoA, "packs.lock")
	writeDoctorTestFile(t, packsLockA, "lock\n")
	repoB := initDoctorGitRepo(t, filepath.Join(base, "repo-b"))
	writeDoctorTestFile(t, filepath.Join(repoB, "packs.lock"), "lock\n")
	commitDoctorTestFiles(t, repoB, "packs.lock")

	t.Setenv("GIT_DIR", filepath.Join(repoB, ".git"))
	t.Setenv("GIT_WORK_TREE", repoB)

	c := NewCommitWorthyFilesCheck(repoA, nil)
	r := c.Run(&CheckContext{})
	if r.Status != StatusWarning {
		t.Fatalf("status = %v, want StatusWarning for untracked packs.lock in repo A with leaked GIT_DIR pointing at repo B (%s)", r.Status, r.Message)
	}
	if details := strings.Join(r.Details, "\n"); !strings.Contains(details, packsLockA) {
		t.Errorf("details missing untracked packs.lock of repo A: %s", details)
	}
}
