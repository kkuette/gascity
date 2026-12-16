package k8s

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"

	"github.com/gastownhall/gascity/internal/runtime"
)

const podLocalClaudeDir = "/home/gcagent/.claude"

func claudeConfigDirMounts() []runtime.K8sVolumeMount {
	return []runtime.K8sVolumeMount{
		{Claim: "city-data", MountPath: "/workspace"},
		{Claim: "state-data", MountPath: "/state", SubPath: "agents"},
		{Claim: "shared-cache", MountPath: "/cache", ReadOnly: true},
	}
}

func TestPodClaudeConfigDir(t *testing.T) {
	mounts := claudeConfigDirMounts()
	cases := []struct {
		name     string
		env      map[string]string
		user     string
		mounts   []runtime.K8sVolumeMount
		expected string
	}{
		{"under the city volume", map[string]string{"CLAUDE_CONFIG_DIR": "/workspace/.claude-state/worker"}, "", mounts, "/workspace/.claude-state/worker"},
		{"under another volume", map[string]string{"CLAUDE_CONFIG_DIR": "/state/worker/.claude"}, "", mounts, "/state/worker/.claude"},
		{"value is cleaned", map[string]string{"CLAUDE_CONFIG_DIR": " /state//worker/./x/../.claude/ "}, "", mounts, "/state/worker/.claude"},
		{"no value", nil, "", mounts, podLocalClaudeDir},
		{"empty value", map[string]string{"CLAUDE_CONFIG_DIR": " "}, "", mounts, podLocalClaudeDir},
		{"relative value", map[string]string{"CLAUDE_CONFIG_DIR": "state/worker"}, "", mounts, podLocalClaudeDir},
		{"home-relative value", map[string]string{"CLAUDE_CONFIG_DIR": "~/.claude"}, "", mounts, podLocalClaudeDir},
		{"outside every volume", map[string]string{"CLAUDE_CONFIG_DIR": "/home/agent/.claude"}, "", mounts, podLocalClaudeDir},
		{"sibling of a mount path", map[string]string{"CLAUDE_CONFIG_DIR": "/state-other/worker"}, "", mounts, podLocalClaudeDir},
		{"the mount path itself", map[string]string{"CLAUDE_CONFIG_DIR": "/state"}, "", mounts, podLocalClaudeDir},
		{"escapes the volume", map[string]string{"CLAUDE_CONFIG_DIR": "/state/../home/agent/.claude"}, "", mounts, podLocalClaudeDir},
		{"read-only volume", map[string]string{"CLAUDE_CONFIG_DIR": "/cache/worker"}, "", mounts, podLocalClaudeDir},
		{"no volume mounted", map[string]string{"CLAUDE_CONFIG_DIR": "/workspace/.claude-state/worker"}, "", nil, podLocalClaudeDir},
		{"dynamic user", map[string]string{"CLAUDE_CONFIG_DIR": "/state/worker/.claude"}, "dev", mounts, "/home/dev/.claude"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := podClaudeConfigDir(tc.env, tc.user, tc.mounts); got != tc.expected {
				t.Errorf("podClaudeConfigDir = %q, want %q", got, tc.expected)
			}
		})
	}
}

