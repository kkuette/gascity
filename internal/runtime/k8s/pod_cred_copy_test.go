package k8s

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gastownhall/gascity/internal/runtime"
)

const credCopySecretWitness = "TEMOIN-SECRET-123"

// credCopyExtraFilesLine is the single stderr line a start emits when the
// Secret carries visible files other than .credentials.json, in the shell
// glob's enumeration order: * sorted, then .[!.]* sorted (REQ-6).
const credCopyExtraFilesLine = "gc: claude-credentials Secret carries extra files: CLAUDE.md, settings.json, .claude.json\n"

// secretVolumeFixture builds a directory shaped like a Kubernetes Secret
// volume mount: a hidden ..<timestamp> directory holds the real files in 0644,
// ..data links to it, and each visible key is a symlink through ..data.
func secretVolumeFixture(t *testing.T) string {
	t.Helper()
	files := map[string]string{
		"settings.json":     `{"from":"secret"}`,
		".claude.json":      `{"from":"secret"}`,
		"CLAUDE.md":         "from the secret\n" + credCopySecretWitness + "\n",
		".credentials.json": `{"token":"from-secret"}`,
	}
	return secretVolumeFromFiles(t, files)
}

// secretReducedFixture is a Secret volume that carries only .credentials.json
// (plus the ..data/..<timestamp> internals): the Secret shape the tools now
// create.
func secretReducedFixture(t *testing.T) string {
	t.Helper()
	return secretVolumeFromFiles(t, map[string]string{
		".credentials.json": `{"token":"from-secret"}`,
	})
}

// secretVolumeFromFiles writes files into a fresh Secret volume tree: a hidden
// ..<timestamp> directory holding them in 0644, ..data linking to it, and each
// visible key a symlink through ..data.
func secretVolumeFromFiles(t *testing.T, files map[string]string) string {
	t.Helper()
	secret := filepath.Join(t.TempDir(), "secret")
	const stamp = "..2026_01_01_00_00_00.123456789"
	dataDir := filepath.Join(secret, stamp)
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, content := range files {
		path := filepath.Join(dataDir, name)
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(stamp, filepath.Join(secret, "..data")); err != nil {
		t.Fatal(err)
	}
	for name := range files {
		if err := os.Symlink(filepath.Join("..data", name), filepath.Join(secret, name)); err != nil {
			t.Fatal(err)
		}
	}
	return secret
}

// credCopyRequireTools skips with a clear message when a real tool the emitted
// command relies on is missing from the environment.
func credCopyRequireTools(t *testing.T, tools ...string) {
	t.Helper()
	for _, tool := range tools {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("credential copy test needs %s on PATH: %v", tool, err)
		}
	}
}

// credCopyExecution is what one run of podCredCopy's real command produced.
type credCopyExecution struct {
	Source string
	Dest   string
	Home   string
	Stdout string
	Stderr string
	Err    error
}

// runCredCopyScript builds podCredCopy's script for dir, remaps the Secret
// mount and the destination directory to scratch trees, and runs it under
// /bin/sh with a fresh HOME and umask 022. seed, when non-nil, prepares the
// temporary source, destination and home before the command runs.
func runCredCopyScript(t *testing.T, cfg runtime.Config, dir string, seed func(secret, dest, home string)) credCopyExecution {
	t.Helper()
	secret := secretVolumeFixture(t)
	base := t.TempDir()
	dest := filepath.Join(base, "claude")
	home := filepath.Join(base, "home")
	if err := os.MkdirAll(home, 0o755); err != nil {
		t.Fatal(err)
	}
	if seed != nil {
		seed(secret, dest, home)
	}
	script := strings.NewReplacer("/tmp/claude-secret", secret, dir, dest).Replace(podCredCopy(cfg, dir))
	cmd := exec.Command("/bin/sh", "-c", "umask 022; "+script)
	cmd.Env = []string{
		"HOME=" + home,
		"PATH=" + os.Getenv("PATH"),
		"GIT_CONFIG_GLOBAL=" + filepath.Join(home, ".gitconfig"),
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	return credCopyExecution{Source: secret, Dest: dest, Home: home, Stdout: stdout.String(), Stderr: stderr.String(), Err: err}
}

// credCopyHome shares one HOME (and its global git configuration) across
// several runs of the emitted command, so the git safe.directory guard can be
// observed over successive starts.
type credCopyHome struct {
	Source string
	Dest   string
	Home   string
}

func newCredCopyHome(t *testing.T) credCopyHome {
	t.Helper()
	base := t.TempDir()
	home := filepath.Join(base, "home")
	if err := os.MkdirAll(home, 0o755); err != nil {
		t.Fatal(err)
	}
	return credCopyHome{
		Source: secretVolumeFixture(t),
		Dest:   filepath.Join(base, "claude"),
		Home:   home,
	}
}

// env returns a fresh environment for a shell or git command run against this
// HOME, with path as PATH.
func (h credCopyHome) env(path string) []string {
	return []string{
		"HOME=" + h.Home,
		"PATH=" + path,
		"GIT_CONFIG_GLOBAL=" + filepath.Join(h.Home, ".gitconfig"),
	}
}

// run executes podCredCopy's script for the pod-local Claude directory
// (`podLocalClaudeDir`) once against this HOME, with the Secret mount and
// destination remapped to the scratch tree. suffix is appended verbatim inside
// the same sh -c; the emitted script already ends with a separator, so the
// caller passes the next command itself.
func (h credCopyHome) run(t *testing.T, cfg runtime.Config, path, suffix string) credCopyExecution {
	t.Helper()
	script := strings.NewReplacer("/tmp/claude-secret", h.Source, podLocalClaudeDir, h.Dest).Replace(podCredCopy(cfg, podLocalClaudeDir)) + suffix
	cmd := exec.Command("/bin/sh", "-c", "umask 022; "+script)
	cmd.Env = h.env(path)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	return credCopyExecution{Source: h.Source, Dest: h.Dest, Home: h.Home, Stdout: stdout.String(), Stderr: stderr.String(), Err: err}
}

// gitConfigGlobal reads every value of key from this HOME's global git
// configuration with the real git binary.
func (h credCopyHome) gitConfigGlobal(t *testing.T, path, key string) []string {
	t.Helper()
	cmd := exec.Command("git", "config", "--global", "--get-all", key)
	cmd.Env = h.env(path)
	out, err := cmd.Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
			return nil
		}
		t.Fatalf("git config --global --get-all %s: %v", key, err)
	}
	return strings.Split(strings.TrimSuffix(string(out), "\n"), "\n")
}

