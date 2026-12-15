package k8s

import (
	"bytes"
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
				if tc.declared && tc.prefilled {
					if want, ok := seeded[key]; ok {
						if got != want {
							t.Errorf("%s = %q, want the kept %q", key, got, want)
						}
						if info.Mode().Perm() != 0o640 {
							t.Errorf("%s mode = %#o, want the kept 0640", key, info.Mode().Perm())
						}
						continue
					}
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
			if strings.Contains(res.Stderr, "gc: kept existing") {
				t.Errorf("unexpected kept-existing line on stderr: %q", res.Stderr)
			}
		})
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