func TestControllerConversationLocation(t *testing.T) {
	const city = "/gc/cities/example-city"
	mounts := claudeConfigDirMounts()
	onVolume := map[string]string{"CLAUDE_CONFIG_DIR": "/workspace/.claude"}
	cases := []struct {
		name     string
		city     string
		workDir  string
		env      map[string]string
		operator map[string]string
		mounts   []runtime.K8sVolumeMount
		want     ConversationLocation
		wantOK   bool
	}{
		{
			name: "default-path layout, pod-local config dir",
			city: city, workDir: city, mounts: mounts,
			want: ConversationLocation{AgentWorkDir: "/workspace"}, wantOK: true,
		},
		{
			name: "operator-declared config dir on the city volume",
			city: city, workDir: city, operator: onVolume, mounts: mounts,
			want:   ConversationLocation{AgentWorkDir: "/workspace", ProjectsRoot: city + "/.claude/projects"},
			wantOK: true,
		},
		{
			name: "same-path city is the identity",
			city: "/workspace", workDir: "/workspace", operator: onVolume, mounts: mounts,
			want:   ConversationLocation{AgentWorkDir: "/workspace", ProjectsRoot: "/workspace/.claude/projects"},
			wantOK: true,
		},
		{
			name: "rig-patched work dir below the city",
			city: city, workDir: city + "/pods/example-role", operator: onVolume, mounts: mounts,
			want:   ConversationLocation{AgentWorkDir: "/workspace/pods/example-role", ProjectsRoot: city + "/.claude/projects"},
			wantOK: true,
		},
		{
			name: "work dir outside the city",
			city: city, workDir: "/elsewhere/example-role", mounts: mounts,
			want: ConversationLocation{AgentWorkDir: "/workspace"}, wantOK: true,
		},
		{
			name: "no city volume",
			city: city, workDir: city, operator: onVolume,
			mounts: []runtime.K8sVolumeMount{{Claim: "state-data", MountPath: "/state"}},
			wantOK: false,
		},
		{
			name: "no mounts at all",
			city: city, workDir: city, operator: onVolume,
			wantOK: false,
		},
		{
			name: "empty controller city",
			city: "", workDir: city, operator: onVolume, mounts: mounts,
			wantOK: false,
		},
		{
			name: "config dir on a read-only volume stays pod-local",
			city: city, workDir: city, operator: map[string]string{"CLAUDE_CONFIG_DIR": "/cache/worker"}, mounts: mounts,
			want: ConversationLocation{AgentWorkDir: "/workspace"}, wantOK: true,
		},
		{
			name: "config dir on a volume the controller does not mount",
			city: city, workDir: city, operator: map[string]string{"CLAUDE_CONFIG_DIR": "/state/worker/.claude"}, mounts: mounts,
			want: ConversationLocation{AgentWorkDir: "/workspace"}, wantOK: true,
		},
		{
			name: "dynamic user keeps the pod-local config dir",
			city: city, workDir: city, env: map[string]string{"LINUX_USERNAME": "dev"}, operator: onVolume, mounts: mounts,
			want: ConversationLocation{AgentWorkDir: "/workspace"}, wantOK: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := ControllerConversationLocation(tc.city, tc.workDir, tc.env, tc.operator, tc.mounts)
			if ok != tc.wantOK || got != tc.want {
				t.Errorf("ControllerConversationLocation = %+v, %v; want %+v, %v", got, ok, tc.want, tc.wantOK)
			}
		})
	}
}

// The controller's view must be the pod's own: the agent work dir is what
// buildPod pins in GC_DIR, and the projects root is the directory under the
// config dir the pod pins as CLAUDE_CONFIG_DIR.
func TestControllerConversationLocationMatchesTheBuiltPod(t *testing.T) {
	const city = "/gc/cities/example-city"
	const dir = "/workspace/.claude"
	p := newProviderWithOps(newFakeK8sOps())
	p.volumeMounts = claudeConfigDirMounts()
	operator := map[string]string{"CLAUDE_CONFIG_DIR": dir}
	cfg := runtime.Config{
		Command:     "/bin/bash",
		WorkDir:     city + "/pods/example-role",
		Env:         map[string]string{"GC_AGENT": "worker", "GC_CITY": city, "GC_DIR": city + "/pods/example-role", "CLAUDE_CONFIG_DIR": dir},
		OperatorEnv: operator,
	}
	pod, err := buildPod("test-session", cfg, p)
	if err != nil {
		t.Fatal(err)
	}
	env := effectivePodEnv4a(pod.Spec.Containers[0].Env)
	loc, ok := ControllerConversationLocation(city, cfg.WorkDir, cfg.Env, operator, p.volumeMounts)
	if !ok {
		t.Fatal("no location for a pod with a city volume")
	}
	if loc.AgentWorkDir != env["GC_DIR"] {
		t.Errorf("AgentWorkDir = %q, the pod pins GC_DIR=%q", loc.AgentWorkDir, env["GC_DIR"])
	}
	if want := city + strings.TrimPrefix(env["CLAUDE_CONFIG_DIR"], "/workspace") + "/projects"; loc.ProjectsRoot != want {
		t.Errorf("ProjectsRoot = %q, want %q", loc.ProjectsRoot, want)
	}
}