func (h credCopyHome) addGitSafeDirectory(t *testing.T, path, value string) {
	t.Helper()
	cmd := exec.Command("git", "config", "--global", "--add", "safe.directory", value)
	cmd.Env = h.env(path)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("seeding safe.directory = %s: %v: %s", value, err, out)
	}
}

// TestCredCopySkipsSecretInternalsAndSets0600 runs the real entrypoint copy
// against a Secret volume tree: the ..-prefixed volume internals never reach
// the destination, every file written from the Secret is 0600, and the
// ephemeral directory is rewritten while a declared directory seeds only what
// is missing.
func TestCredCopySkipsSecretInternalsAndSets0600(t *testing.T) {
	credCopyRequireTools(t, "cmp")
	const declaredDir = "/workspace/.claude-state/worker"
	cases := []struct {
		name      string
		dir       string
		declared  bool
		prefilled bool
	}{
		{name: "ephemeral/empty", dir: podLocalClaudeDir},
		{name: "ephemeral/prefilled", dir: podLocalClaudeDir, prefilled: true},
		{name: "declared/empty", dir: declaredDir, declared: true},
		{name: "declared/prefilled", dir: declaredDir, declared: true, prefilled: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := runtime.Config{Command: "/bin/bash"}
			seeded := map[string]string{}
			res := runCredCopyScript(t, cfg, tc.dir, func(_, dest, _ string) {
				if !tc.prefilled {
					return
				}
				if err := os.MkdirAll(dest, 0o755); err != nil {
					t.Fatal(err)
				}
				for name, content := range map[string]string{
					".credentials.json": `{"token":"stale"}`,
					"settings.json":     `{"mine":true}`,
				} {
					path := filepath.Join(dest, name)
					if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
						t.Fatal(err)
					}
					if err := os.Chmod(path, 0o640); err != nil {
						t.Fatal(err)
					}
					seeded[name] = content
				}
			})
			if res.Err != nil {
				t.Fatalf("credential copy failed: %v\nstdout: %s\nstderr: %s", res.Err, res.Stdout, res.Stderr)
			}
			for _, name := range []string{"..data", "..2026_01_01_00_00_00.123456789"} {
				if _, err := os.Lstat(filepath.Join(res.Dest, name)); !os.IsNotExist(err) {
					t.Errorf("%s reached the destination (Lstat err=%v)", name, err)
				}
			}
			entries, err := os.ReadDir(res.Dest)
			if err != nil {
				t.Fatal(err)
			}
			seen := map[string]bool{}
			for _, entry := range entries {
				if strings.HasPrefix(entry.Name(), "..") {
					t.Errorf("secret-internal entry %q reached the destination", entry.Name())
					continue
				}
				seen[entry.Name()] = true
			}
			for _, key := range []string{".credentials.json", "settings.json", ".claude.json", "CLAUDE.md"} {
				if !seen[key] {
					t.Errorf("%s missing from the destination", key)
					continue
				}
				destPath := filepath.Join(res.Dest, key)
				info, err := os.Lstat(destPath)
				if err != nil {
					t.Fatal(err)
				}
				if !info.Mode().IsRegular() {
					t.Errorf("%s mode = %v, want a regular file", key, info.Mode())
					continue
				}
				got := credCopyReadFile(t, destPath)
				if tc.declared && tc.prefilled && key == "settings.json" {
					if want := seeded["settings.json"]; got != want {
						t.Errorf("%s = %q, want the kept %q", key, got, want)
					}
					if info.Mode().Perm() != 0o640 {
						t.Errorf("%s mode = %#o, want the kept 0640", key, info.Mode().Perm())
					}
					continue
				}
				if want := credCopyReadFile(t, filepath.Join(res.Source, key)); got != want {
					t.Errorf("%s = %q, want the Secret's %q", key, got, want)
				}
				if info.Mode().Perm() != 0o600 {
					t.Errorf("%s mode = %#o, want 0600", key, info.Mode().Perm())
				}
			}
			if len(seen) != 4 {
				t.Errorf("destination has %d visible entries, want 4: %v", len(seen), seen)
			}
			wantStderr := credCopyExtraFilesLine
			if tc.declared && tc.prefilled {
				wantStderr = fmt.Sprintf("gc: kept existing settings.json in %s (differs from Secret)\n", res.Dest) + credCopyExtraFilesLine
			}
			if res.Stderr != wantStderr {
				t.Errorf("stderr = %q, want %q", res.Stderr, wantStderr)
			}
		})
	}
}

