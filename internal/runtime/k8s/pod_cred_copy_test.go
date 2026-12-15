package k8s

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gastownhall/gascity/internal/runtime"
)

const credCopySecretWitness = "TEMOIN-SECRET-123"

// secretVolumeFixture builds a directory shaped like a Kubernetes Secret
// volume mount: a hidden ..<timestamp> directory holds the real files in 0644,
// ..data links to it, and each visible key is a symlink through ..data.
func secretVolumeFixture(t *testing.T) string {
	t.Helper()
	return secretVolumeFixtureWithCredentials(t, true)
}

// secretVolumeFixtureWithoutCredentials is secretVolumeFixture for a Secret
// that omits .credentials.json.
func secretVolumeFixtureWithoutCredentials(t *testing.T) string {
	t.Helper()
	return secretVolumeFixtureWithCredentials(t, false)
}

func secretVolumeFixtureWithCredentials(t *testing.T, credentials bool) string {
	t.Helper()
	secret := filepath.Join(t.TempDir(), "secret")
	const stamp = "..2026_01_01_00_00_00.123456789"
	dataDir := filepath.Join(secret, stamp)
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"settings.json": `{"from":"secret"}`,
		".claude.json":  `{"from":"secret"}`,
		"CLAUDE.md":     "from the secret\n" + credCopySecretWitness + "\n",
	}
	if credentials {
		files[".credentials.json"] = `{"token":"from-secret"}`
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
func runCredCopyScript(t *testing.T, cfg runtime.Config, dir, destOverride string, seed func(secret, dest, home string)) credCopyExecution {
	t.Helper()
	secret := secretVolumeFixture(t)
	base := t.TempDir()
	dest := destOverride
	if dest == "" {
		dest = filepath.Join(base, "claude")
	}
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
			res := runCredCopyScript(t, cfg, tc.dir, "", func(_, dest, _ string) {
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
			wantStderr := ""
			if tc.declared && tc.prefilled {
				wantStderr = fmt.Sprintf("gc: kept existing settings.json in %s (differs from Secret)\n", res.Dest)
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
			res := runCredCopyScript(t, cfg, declaredDir, "", func(_, dest, _ string) {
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
			if strings.Contains(res.Stderr, "gc: kept existing") {
				t.Errorf("unexpected kept-existing line on stderr: %q", res.Stderr)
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
	res := runCredCopyScript(t, cfg, declaredDir, "", func(secret, dest, _ string) {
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
	if res.Stderr != "" {
		t.Errorf("stderr = %q, want empty", res.Stderr)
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
	res := runCredCopyScript(t, cfg, declaredDir, "", func(secret, dest, _ string) {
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
		fmt.Sprintf("gc: kept existing settings.json in %s (differs from Secret)", res.Dest): true,
		fmt.Sprintf("gc: kept existing .claude.json in %s (differs from Secret)", res.Dest):  true,
		fmt.Sprintf("gc: kept existing CLAUDE.md in %s (differs from Secret)", res.Dest):     true,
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
		res := runCredCopyScript(t, cfg, declaredDir, "", func(_, dest, _ string) {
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
		if want := fmt.Sprintf("gc: kept existing settings.json in %s (differs from Secret)\n", res.Dest); res.Stderr != want {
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
	res := runCredCopyScript(t, cfg, declaredDir, "", func(_, dest, _ string) {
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
	if want := fmt.Sprintf("gc: kept existing settings.json in %s (differs from Secret)\n", res.Dest); res.Stderr != want {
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
// never logs a kept-file line (AC-4).
func TestCredCopyEphemeralNeverLogs(t *testing.T) {
	cfg := runtime.Config{Command: "/bin/bash"}
	res := runCredCopyScript(t, cfg, podLocalClaudeDir, "", func(_, dest, _ string) {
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
	if res.Stderr != "" {
		t.Errorf("stderr = %q, want empty", res.Stderr)
	}
	if res.Stdout != "" {
		t.Errorf("stdout = %q, want empty", res.Stdout)
	}
	credCopyAssertNoSecretInternals(t, res.Dest)
}

func credCopyReadFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}