// claudeConfigDirPod builds the pod of a session whose controller environment
// is inherited and whose operator-declared environment is operator.
func claudeConfigDirPod(t *testing.T, inherited string, operator map[string]string) *corev1.Pod {
	t.Helper()
	p := newProviderWithOps(newFakeK8sOps())
	p.volumeMounts = claudeConfigDirMounts()
	cfg := runtime.Config{
		Command:     "/bin/bash",
		Env:         map[string]string{"GC_AGENT": "worker", "GC_CITY": "/workspace"},
		OperatorEnv: operator,
	}
	if inherited != "" {
		cfg.Env["CLAUDE_CONFIG_DIR"] = inherited
	}
	for key, value := range operator {
		cfg.Env[key] = value
	}
	pod, err := buildPod("test-session", cfg, p)
	if err != nil {
		t.Fatal(err)
	}
	return pod
}

// credentialCopyTarget is the entrypoint's visible-entry copy into dir: every
// file written from the Secret is 0600, the pod-local default is rewritten at
// every start, and a declared directory replaces .credentials.json, seeds the
// files it lacks, and keeps the files it has, logging each kept file whose
// content differs from the Secret. After the loop one line names the visible
// Secret files other than .credentials.json, without their content.
func credentialCopyTarget(dir string, declared bool) string {
	body := `cp -fL "$f" "$d/$n" 2>/dev/null && chmod 0600 "$d/$n" 2>/dev/null; `
	if declared {
		body = `if [ "$n" = .credentials.json ]; then ` + body + `elif [ ! -e "$d/$n" ] && [ ! -L "$d/$n" ]; then ` + body + `else cmp -s "$d/$n" "$f" 2>/dev/null || printf 'gc: kept existing %s in %s (differs from Secret)\n' "$n" "$d" >&2; fi; `
	}
	return `x=; d='` + dir + `'; mkdir -p "$d" && for f in /tmp/claude-secret/* /tmp/claude-secret/.[!.]*; do [ -e "$f" ] || [ -L "$f" ] || continue; n=${f##*/}; [ "$n" = .credentials.json ] || x="${x:+$x, }$n"; ` + body + `done; [ -n "$x" ] && printf 'gc: claude-credentials Secret carries extra files: %s\n' "$x" >&2;`
}

func TestBuildPodPinsDeclaredClaudeConfigDirOnAVolume(t *testing.T) {
	const dir = "/workspace/.claude-state/worker"
	pod := claudeConfigDirPod(t, "/controller-host/.claude", map[string]string{"CLAUDE_CONFIG_DIR": dir})
	agent := pod.Spec.Containers[0]
	env := effectivePodEnv4a(agent.Env)
	if env["CLAUDE_CONFIG_DIR"] != dir {
		t.Errorf("CLAUDE_CONFIG_DIR = %q, want the declared %q", env["CLAUDE_CONFIG_DIR"], dir)
	}
	n := 0
	for _, item := range agent.Env {
		if item.Name == "CLAUDE_CONFIG_DIR" {
			n++
		}
	}
	if n != 1 {
		t.Errorf("pod declares CLAUDE_CONFIG_DIR %d times, want once", n)
	}
	entrypoint := agent.Args[0]
	if !strings.Contains(entrypoint, credentialCopyTarget(dir, true)) {
		t.Errorf("entrypoint does not seed the credentials into %s:\n%s", dir, entrypoint)
	}
	if strings.Contains(entrypoint, podLocalClaudeDir) {
		t.Errorf("entrypoint still names the pod-local %s", podLocalClaudeDir)
	}
	for _, unwanted := range []string{"cp -rL", "cp -rLn", "cp -rL /tmp/claude-secret/.", "cp -rLn /tmp/claude-secret/."} {
		if strings.Contains(entrypoint, unwanted) {
			t.Errorf("entrypoint still contains %q:\n%s", unwanted, entrypoint)
		}
	}
	for _, wanted := range []string{
		"/tmp/claude-secret/*",
		"/tmp/claude-secret/.[!.]*",
		`cp -fL "$f"`,
		"chmod 0600",
		`[ "$n" = .credentials.json ]`,
		`x="${x:+$x, }$n"`,
		`cmp -s "$d/$n" "$f"`,
		"gc: kept existing %s in %s (differs from Secret)",
		"gc: claude-credentials Secret carries extra files: %s",
	} {
		if !strings.Contains(entrypoint, wanted) {
			t.Errorf("entrypoint lacks %q:\n%s", wanted, entrypoint)
		}
	}
}