func credCopyAssertNoSecretInternals(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "..") {
			t.Errorf("secret-internal entry %q reached %s", entry.Name(), dir)
		}
	}
}

func credCopyAssertMode(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !info.Mode().IsRegular() {
		t.Errorf("%s mode = %v, want a regular file", path, info.Mode())
		return
	}
	if info.Mode().Perm() != want {
		t.Errorf("%s mode = %#o, want %#o", path, info.Mode().Perm(), want)
	}
}

// TestCredCopyWarnsExtraSecretFilesOnce runs the emitted copy against a
// Secret that still carries files beyond .credentials.json: the copy or keep
// rules of the base are unchanged, stdout stays empty, the Secret content
// never reaches the output, and stderr carries exactly one line naming every
// extra visible file (REQ-6, AC-5).
func TestCredCopyWarnsExtraSecretFilesOnce(t *testing.T) {
	credCopyRequireTools(t, "cmp")
	const declaredDir = "/workspace/.claude-state/worker"
	const witness = "WITNESS-EXTRA-FILE-456"
	const secrets = `{"witness":"` + witness + `"}`
	cfg := runtime.Config{Command: "/bin/bash"}

	writeSecretFile := func(t *testing.T, secret, name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(secret, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	assertSecretCopied := func(t *testing.T, res credCopyExecution, keys ...string) {
		t.Helper()
		for _, key := range keys {
			path := filepath.Join(res.Dest, key)
			if got, want := credCopyReadFile(t, path), credCopyReadFile(t, filepath.Join(res.Source, key)); got != want {
				t.Errorf("%s = %q, want the Secret's %q", key, got, want)
			}
			credCopyAssertMode(t, path, 0o600)
		}
	}
	assertNoWitness := func(t *testing.T, res credCopyExecution) {
		t.Helper()
		if res.Stdout != "" {
			t.Errorf("stdout = %q, want empty", res.Stdout)
		}
		for _, out := range []string{res.Stdout, res.Stderr} {
			for _, secretText := range []string{witness, credCopySecretWitness} {
				if strings.Contains(out, secretText) {
					t.Errorf("Secret content %q leaked to the output: %q", secretText, out)
				}
			}
		}
	}

	t.Run("ephemeral", func(t *testing.T) {
		res := runCredCopyScript(t, cfg, podLocalClaudeDir, func(secret, _, _ string) {
			writeSecretFile(t, secret, "settings.json", secrets)
			writeSecretFile(t, secret, ".claude.json", secrets)
		})
		if res.Err != nil {
			t.Fatalf("credential copy failed: %v\nstdout: %s\nstderr: %s", res.Err, res.Stdout, res.Stderr)
		}
		if res.Stderr != credCopyExtraFilesLine {
			t.Errorf("stderr = %q, want exactly %q", res.Stderr, credCopyExtraFilesLine)
		}
		assertNoWitness(t, res)
		assertSecretCopied(t, res, ".credentials.json", "settings.json", ".claude.json", "CLAUDE.md")
		credCopyAssertNoSecretInternals(t, res.Dest)
	})

	t.Run("declared empty", func(t *testing.T) {
		res := runCredCopyScript(t, cfg, declaredDir, func(secret, _, _ string) {
			writeSecretFile(t, secret, "settings.json", secrets)
			writeSecretFile(t, secret, ".claude.json", secrets)
		})
		if res.Err != nil {
			t.Fatalf("credential copy failed: %v\nstdout: %s\nstderr: %s", res.Err, res.Stdout, res.Stderr)
		}
		if res.Stderr != credCopyExtraFilesLine {
			t.Errorf("stderr = %q, want exactly %q", res.Stderr, credCopyExtraFilesLine)
		}
		assertNoWitness(t, res)
		assertSecretCopied(t, res, ".credentials.json", "settings.json", ".claude.json", "CLAUDE.md")
		credCopyAssertNoSecretInternals(t, res.Dest)
	})

	t.Run("declared prefilled", func(t *testing.T) {
		const localClaude = `{"mine":true}`
		res := runCredCopyScript(t, cfg, declaredDir, func(secret, dest, _ string) {
			writeSecretFile(t, secret, "settings.json", secrets)
			writeSecretFile(t, secret, ".claude.json", secrets)
			if err := os.MkdirAll(dest, 0o755); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dest, ".claude.json")
			if err := os.WriteFile(path, []byte(localClaude), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(path, 0o640); err != nil {
				t.Fatal(err)
			}
		})
		if res.Err != nil {
			t.Fatalf("credential copy failed: %v\nstdout: %s\nstderr: %s", res.Err, res.Stdout, res.Stderr)
		}
		wantStderr := fmt.Sprintf("gc: kept existing .claude.json in %s (differs from Secret)\n", res.Dest) + credCopyExtraFilesLine
		if res.Stderr != wantStderr {
			t.Errorf("stderr = %q, want exactly %q", res.Stderr, wantStderr)
		}
		assertNoWitness(t, res)
		kept := filepath.Join(res.Dest, ".claude.json")
		if got := credCopyReadFile(t, kept); got != localClaude {
			t.Errorf(".claude.json = %q, want the kept %q", got, localClaude)
		}
		credCopyAssertMode(t, kept, 0o640)
		assertSecretCopied(t, res, ".credentials.json", "settings.json", "CLAUDE.md")
		credCopyAssertNoSecretInternals(t, res.Dest)
	})
}

// A Secret reduced to .credentials.json (plus the volume internals) produces
// no warning line on an ephemeral or an empty declared directory, and an
// absent or empty Secret stays silent and never fails the entry (REQ-6, AC-5).
func TestCredCopyReducedSecretNoWarning(t *testing.T) {
	credCopyRequireTools(t, "cmp")
	const declaredDir = "/workspace/.claude-state/worker"
	cfg := runtime.Config{Command: "/bin/bash"}

	for _, tc := range []struct {
		name string
		dir  string
	}{
		{name: "ephemeral", dir: podLocalClaudeDir},
		{name: "declared empty", dir: declaredDir},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := t.TempDir()
			secret := secretReducedFixture(t)
			dest := filepath.Join(base, "claude")
			home := filepath.Join(base, "home")
			if err := os.MkdirAll(home, 0o755); err != nil {
				t.Fatal(err)
			}
			script := strings.NewReplacer("/tmp/claude-secret", secret, tc.dir, dest).Replace(podCredCopy(cfg, tc.dir))
			cmd := exec.Command("/bin/sh", "-c", "umask 022; "+script)
			cmd.Env = []string{
				"HOME=" + home,
				"PATH=" + os.Getenv("PATH"),
				"GIT_CONFIG_GLOBAL=" + filepath.Join(home, ".gitconfig"),
			}
			var stdout, stderr bytes.Buffer
			cmd.Stdout = &stdout
			cmd.Stderr = &stderr
			if err := cmd.Run(); err != nil {
				t.Fatalf("credential copy failed: %v\nstdout: %s\nstderr: %s", err, stdout.String(), stderr.String())
			}
			if stderr.String() != "" {
				t.Errorf("stderr = %q, want empty", stderr.String())
			}
			if stdout.String() != "" {
				t.Errorf("stdout = %q, want empty", stdout.String())
			}
			path := filepath.Join(dest, ".credentials.json")
			if got, want := credCopyReadFile(t, path), credCopyReadFile(t, filepath.Join(secret, ".credentials.json")); got != want {
				t.Errorf(".credentials.json = %q, want the Secret's %q", got, want)
			}
			credCopyAssertMode(t, path, 0o600)
			credCopyAssertNoSecretInternals(t, dest)
		})
	}

	for _, tc := range []struct {
		name  string
		build func(t *testing.T) string
	}{
		{name: "absent secret", build: func(t *testing.T) string { return filepath.Join(t.TempDir(), "absent") }},
		{name: "empty secret", build: func(t *testing.T) string { return t.TempDir() }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newCredCopyHome(t)
			h.Source = tc.build(t)
			res := h.run(t, cfg, os.Getenv("PATH"), "")
			if res.Err != nil {
				t.Fatalf("credential copy failed: %v\nstdout: %s\nstderr: %s", res.Err, res.Stdout, res.Stderr)
			}
			if res.Stderr != "" {
				t.Errorf("stderr = %q, want empty", res.Stderr)
			}
			if res.Stdout != "" {
				t.Errorf("stdout = %q, want empty", res.Stdout)
			}
		})
	}
}

// The extra-files line is emitted once at every start, not only the first
// (REQ-6).
func TestCredCopyWarnsEveryStart(t *testing.T) {
	credCopyRequireTools(t, "git", "grep")
	cfg := runtime.Config{Command: "/bin/bash"}
	path := os.Getenv("PATH")
	h := newCredCopyHome(t)
	for run := 1; run <= 2; run++ {
		res := h.run(t, cfg, path, "")
		if res.Err != nil {
			t.Fatalf("run %d failed: %v\nstdout: %s\nstderr: %s", run, res.Err, res.Stdout, res.Stderr)
		}
		if res.Stderr != credCopyExtraFilesLine {
			t.Errorf("run %d stderr = %q, want exactly %q", run, res.Stderr, credCopyExtraFilesLine)
		}
		if res.Stdout != "" {
			t.Errorf("run %d stdout = %q, want empty", run, res.Stdout)
		}
	}
}

// In a declared directory .credentials.json always follows the Secret: a new
// start replaces an old copy, even one left read-only (OQ-5).
func TestCredCopyAlwaysReplacesCredentialsInDeclaredDir(t *testing.T) {
	credCopyRequireTools(t, "cmp")
	const declaredDir = "/workspace/.claude-state/worker"
	for _, tc := range []struct {
		name string
		mode os.FileMode
	}{
		{name: "writable", mode: 0o600},
		{name: "read-only", mode: 0o400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := runtime.Config{Command: "/bin/bash"}
			res := runCredCopyScript(t, cfg, declaredDir, func(_, dest, _ string) {
				if err := os.MkdirAll(dest, 0o755); err != nil {
					t.Fatal(err)
				}
				path := filepath.Join(dest, ".credentials.json")
				if err := os.WriteFile(path, []byte(`{"token":"stale"}`), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(path, tc.mode); err != nil {
					t.Fatal(err)
				}
			})
			if res.Err != nil {
				t.Fatalf("credential copy failed: %v\nstdout: %s\nstderr: %s", res.Err, res.Stdout, res.Stderr)
			}
			path := filepath.Join(res.Dest, ".credentials.json")
			if got, want := credCopyReadFile(t, path), credCopyReadFile(t, filepath.Join(res.Source, ".credentials.json")); got != want {
				t.Errorf(".credentials.json = %q, want the Secret's %q", got, want)
			}
			credCopyAssertMode(t, path, 0o600)
			if res.Stderr != credCopyExtraFilesLine {
				t.Errorf("stderr = %q, want exactly %q", res.Stderr, credCopyExtraFilesLine)
			}
			if res.Stdout != "" {
				t.Errorf("stdout = %q, want empty", res.Stdout)
			}
			credCopyAssertNoSecretInternals(t, res.Dest)
		})
	}
}