func TestBuildPodKeepsThePodLocalClaudeConfigDir(t *testing.T) {
	cases := []struct {
		name      string
		inherited string
		operator  map[string]string
	}{
		{"nothing declared", "", nil},
		{"inherited from the controller only", "/workspace/.claude-state/worker", nil},
		{"relative", "", map[string]string{"CLAUDE_CONFIG_DIR": ".claude-state"}},
		{"outside every volume", "", map[string]string{"CLAUDE_CONFIG_DIR": "/home/agent/.claude"}},
		{"read-only volume", "", map[string]string{"CLAUDE_CONFIG_DIR": "/cache/worker"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			agent := claudeConfigDirPod(t, tc.inherited, tc.operator).Spec.Containers[0]
			if got := effectivePodEnv4a(agent.Env)["CLAUDE_CONFIG_DIR"]; got != podLocalClaudeDir {
				t.Errorf("CLAUDE_CONFIG_DIR = %q, want %q", got, podLocalClaudeDir)
			}
			if !strings.Contains(agent.Args[0], credentialCopyTarget(podLocalClaudeDir, false)) {
				t.Errorf("entrypoint does not seed %s:\n%s", podLocalClaudeDir, agent.Args[0])
			}
		})
	}
}

// The resume probe (cmd/gc launchTranscriptRoots) searches <dir>/projects of
// the absolute CLAUDE_CONFIG_DIR in the operator environment, and cmd/gc's
// TestLaunchTranscriptRootsOperatorPinFollowsPodVolume holds it to the same
// literal. This test pins the pod's half: the directory Claude writes under is
// exactly that value.
func TestPodWritesTheDirectoryTheResumeProbeReads(t *testing.T) {
	const dir = "/workspace/.claude-state/worker"
	pod := claudeConfigDirPod(t, "", map[string]string{"CLAUDE_CONFIG_DIR": dir})
	if got := effectivePodEnv4a(pod.Spec.Containers[0].Env)["CLAUDE_CONFIG_DIR"]; got+"/projects" != dir+"/projects" {
		t.Errorf("pod writes %q, the probe reads %q", got+"/projects", dir+"/projects")
	}
}

// runCredCopy runs podCredCopy's script in a real shell against a Secret
// volume tree. The Secret mount and the Claude directory are remapped to a
// scratch tree; dir is the directory the pod would pin. It returns the Secret,
// the directory on disk and the command's stdout and stderr.
func runCredCopy(t *testing.T, cfg runtime.Config, dir string, seed func(secret, claude string)) (secret, claude, stdout, stderr string) {
	t.Helper()
	if _, err := exec.LookPath("cmp"); err != nil {
		t.Skipf("credential copy test needs cmp on PATH: %v", err)
	}
	base := t.TempDir()
	secret = secretVolumeFixture(t)
	claude = filepath.Join(base, "claude")
	home := filepath.Join(base, "home")
	if err := os.MkdirAll(home, 0o755); err != nil {
		t.Fatal(err)
	}
	if seed != nil {
		seed(secret, claude)
	}
	script := "umask 022; " + strings.NewReplacer("/tmp/claude-secret", secret, dir, claude).Replace(podCredCopy(cfg, dir))
	cmd := exec.Command("/bin/sh", "-c", script)
	cmd.Env = []string{"HOME=" + home, "PATH=" + os.Getenv("PATH"), "GIT_CONFIG_GLOBAL=" + filepath.Join(home, ".gitconfig")}
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	if err := cmd.Run(); err != nil {
		t.Fatalf("credential copy failed: %v\nstdout: %s\nstderr: %s", err, outBuf.String(), errBuf.String())
	}
	return secret, claude, outBuf.String(), errBuf.String()
}