// When the Secret omits .credentials.json, an existing copy in a declared
// directory is kept, nothing is created or deleted, and no line is logged.
func TestCredCopyKeepsExistingCredentialsWhenSecretOmitsIt(t *testing.T) {
	credCopyRequireTools(t, "cmp")
	const declaredDir = "/workspace/.claude-state/worker"
	const stale = `{"token":"stale"}`
	cfg := runtime.Config{Command: "/bin/bash"}
	res := runCredCopyScript(t, cfg, declaredDir, func(secret, dest, _ string) {
		if err := os.Remove(filepath.Join(secret, ".credentials.json")); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(dest, 0o755); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dest, ".credentials.json")
		if err := os.WriteFile(path, []byte(stale), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, 0o600); err != nil {
			t.Fatal(err)
		}
	})
	if res.Err != nil {
		t.Fatalf("credential copy failed: %v\nstdout: %s\nstderr: %s", res.Err, res.Stdout, res.Stderr)
	}
	path := filepath.Join(res.Dest, ".credentials.json")
	if got := credCopyReadFile(t, path); got != stale {
		t.Errorf(".credentials.json = %q, want the kept %q", got, stale)
	}
	credCopyAssertMode(t, path, 0o600)
	for _, name := range []string{"settings.json", ".claude.json", "CLAUDE.md"} {
		if got, want := credCopyReadFile(t, filepath.Join(res.Dest, name)), credCopyReadFile(t, filepath.Join(res.Source, name)); got != want {
			t.Errorf("%s = %q, want the Secret's %q", name, got, want)
		}
	}
	if res.Stderr != credCopyExtraFilesLine {
		t.Errorf("stderr = %q, want exactly %q", res.Stderr, credCopyExtraFilesLine)
	}
	if res.Stdout != "" {
		t.Errorf("stdout = %q, want empty", res.Stdout)
	}
	credCopyAssertNoSecretInternals(t, res.Dest)
}

// In a declared directory the agent's own files are kept untouched in content
// and mode; each kept file whose content differs from the Secret logs exactly
// one line naming the file and the directory, never its content.
func TestCredCopyKeepsDeclaredAgentFilesAndLogsDifferences(t *testing.T) {
	credCopyRequireTools(t, "cmp")
	const declaredDir = "/workspace/.claude-state/worker"
	cfg := runtime.Config{Command: "/bin/bash"}
	local := map[string]struct {
		content string
		mode    os.FileMode
	}{
		"settings.json": {content: `{"mine":true}`, mode: 0o640},
		".claude.json":  {content: `{"mine":true}`, mode: 0o640},
		"CLAUDE.md":     {content: "my instructions\n", mode: 0o644},
		"state.json":    {content: `{"same":true}`, mode: 0o640},
		"notes.txt":     {content: "local notes\n", mode: 0o640},
	}
	res := runCredCopyScript(t, cfg, declaredDir, func(secret, dest, _ string) {
		if err := os.WriteFile(filepath.Join(secret, "state.json"), []byte(`{"same":true}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(secret, "missing.json"), []byte(`{"from":"secret"}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(dest, 0o755); err != nil {
			t.Fatal(err)
		}
		for name, f := range local {
			path := filepath.Join(dest, name)
			if err := os.WriteFile(path, []byte(f.content), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(path, f.mode); err != nil {
				t.Fatal(err)
			}
		}
	})
	if res.Err != nil {
		t.Fatalf("credential copy failed: %v\nstdout: %s\nstderr: %s", res.Err, res.Stdout, res.Stderr)
	}
	for name, f := range local {
		path := filepath.Join(res.Dest, name)
		if got := credCopyReadFile(t, path); got != f.content {
			t.Errorf("%s = %q, want the kept %q", name, got, f.content)
		}
		credCopyAssertMode(t, path, f.mode)
	}
	if got, want := credCopyReadFile(t, filepath.Join(res.Dest, ".credentials.json")), credCopyReadFile(t, filepath.Join(res.Source, ".credentials.json")); got != want {
		t.Errorf(".credentials.json = %q, want the Secret's %q", got, want)
	}
	credCopyAssertMode(t, filepath.Join(res.Dest, ".credentials.json"), 0o600)
	if got, want := credCopyReadFile(t, filepath.Join(res.Dest, "missing.json")), `{"from":"secret"}`; got != want {
		t.Errorf("missing.json = %q, want the seeded %q", got, want)
	}
	credCopyAssertMode(t, filepath.Join(res.Dest, "missing.json"), 0o600)
	wantLines := map[string]bool{
		fmt.Sprintf("gc: kept existing settings.json in %s (differs from Secret)", res.Dest):                                  true,
		fmt.Sprintf("gc: kept existing .claude.json in %s (differs from Secret)", res.Dest):                                   true,
		fmt.Sprintf("gc: kept existing CLAUDE.md in %s (differs from Secret)", res.Dest):                                      true,
		"gc: claude-credentials Secret carries extra files: CLAUDE.md, missing.json, settings.json, state.json, .claude.json": true,
	}
	if !strings.HasSuffix(res.Stderr, "\n") {
		t.Fatalf("stderr = %q, want newline-terminated lines", res.Stderr)
	}
	lines := strings.Split(strings.TrimSuffix(res.Stderr, "\n"), "\n")
	if len(lines) != len(wantLines) {
		t.Errorf("stderr has %d lines, want %d:\n%s", len(lines), len(wantLines), res.Stderr)
	}
	seen := map[string]bool{}
	for _, line := range lines {
		if !wantLines[line] {
			t.Errorf("unexpected stderr line %q", line)
		}
		if seen[line] {
			t.Errorf("duplicate stderr line %q", line)
		}
		seen[line] = true
	}
	for line := range wantLines {
		if !seen[line] {
			t.Errorf("missing stderr line %q", line)
		}
	}
	for _, out := range []string{res.Stdout, res.Stderr} {
		if strings.Contains(out, credCopySecretWitness) {
			t.Errorf("Secret content witness leaked to the output: %q", out)
		}
	}
	if res.Stdout != "" {
		t.Errorf("stdout = %q, want empty", res.Stdout)
	}
	credCopyAssertNoSecretInternals(t, res.Dest)

	t.Run("kept mode preserved", func(t *testing.T) {
		res := runCredCopyScript(t, cfg, declaredDir, func(_, dest, _ string) {
			if err := os.MkdirAll(dest, 0o755); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dest, "settings.json")
			if err := os.WriteFile(path, []byte(`{"mine":true}`), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(path, 0o640); err != nil {
				t.Fatal(err)
			}
		})
		if res.Err != nil {
			t.Fatalf("credential copy failed: %v\nstdout: %s\nstderr: %s", res.Err, res.Stdout, res.Stderr)
		}
		path := filepath.Join(res.Dest, "settings.json")
		if got := credCopyReadFile(t, path); got != `{"mine":true}` {
			t.Errorf("settings.json = %q, want the kept local copy", got)
		}
		credCopyAssertMode(t, path, 0o640)
		if want := fmt.Sprintf("gc: kept existing settings.json in %s (differs from Secret)\n", res.Dest) + credCopyExtraFilesLine; res.Stderr != want {
			t.Errorf("stderr = %q, want %q", res.Stderr, want)
		}
	})
}

// A comparison that fails (OQ-6), here a destination entry that is a broken
// symlink, still keeps the entry, writes the journal line without any content,
// and does not fail the entry.
func TestCredCopyLogsKeptFileWhenCompareFails(t *testing.T) {
	credCopyRequireTools(t, "cmp")
	const declaredDir = "/workspace/.claude-state/worker"
	cfg := runtime.Config{Command: "/bin/bash"}
	res := runCredCopyScript(t, cfg, declaredDir, func(_, dest, _ string) {
		if err := os.MkdirAll(dest, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("nowhere", filepath.Join(dest, "settings.json")); err != nil {
			t.Fatal(err)
		}
	})
	if res.Err != nil {
		t.Fatalf("credential copy failed: %v\nstdout: %s\nstderr: %s", res.Err, res.Stdout, res.Stderr)
	}
	path := filepath.Join(res.Dest, "settings.json")
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode()&os.ModeSymlink == 0 {
		t.Errorf("broken symlink was replaced: mode = %v", info.Mode())
	}
	if want := fmt.Sprintf("gc: kept existing settings.json in %s (differs from Secret)\n", res.Dest) + credCopyExtraFilesLine; res.Stderr != want {
		t.Errorf("stderr = %q, want exactly %q", res.Stderr, want)
	}
	if res.Stdout != "" {
		t.Errorf("stdout = %q, want empty", res.Stdout)
	}
	for _, out := range []string{res.Stdout, res.Stderr} {
		if strings.Contains(out, credCopySecretWitness) {
			t.Errorf("Secret content witness leaked to the output: %q", out)
		}
	}
	for _, name := range []string{".credentials.json", ".claude.json", "CLAUDE.md"} {
		if got, want := credCopyReadFile(t, filepath.Join(res.Dest, name)), credCopyReadFile(t, filepath.Join(res.Source, name)); got != want {
			t.Errorf("%s = %q, want the Secret's %q", name, got, want)
		}
	}
	credCopyAssertNoSecretInternals(t, res.Dest)
}

// The ephemeral pod-local directory is rewritten from the Secret in 0600 and
// never logs a kept-file line; the extra-files line is the only output (AC-4).
func TestCredCopyEphemeralNeverLogs(t *testing.T) {
	cfg := runtime.Config{Command: "/bin/bash"}
	res := runCredCopyScript(t, cfg, podLocalClaudeDir, func(_, dest, _ string) {
		if err := os.MkdirAll(dest, 0o755); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dest, "settings.json")
		if err := os.WriteFile(path, []byte(`{"mine":true}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, 0o640); err != nil {
			t.Fatal(err)
		}
	})
	if res.Err != nil {
		t.Fatalf("credential copy failed: %v\nstdout: %s\nstderr: %s", res.Err, res.Stdout, res.Stderr)
	}
	path := filepath.Join(res.Dest, "settings.json")
	if got, want := credCopyReadFile(t, path), credCopyReadFile(t, filepath.Join(res.Source, "settings.json")); got != want {
		t.Errorf("settings.json = %q, want the Secret's %q", got, want)
	}
	credCopyAssertMode(t, path, 0o600)
	if res.Stderr != credCopyExtraFilesLine {
		t.Errorf("stderr = %q, want exactly %q", res.Stderr, credCopyExtraFilesLine)
	}
	if res.Stdout != "" {
		t.Errorf("stdout = %q, want empty", res.Stdout)
	}
	credCopyAssertNoSecretInternals(t, res.Dest)
}

// Two starts on a persistent HOME add safe.directory = * once (REQ-8, AC-5).
func TestCredCopyAddsSafeDirectoryOnce(t *testing.T) {
	credCopyRequireTools(t, "git", "grep")
	cfg := runtime.Config{Command: "/bin/bash"}
	path := os.Getenv("PATH")
	h := newCredCopyHome(t)
	h.Source = secretReducedFixture(t)
	for run := 1; run <= 2; run++ {
		res := h.run(t, cfg, path, "")
		if res.Err != nil {
			t.Fatalf("run %d failed: %v\nstdout: %s\nstderr: %s", run, res.Err, res.Stdout, res.Stderr)
		}
		if res.Stdout != "" || res.Stderr != "" {
			t.Errorf("run %d output: stdout=%q stderr=%q, want empty", run, res.Stdout, res.Stderr)
		}
	}
	values := h.gitConfigGlobal(t, path, "safe.directory")
	stars := 0
	for _, value := range values {
		if value == "*" {
			stars++
		}
	}
	if stars != 1 {
		t.Errorf("safe.directory = * appears %d times after two starts (%v), want once", stars, values)
	}
	data, err := os.ReadFile(filepath.Join(h.Home, ".gitconfig"))
	if err != nil {
		t.Fatalf("$HOME/.gitconfig missing after two starts: %v", err)
	}
	starLines := 0
	for _, line := range strings.Split(string(data), "\n") {
		if strings.TrimSpace(line) == "directory = *" {
			starLines++
		}
	}
	if starLines != 1 {
		t.Errorf("$HOME/.gitconfig has %d 'directory = *' entries, want 1:\n%s", starLines, data)
	}
}

// Another safe.directory value already present is preserved while * is added
// only once over two starts (REQ-8, AC-5).
func TestCredCopyPreservesOtherSafeDirectoryValues(t *testing.T) {
	credCopyRequireTools(t, "git", "grep")
	cfg := runtime.Config{Command: "/bin/bash"}
	path := os.Getenv("PATH")
	h := newCredCopyHome(t)
	h.Source = secretReducedFixture(t)
	h.addGitSafeDirectory(t, path, "/workspace")
	for run := 1; run <= 2; run++ {
		res := h.run(t, cfg, path, "")
		if res.Err != nil {
			t.Fatalf("run %d failed: %v\nstdout: %s\nstderr: %s", run, res.Err, res.Stdout, res.Stderr)
		}
		if res.Stdout != "" || res.Stderr != "" {
			t.Errorf("run %d output: stdout=%q stderr=%q, want empty", run, res.Stdout, res.Stderr)
		}
	}
	values := h.gitConfigGlobal(t, path, "safe.directory")
	hasPath := false
	stars := 0
	for _, value := range values {
		switch value {
		case "/workspace":
			hasPath = true
		case "*":
			stars++
		}
	}
	if !hasPath {
		t.Errorf("safe.directory = /workspace was not preserved: %v", values)
	}
	if stars != 1 {
		t.Errorf("safe.directory = * appears %d times after two starts (%v), want once", stars, values)
	}
}

// Git errors stay silent and never fail the entry command: the copy still
// happens and the command continues (REQ-8, REQ-9, AC-5).
func TestCredCopyIgnoresGitErrorsSilently(t *testing.T) {
	credCopyRequireTools(t, "grep")
	cfg := runtime.Config{Command: "/bin/bash"}
	h := newCredCopyHome(t)
	fakeBin := t.TempDir()
	if err := os.WriteFile(filepath.Join(fakeBin, "git"), []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	path := fakeBin + string(os.PathListSeparator) + os.Getenv("PATH")
	res := h.run(t, cfg, path, "echo continued")
	if res.Err != nil {
		t.Fatalf("credential copy failed with a failing git: %v\nstdout: %s\nstderr: %s", res.Err, res.Stdout, res.Stderr)
	}
	credPath := filepath.Join(res.Dest, ".credentials.json")
	if got, want := credCopyReadFile(t, credPath), credCopyReadFile(t, filepath.Join(res.Source, ".credentials.json")); got != want {
		t.Errorf(".credentials.json = %q, want the Secret's %q", got, want)
	}
	credCopyAssertMode(t, credPath, 0o600)
	if res.Stdout != "continued\n" {
		t.Errorf("stdout = %q, want only the continued marker", res.Stdout)
	}
	if res.Stderr != credCopyExtraFilesLine {
		t.Errorf("stderr = %q, want exactly %q (git and grep errors still silenced)", res.Stderr, credCopyExtraFilesLine)
	}
	for _, out := range []string{res.Stdout, res.Stderr} {
		if strings.Contains(out, credCopySecretWitness) {
			t.Errorf("Secret content witness leaked to the output: %q", out)
		}
	}
}

// The conditional git guard sits after the copy loop and before the dynamic
// user's chown suffix, so AC-4's chown under LINUX_USERNAME is preserved.
func TestCredCopyAddsSafeDirectoryOnlyWhenMissingInDeclaredDir(t *testing.T) {
	const declaredDir = "/workspace/.claude-state/worker"
	cfg := runtime.Config{Command: "/bin/claude", ProcessNames: []string{"claude"}, Env: map[string]string{"LINUX_USERNAME": "dev"}}
	script := podCredCopy(cfg, declaredDir)
	const guard = `git config --global --get-all safe.directory 2>/dev/null | grep -Fxq '*' || git config --global --add safe.directory '*' 2>/dev/null;`
	if strings.Count(script, guard) != 1 {
		t.Errorf("entrypoint lacks the single conditional safe.directory guard:\n%s", script)
	}
	if strings.Count(script, "--add safe.directory") != 1 {
		t.Errorf("entrypoint adds safe.directory other than once through the guard:\n%s", script)
	}
	doneAt := strings.LastIndex(script, "done;")
	guardAt := strings.Index(script, guard)
	chownAt := strings.Index(script, "chown -R")
	if doneAt < 0 || guardAt < doneAt || chownAt < guardAt {
		t.Errorf("guard must follow the copy loop and precede the chown suffix (done=%d guard=%d chown=%d):\n%s", doneAt, guardAt, chownAt, script)
	}
}

// Under LINUX_USERNAME the entrypoint runs as root, so a dynamic user whose
// launcher does not pre-trust Claude must still be able to read the
// credentials the copy writes: every file written from the Secret is chowned
// to that user immediately after its chmod 0600 (REQ-7, AC-4).
func TestCredCopyHandsDynamicUsersFilesToTheUser(t *testing.T) {
	credCopyRequireTools(t, "cmp", "chmod")
	cfg := runtime.Config{Command: "/bin/bash", Env: map[string]string{"LINUX_USERNAME": "dev"}}
	dir := claudeConfigDir("dev")
	if preTrusted := podPreTrustsClaude(cfg); preTrusted {
		t.Fatal("fixture must not pre-trust Claude")
	}
	secret := secretVolumeFixture(t)
	base := t.TempDir()
	dest := filepath.Join(base, "claude")
	home := filepath.Join(base, "home")
	if err := os.MkdirAll(home, 0o755); err != nil {
		t.Fatal(err)
	}
	realChmod, err := exec.LookPath("chmod")
	if err != nil {
		t.Fatal(err)
	}
	shimDir := filepath.Join(base, "bin")
	if err := os.MkdirAll(shimDir, 0o755); err != nil {
		t.Fatal(err)
	}
	trace := filepath.Join(base, "trace")
	for name, body := range map[string]string{
		"chmod": "#!/bin/sh\nprintf 'chmod %s\\n' \"$*\" >> \"$CRED_COPY_TRACE\"\nexec \"$REAL_CHMOD\" \"$@\"\n",
		"chown": "#!/bin/sh\nprintf 'chown %s\\n' \"$*\" >> \"$CRED_COPY_TRACE\"\n",
	} {
		if err := os.WriteFile(filepath.Join(shimDir, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	script := strings.NewReplacer("/tmp/claude-secret", secret, dir, dest).Replace(podCredCopy(cfg, dir))
	if strings.Contains(script, "chown -R") {
		t.Errorf("command without pre-trust contains the directory-wide chown:\n%s", script)
	}
	cmd := exec.Command("/bin/sh", "-c", "umask 022; "+script)
	cmd.Env = []string{
		"HOME=" + home,
		"PATH=" + shimDir + string(os.PathListSeparator) + os.Getenv("PATH"),
		"GIT_CONFIG_GLOBAL=" + filepath.Join(home, ".gitconfig"),
		"CRED_COPY_TRACE=" + trace,
		"REAL_CHMOD=" + realChmod,
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("credential copy failed: %v\nstdout: %s\nstderr: %s", err, stdout.String(), stderr.String())
	}
	if stdout.Len() != 0 || stderr.String() != credCopyExtraFilesLine {
		t.Errorf("output: stdout=%q stderr=%q, want stdout empty and stderr %q", stdout.String(), stderr.String(), credCopyExtraFilesLine)
	}
	data, err := os.ReadFile(trace)
	if err != nil {
		t.Fatalf("chown shim recorded nothing: %v", err)
	}
	var lines []string
	for _, line := range strings.Split(strings.TrimSuffix(string(data), "\n"), "\n") {
		if line != "" {
			lines = append(lines, line)
		}
	}
	keys := []string{".credentials.json", "settings.json", ".claude.json", "CLAUDE.md"}
	if len(lines) != 2*len(keys) {
		t.Errorf("recorded %d commands, want %d (one chmod and one chown per file): %v", len(lines), 2*len(keys), lines)
	}
	for _, key := range keys {
		path := filepath.Join(dest, key)
		if got, want := credCopyReadFile(t, path), credCopyReadFile(t, filepath.Join(secret, key)); got != want {
			t.Errorf("%s = %q, want the Secret's %q", key, got, want)
		}
		credCopyAssertMode(t, path, 0o600)
		chmodLine := "chmod 0600 " + path
		chownLine := "chown dev " + path
		chmodAt, chownAt := -1, -1
		for i, line := range lines {
			switch line {
			case chmodLine:
				chmodAt = i
			case chownLine:
				chownAt = i
			}
		}
		if chmodAt < 0 {
			t.Errorf("chmod %s was not recorded: %v", path, lines)
		}
		if chownAt < 0 {
			t.Errorf("chown dev %s was not recorded: %v", path, lines)
		} else if chmodAt >= 0 && chownAt != chmodAt+1 {
			t.Errorf("chown dev %s at %d, want right after its chmod 0600 at %d: %v", path, chownAt, chmodAt, lines)
		}
	}
	for _, line := range lines {
		if strings.HasPrefix(line, "chown ") && strings.Contains(line, " -R") {
			t.Errorf("unexpected directory-wide chown: %q", line)
		}
	}
}

func credCopyReadFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}