func readFileString(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func assertNoSecretInternals(t *testing.T, dir string) {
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

// A declared directory keeps what the agent put there, content and mode: the
// copy adds the files the directory lacks and rewrites none of those it has.
func TestCredCopyKeepsFilesInADeclaredClaudeConfigDir(t *testing.T) {
	const dir = "/workspace/.claude-state/worker"
	cfg := runtime.Config{Command: "/bin/bash"}
	_, claude, stdout, stderr := runCredCopy(t, cfg, dir, func(_, claude string) {
		if err := os.MkdirAll(claude, 0o755); err != nil {
			t.Fatal(err)
		}
		for name, content := range map[string]string{
			"CLAUDE.md":     "my instructions\n",
			"settings.json": `{"mine":true}`,
			".claude.json":  `{"mine":true}`,
		} {
			path := filepath.Join(claude, name)
			if err := os.WriteFile(path, []byte(content), 0o640); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(path, 0o640); err != nil {
				t.Fatal(err)
			}
		}
	})
	for name, want := range map[string]string{
		"CLAUDE.md":     "my instructions\n",
		"settings.json": `{"mine":true}`,
		".claude.json":  `{"mine":true}`,
	} {
		path := filepath.Join(claude, name)
		if got := readFileString(t, path); got != want {
			t.Errorf("%s = %q, want the kept %q", name, got, want)
		}
		info, err := os.Lstat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o640 {
			t.Errorf("%s mode = %#o, want the kept 0640", name, info.Mode().Perm())
		}
	}
	credPath := filepath.Join(claude, ".credentials.json")
	if got := readFileString(t, credPath); got != `{"token":"from-secret"}` {
		t.Errorf("missing .credentials.json was not seeded: %q", got)
	}
	if info, err := os.Lstat(credPath); err != nil {
		t.Fatal(err)
	} else if info.Mode().Perm() != 0o600 {
		t.Errorf(".credentials.json mode = %#o, want 0600", info.Mode().Perm())
	}
	assertNoSecretInternals(t, claude)
	wantLines := map[string]bool{
		"gc: claude-credentials Secret carries extra files: CLAUDE.md, settings.json, .claude.json": true,
	}
	for _, name := range []string{"CLAUDE.md", "settings.json", ".claude.json"} {
		wantLines["gc: kept existing "+name+" in "+claude+" (differs from Secret)"] = true
	}
	if !strings.HasSuffix(stderr, "\n") {
		t.Fatalf("stderr = %q, want newline-terminated lines", stderr)
	}
	lines := strings.Split(strings.TrimSuffix(stderr, "\n"), "\n")
	if len(lines) != len(wantLines) {
		t.Errorf("stderr has %d lines, want %d:\n%s", len(lines), len(wantLines), stderr)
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
	if stdout != "" {
		t.Errorf("stdout = %q, want empty", stdout)
	}
}

// The first start on an empty declared directory seeds all visible entries of
// the Secret in 0600.
func TestCredCopySeedsAnEmptyDeclaredClaudeConfigDir(t *testing.T) {
	secret, claude, stdout, stderr := runCredCopy(t, runtime.Config{Command: "/bin/bash"}, "/workspace/.claude-state/worker", func(_, _ string) {})
	for _, name := range []string{".credentials.json", "settings.json", ".claude.json", "CLAUDE.md"} {
		path := filepath.Join(claude, name)
		if got, want := readFileString(t, path), readFileString(t, filepath.Join(secret, name)); got != want {
			t.Errorf("%s = %q, want the Secret's %q", name, got, want)
		}
		if info, err := os.Lstat(path); err != nil {
			t.Fatal(err)
		} else if info.Mode().Perm() != 0o600 {
			t.Errorf("%s mode = %#o, want 0600", name, info.Mode().Perm())
		}
	}
	assertNoSecretInternals(t, claude)
	if want := "gc: claude-credentials Secret carries extra files: CLAUDE.md, settings.json, .claude.json\n"; stderr != want {
		t.Errorf("stderr = %q, want exactly %q", stderr, want)
	}
	if stdout != "" {
		t.Errorf("stdout = %q, want empty", stdout)
	}
}

// The pod-local default is ephemeral and is refreshed from the Secret at every
// start, as before, in 0600.
func TestCredCopyRewritesThePodLocalClaudeConfigDir(t *testing.T) {
	_, claude, stdout, stderr := runCredCopy(t, runtime.Config{Command: "/bin/bash"}, podLocalClaudeDir, func(_, claude string) {
		if err := os.MkdirAll(claude, 0o755); err != nil {
			t.Fatal(err)
		}
		for name, content := range map[string]string{
			".credentials.json": `{"token":"stale"}`,
			"settings.json":     `{"mine":true}`,
		} {
			if err := os.WriteFile(filepath.Join(claude, name), []byte(content), 0o640); err != nil {
				t.Fatal(err)
			}
		}
	})
	for name, want := range map[string]string{
		".credentials.json": `{"token":"from-secret"}`,
		"settings.json":     `{"from":"secret"}`,
	} {
		path := filepath.Join(claude, name)
		if got := readFileString(t, path); got != want {
			t.Errorf("%s = %q, want the Secret's %q", name, got, want)
		}
		if info, err := os.Lstat(path); err != nil {
			t.Fatal(err)
		} else if info.Mode().Perm() != 0o600 {
			t.Errorf("%s mode = %#o, want 0600", name, info.Mode().Perm())
		}
	}
	assertNoSecretInternals(t, claude)
	if want := "gc: claude-credentials Secret carries extra files: CLAUDE.md, settings.json, .claude.json\n"; stderr != want {
		t.Errorf("stderr = %q, want exactly %q", stderr, want)
	}
	if stdout != "" {
		t.Errorf("stdout = %q, want empty", stdout)
	}
}

// A dynamic user's directory is the pod-local one for that user, so it is
// rewritten too.
func TestCredCopyTreatsADynamicUsersDefaultAsPodLocal(t *testing.T) {
	cfg := runtime.Config{Command: "/bin/bash", Env: map[string]string{"LINUX_USERNAME": "dev"}}
	got := podCredCopy(cfg, claudeConfigDir("dev"))
	for _, wanted := range []string{
		"x=; d=",
		"/tmp/claude-secret/*",
		"/tmp/claude-secret/.[!.]*",
		`[ "$n" = .credentials.json ] || x="${x:+$x, }$n"`,
		`cp -fL "$f" "$d/$n"`,
		"chmod 0600",
		`chown 'dev' "$d/$n"`,
		`[ -n "$x" ] && printf 'gc: claude-credentials Secret carries extra files: %s\n' "$x" >&2`,
	} {
		if !strings.Contains(got, wanted) {
			t.Errorf("dynamic user's default directory copy lacks %q: %s", wanted, got)
		}
	}
	for _, unwanted := range []string{"cp -rL", "cp -rLn", "cp -rL /tmp/claude-secret/.", `if [ "$n" = .credentials.json ]; then`, `[ ! -e "$d/$n" ]`, "cmp -s"} {
		if strings.Contains(got, unwanted) {
			t.Errorf("dynamic user's default directory copy contains %q: %s", unwanted, got)
		}
	}
}

// Pins the controller's mapping of the config dir to the volumes that nest under
// the city (gascity#28, review R3): only a config dir the city volume holds is
// the controller's own city, so a writable operator mount inside /workspace
// holding the config dir is a different volume the controller does not see.
func TestControllerConversationLocationNestedVolume(t *testing.T) {
	const city = "/gc/cities/example-city"
	nested := append(claudeConfigDirMounts(), runtime.K8sVolumeMount{Claim: "shared-data", MountPath: "/workspace/shared"})
	for _, tc := range []struct {
		name     string
		operator map[string]string
		mounts   []runtime.K8sVolumeMount
		want     ConversationLocation
	}{
		{
			name:     "config dir on a writable volume nested in the city volume",
			operator: map[string]string{"CLAUDE_CONFIG_DIR": "/workspace/shared/.claude"},
			mounts:   nested,
			want:     ConversationLocation{AgentWorkDir: "/workspace"},
		},
		{
			name:     "config dir on the city volume beside a nested volume",
			operator: map[string]string{"CLAUDE_CONFIG_DIR": "/workspace/.claude"},
			mounts:   nested,
			want:     ConversationLocation{AgentWorkDir: "/workspace", ProjectsRoot: city + "/.claude/projects"},
		},
		{
			name:     "config dir on a sibling directory of a nested volume",
			operator: map[string]string{"CLAUDE_CONFIG_DIR": "/workspace/shared-other/.claude"},
			mounts:   nested,
			want:     ConversationLocation{AgentWorkDir: "/workspace", ProjectsRoot: city + "/shared-other/.claude/projects"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := ControllerConversationLocation(city, city, nil, tc.operator, tc.mounts)
			if !ok || got != tc.want {
				t.Errorf("ControllerConversationLocation = %+v, %v; want %+v, true", got, ok, tc.want)
			}
		})
	}
}
