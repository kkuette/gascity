package k8s

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"

	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/testutil"
)

// TestPodClaudeTrustBeforeLaunch owns the real shell/provider-config boundary
// for ga-61pa5gih.6. Only the assigned pod workspace may become trusted.
func TestPodClaudeTrustBeforeLaunch(t *testing.T) {
	run := func(f podTrustFixture, args []string, dir string, requireTrust bool) (string, error) {
		return runPodTrustFixture(f, args, dir, requireTrust)
	}
	for _, tc := range []struct {
		name, rel                  string
		prebaked, custom, existing bool
	}{
		{"first city launch", "", false, false, false},
		{"prebaked city existing config", "", true, false, true},
		{"staged rig", "rigs/team", false, false, true},
		{"staged per-bead host config dir ignored", "rigs/team/.gc/worktrees/qa-1", false, true, true},
		{"prebaked per-bead", "rigs/team/.gc/worktrees/qa-1", true, false, true},
		{"prebaked rig host config dir ignored", "rigs/team", true, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Every row expects the pod default state path: a controller-host
			// CLAUDE_CONFIG_DIR set below must not reach the pod.
			fixture := newPodTrustFixture(t, tc.rel, tc.existing)
			if !tc.prebaked {
				if err := os.WriteFile(filepath.Join(fixture.workspace, ".gc-workspace-ready"), []byte("ready"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			p := newProviderWithOps(newFakeK8sOps())
			p.prebaked = tc.prebaked
			cfg := runtime.Config{Command: "claude", WorkDir: filepath.Join("/controller-city", tc.rel), Env: map[string]string{
				"GC_CITY": "/controller-city", "GC_AGENT": "test-worker", "HOME": fixture.home,
			}, ProcessNames: []string{"claude"}}
			if tc.custom {
				cfg.Env["CLAUDE_CONFIG_DIR"] = "/controller-host/claude-account"
			}
			pod, err := buildPod("trust-test", cfg, p)
			if err != nil {
				t.Fatal(err)
			}
			fixture.bindContainerEnv(t, pod.Spec.Containers[0].Env)
			if tc.prebaked {
				fixture.releaseStoreGate(t, pod)
			}
			// Map container mounts and the image home to owned paths before
			// running the real generated shell and launch file.
			args := append([]string(nil), pod.Spec.Containers[0].Args...)
			args[0] = fixture.remap(args[0])
			for launch := 1; launch <= 2; launch++ {
				out, err := run(fixture, args, fixture.workspace, true)
				if err != nil {
					t.Fatalf("launch %d did not prepare the actual provider work directory %s: %v\n%s", launch, fixture.workDir, err, out)
				}
				if !strings.Contains(out, "provider ready") {
					t.Fatalf("launch %d never reached the provider", launch)
				}
				fixture.assertPreserved(t)
			}
		})
	}
	t.Run("non-Claude preserves state", func(t *testing.T) { checkPodUnpreparedLaunch(t, run, "codex", false) })
	t.Run("explicit Claude opt-out", func(t *testing.T) { checkPodUnpreparedLaunch(t, run, "claude", true) })
	t.Run("wrong directory rejected", func(t *testing.T) { checkPodTrustWrongDirectory(t, run) })
	t.Run("dynamic user login shell", func(t *testing.T) { checkPodTrustDynamicUser(t, run) })
}

type podTrustRunner func(podTrustFixture, []string, string, bool) (string, error)

func runPodTrustFixture(f podTrustFixture, args []string, dir string, requireTrust bool) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), testutil.ExecRaceTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/bin/sh", append([]string{"-c"}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(append([]string(nil), f.environment...),
		"K8S_TRUST_PROBE=1", "K8S_TRUST_BINARY="+os.Args[0],
		"K8S_EXPECTED_WORKDIR="+f.workDir, fmt.Sprintf("K8S_REQUIRE_TRUST=%d", boolInt(requireTrust)))
	cmd.Env = append(cmd.Env, f.extraEnv...)
	output, err := cmd.CombinedOutput()
	return string(output), err
}

func checkPodUnpreparedLaunch(t *testing.T, run podTrustRunner, command string, optOut bool, expectAutoupdater ...string) {
	t.Helper()
	fixture := newPodTrustFixture(t, "rigs/team", true)
	before, err := os.ReadFile(fixture.statePath)
	if err != nil {
		t.Fatal(err)
	}
	p := newProviderWithOps(newFakeK8sOps())
	p.prebaked = true
	cfg := runtime.Config{Command: command, WorkDir: "/controller-city/rigs/team", Env: map[string]string{
		"GC_CITY": "/controller-city", "HOME": fixture.home,
	}, ProcessNames: []string{command}}
	if optOut {
		off := false
		cfg.AcceptStartupDialogs = &off
	}
	pod, err := buildPod("unprepared-test", cfg, p)
	if err != nil {
		t.Fatal(err)
	}
	fixture.bindContainerEnv(t, pod.Spec.Containers[0].Env)
	fixture.releaseStoreGate(t, pod)
	if len(expectAutoupdater) > 0 {
		fixture.extraEnv = append(fixture.extraEnv, "K8S_EXPECT_AUTOUPDATER="+expectAutoupdater[0])
	}
	args := append([]string(nil), pod.Spec.Containers[0].Args...)
	args[0] = fixture.remap(args[0])
	if out, err := run(fixture, args, fixture.workspace, false); err != nil {
		t.Fatalf("unprepared control launch: %v\n%s", err, out)
	}
	after, err := os.ReadFile(fixture.statePath)
	if err != nil || string(after) != string(before) {
		t.Fatalf("control launch changed Claude state (read error %v)", err)
	}
	fixture.assertPreserved(t)
}

// checkPodTrustDynamicUser launches through `su - <user> -c`, which clears the
// container environment, so CLAUDE_CONFIG_DIR is unset where the launch script
// runs. Claude then reads $HOME/.claude.json, and that is the file that must
// carry the trust record; $HOME/.claude/.claude.json is not read.
func checkPodTrustDynamicUser(t *testing.T, run podTrustRunner) {
	t.Helper()
	checkPodTrustDynamicUserWithAutoupdater(t, run, "")
}

func checkPodTrustDynamicUserWithAutoupdater(t *testing.T, run podTrustRunner, expectAutoupdater string) {
	t.Helper()
	fixture := newPodTrustFixture(t, "rigs/team", true)
	fixture.statePath = filepath.Join(fixture.home, ".claude.json")
	if err := os.Remove(filepath.Join(fixture.home, ".claude", ".claude.json")); err != nil {
		t.Fatal(err)
	}
	if expectAutoupdater != "" {
		fixture.extraEnv = append(fixture.extraEnv, "K8S_EXPECT_AUTOUPDATER="+expectAutoupdater)
	}
	data, err := json.Marshal(fixture.original)
	if err != nil {
		t.Fatal(err)
	}
	for file, content := range map[string]string{
		fixture.statePath: string(data),
		filepath.Join(fixture.home, ".claude", ".credentials.json"): `{"fixtureCredential":"must-survive"}`,
		// su - starts a login shell with a cleared environment: only HOME, PATH and
		// the probe's control variables survive, CLAUDE_CONFIG_DIR does not.
		filepath.Join(fixture.bin, "su"): `#!/bin/sh
set -eu
if [ "$1" != "-" ] || [ "$2" != "gcagent" ] || [ "$3" != "-c" ]; then
	exit 90
fi
exec env -i HOME="$HOME" PATH="$PATH" K8S_TRUST_PROBE="$K8S_TRUST_PROBE" K8S_TRUST_BINARY="$K8S_TRUST_BINARY" \
	K8S_EXPECTED_WORKDIR="$K8S_EXPECTED_WORKDIR" K8S_REQUIRE_TRUST="$K8S_REQUIRE_TRUST" K8S_SU_WORKDIR="$K8S_SU_WORKDIR" \
	${K8S_EXPECT_AUTOUPDATER:+K8S_EXPECT_AUTOUPDATER=$K8S_EXPECT_AUTOUPDATER} \
	/bin/sh -c 'cd() { command cd "$K8S_SU_WORKDIR"; }; eval "$1"' sh "$4"
`,
	} {
		mode := os.FileMode(0o600)
		if filepath.Base(file) == "su" {
			mode = 0o755
		}
		if err := os.WriteFile(file, []byte(content), mode); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(fixture.workDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := runtime.Config{Command: "claude", WorkDir: "/controller-city/rigs/team", Env: map[string]string{
		"GC_CITY": "/controller-city", "LINUX_USERNAME": "gcagent",
	}, ProcessNames: []string{"claude"}}
	script := buildAgentLaunchCommand(cfg, "tmux new-session -d -s main", false, "")
	// The container environment sets CLAUDE_CONFIG_DIR; su - must not carry it.
	fixture.environment = append(fixture.environment, "K8S_SU_WORKDIR="+fixture.workDir)
	for launch := 1; launch <= 2; launch++ {
		out, err := run(fixture, agentCommandShellArgs(script, cfg), fixture.workspace, true)
		if err != nil {
			t.Fatalf("launch %d: provider did not find the trusted work directory %s: %v\n%s", launch, fixture.workDir, err, out)
		}
		if !strings.Contains(out, "provider ready") {
			t.Fatalf("launch %d never reached the provider", launch)
		}
		fixture.assertPreserved(t)
	}
}

// Trusting some other directory must not make the assigned workspace ready.
func checkPodTrustWrongDirectory(t *testing.T, run podTrustRunner) {
	t.Helper()
	fixture := newPodTrustFixture(t, "rigs/team", true)
	if err := os.MkdirAll(fixture.workDir, 0o755); err != nil {
		t.Fatal(err)
	}
	out, err := run(fixture, []string{"exec claude", "probe"}, fixture.workDir, true)
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 42 || !strings.Contains(out, "workspace unprepared") {
		t.Fatalf("wrong-directory control = %v, output %q; want unprepared-workspace exit 42", err, out)
	}
}

// TestPodTrustProbe is the subprocess double; the parent owns its environment.
func TestPodTrustProbe(_ *testing.T) {
	if os.Getenv("K8S_TRUST_PROBE") != "1" {
		return
	}
	cwd := os.Getenv("K8S_TRUST_CWD")
	if cwd == "" || cwd != os.Getenv("K8S_EXPECTED_WORKDIR") {
		fmt.Println("unexpected provider work directory")
		os.Exit(43)
	}
	if os.Getenv("K8S_REQUIRE_TRUST") == "1" {
		statePath := filepath.Join(os.Getenv("HOME"), ".claude.json")
		if configDir := os.Getenv("CLAUDE_CONFIG_DIR"); configDir != "" {
			statePath = filepath.Join(configDir, ".claude.json")
		}
		data, err := os.ReadFile(statePath)
		var state map[string]any
		if err != nil || json.Unmarshal(data, &state) != nil {
			fmt.Println("workspace unprepared")
			os.Exit(42)
		}
		projects, _ := state["projects"].(map[string]any)
		project, _ := projects[cwd].(map[string]any)
		if cwd == "" || project["hasTrustDialogAccepted"] != true {
			fmt.Println("workspace unprepared")
			os.Exit(42)
		}
	}
	if expected, ok := os.LookupEnv("K8S_EXPECT_AUTOUPDATER"); ok && os.Getenv("DISABLE_AUTOUPDATER") != expected {
		fmt.Println("unexpected DISABLE_AUTOUPDATER")
		os.Exit(44)
	}
	fmt.Println("provider ready")
	os.Exit(0)
}

type podTrustFixture struct {
	existing                                                               bool
	workspace, workDir, home, secret, bin, markers, statePath, credentials string
	original                                                               map[string]any
	environment                                                            []string
	extraEnv                                                               []string
}

func newPodTrustFixture(t *testing.T, rel string, existing bool) podTrustFixture {
	t.Helper()
	base := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(base); err == nil {
		base = resolved
	}
	f := podTrustFixture{
		workspace: filepath.Join(base, "workspace"), home: filepath.Join(base, "home"),
		secret: filepath.Join(base, "secret"), bin: filepath.Join(base, "bin"),
		markers: filepath.Join(base, "markers"), existing: existing,
	}
	f.workDir = filepath.Join(f.workspace, rel)
	f.statePath = filepath.Join(f.home, ".claude", ".claude.json")
	for _, dir := range []string{f.workspace, f.home, f.secret, f.bin, f.markers, filepath.Dir(f.statePath)} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write := func(file, data string, mode os.FileMode) {
		t.Helper()
		if err := os.WriteFile(file, []byte(data), mode); err != nil {
			t.Fatal(err)
		}
	}
	f.credentials = filepath.Join(f.secret, ".credentials.json")
	write(f.credentials, `{"fixtureCredential":"must-survive"}`, 0o600)
	f.original = map[string]any{"theme": "keep", "projects": map[string]any{
		"/outside/keep":    map[string]any{"hasTrustDialogAccepted": false, "customSetting": "keep"},
		"/already/trusted": map[string]any{"hasTrustDialogAccepted": true, "customSetting": "keep"},
		f.workDir:          map[string]any{"hasTrustDialogAccepted": false, "customSetting": "assigned-keep"},
	}}
	if existing {
		data, err := json.Marshal(f.original)
		if err != nil {
			t.Fatal(err)
		}
		write(f.statePath, string(data), 0o600)
	}
	write(filepath.Join(f.bin, "tmux"), "#!/bin/sh\nfor last do :; done\nexec /bin/sh -c \"$last\"\n", 0o755)
	write(filepath.Join(f.bin, "sleep"), "#!/bin/sh\n[ \"$1\" = infinity ]\n", 0o755)
	write(filepath.Join(f.bin, "git"), "#!/bin/sh\nexit 0\n", 0o755)
	for _, command := range []string{"claude", "codex"} {
		write(filepath.Join(f.bin, command), "#!/bin/sh\nK8S_TRUST_CWD=\"$PWD\" exec \"$K8S_TRUST_BINARY\" -test.run='^TestPodTrustProbe$'\n", 0o755)
	}
	// This default is used only by the standalone negative probe. Launch
	// cases replace it with their actual materialized container environment.
	f.environment = []string{"HOME=" + f.home, "PATH=" + f.bin + ":" + os.Getenv("PATH"), "CLAUDE_CONFIG_DIR=" + filepath.Dir(f.statePath)}
	return f
}

func (f podTrustFixture) remap(value string) string {
	return strings.NewReplacer("/workspace", f.workspace, "/tmp/claude-secret", f.secret, "/home/gcagent", f.home,
		"/tmp/gc-store-ready-", filepath.Join(f.markers, "gc-store-ready-")).Replace(value)
}

// releaseStoreGate opens the gate a prebaked entrypoint holds until the
// controller has verified the store and touched its marker. These tests own the
// launch after that gate, so they release it as the controller does.
func (f podTrustFixture) releaseStoreGate(t *testing.T, pod *corev1.Pod) {
	t.Helper()
	marker := pod.Annotations[storeReadyMarkerAnnotation]
	if marker == "" {
		t.Fatal("prebaked pod carries no store-ready marker annotation")
	}
	if err := os.WriteFile(f.remap(marker), nil, 0o600); err != nil {
		t.Fatal(err)
	}
}

func (f *podTrustFixture) bindContainerEnv(t *testing.T, vars []corev1.EnvVar) {
	t.Helper()
	// The image's default user owns HOME. Only the executable search path
	// is replaced to install process doubles; config selection comes from
	// the manifest, including its ordering and any duplicate declarations.
	effective := map[string]string{"HOME": f.home}
	configCount := 0
	for _, variable := range vars {
		if variable.ValueFrom != nil {
			// Optional unrelated Secret refs (e.g. GitHub) are not fetched.
			if variable.Name == "HOME" || variable.Name == "CLAUDE_CONFIG_DIR" {
				t.Fatalf("trust fixture needs an owned literal %s", variable.Name)
			}
			continue
		}
		if variable.Name == "CLAUDE_CONFIG_DIR" {
			configCount++
		}
		effective[variable.Name] = f.remap(variable.Value)
	}
	if filepath.Clean(effective["HOME"]) != filepath.Clean(f.home) {
		t.Fatalf("refusing to execute manifest HOME %q outside the owned home %q", effective["HOME"], f.home)
	}
	configDir := filepath.Clean(effective["CLAUDE_CONFIG_DIR"])
	if configDir != filepath.Join(f.home, ".claude") && configDir != filepath.Dir(f.statePath) {
		t.Fatalf("refusing to execute manifest CLAUDE_CONFIG_DIR %q outside owned config directories", effective["CLAUDE_CONFIG_DIR"])
	}
	if configCount != 1 || configDir != filepath.Dir(f.statePath) {
		t.Errorf("manifest selects %d CLAUDE_CONFIG_DIR declarations, effective %q; want one %q", configCount, effective["CLAUDE_CONFIG_DIR"], filepath.Dir(f.statePath))
	}
	effective["PATH"] = f.bin + ":" + os.Getenv("PATH")
	f.environment = nil
	for key, value := range effective {
		f.environment = append(f.environment, key+"="+value)
	}
}

func (f podTrustFixture) assertPreserved(t *testing.T) {
	t.Helper()
	data, err := os.ReadFile(f.statePath)
	if err != nil {
		t.Fatal(err)
	}
	var state map[string]any
	if err := json.Unmarshal(data, &state); err != nil {
		t.Fatal(err)
	}
	projects, _ := state["projects"].(map[string]any)
	before := f.original["projects"].(map[string]any)
	for target, value := range projects {
		entry, _ := value.(map[string]any)
		if target != f.workDir && entry["hasTrustDialogAccepted"] == true {
			previous, _ := before[target].(map[string]any)
			if !f.existing || previous["hasTrustDialogAccepted"] != true {
				t.Errorf("launch trusted a directory outside the assigned workspace: %s", target)
			}
		}
	}
	if f.existing {
		if state["theme"] != "keep" {
			t.Error("launch overwrote the provider setting")
		}
		for target, want := range before {
			if target == f.workDir {
				entry, _ := projects[target].(map[string]any)
				if entry["customSetting"] != "assigned-keep" {
					t.Error("launch overwrote the assigned project's unrelated setting")
				}
				continue
			}
			if !reflect.DeepEqual(projects[target], want) {
				t.Errorf("launch overwrote unrelated project state: %s", target)
			}
		}
	}
	credentials, err := os.ReadFile(filepath.Join(f.home, ".claude", ".credentials.json"))
	if err != nil || string(credentials) != `{"fixtureCredential":"must-survive"}` {
		t.Errorf("launch did not preserve the synthetic credentials (read error %v)", err)
	}
	credentials, err = os.ReadFile(f.credentials)
	if err != nil || string(credentials) != `{"fixtureCredential":"must-survive"}` {
		t.Errorf("launch changed the mounted credential source (read error %v)", err)
	}
}

func claudeStateConfig(fixture podTrustFixture) runtime.Config {
	return runtime.Config{Command: "claude", WorkDir: "/controller-city/rigs/team", Env: map[string]string{
		"GC_CITY": "/controller-city", "GC_AGENT": "test-worker", "HOME": fixture.home,
	}, ProcessNames: []string{"claude"}}
}

func runPodClaudeStateFixture(t *testing.T, fixture podTrustFixture, cfg runtime.Config, requireTrust bool, extraEnv ...string) (string, error) {
	t.Helper()
	p := newProviderWithOps(newFakeK8sOps())
	p.prebaked = true
	pod, err := buildPod("claude-state-test", cfg, p)
	if err != nil {
		t.Fatal(err)
	}
	fixture.bindContainerEnv(t, pod.Spec.Containers[0].Env)
	fixture.releaseStoreGate(t, pod)
	fixture.extraEnv = append(fixture.extraEnv, extraEnv...)
	args := append([]string(nil), pod.Spec.Containers[0].Args...)
	args[0] = fixture.remap(args[0])
	return runPodTrustFixture(fixture, args, fixture.workspace, requireTrust)
}

func readClaudeStateFile(t *testing.T, path string) map[string]any {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading Claude state %s: %v", path, err)
	}
	var state map[string]any
	if err := json.Unmarshal(data, &state); err != nil {
		t.Fatalf("decoding Claude state %s: %v", path, err)
	}
	return state
}

func writeClaudeStateFile(t *testing.T, path string, state map[string]any, mode os.FileMode) []byte {
	t.Helper()
	data, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
	return data
}

// TestPodClaudeStateDefaults runs the real pod entrypoint for a Claude pod
// whose credentials Secret carries only .credentials.json and whose config
// directory is empty: gc fills the unattended defaults and the provider sees
// the autoupdater disabled.
func TestPodClaudeStateDefaults(t *testing.T) {
	fixture := newPodTrustFixture(t, "rigs/team", false)
	out, err := runPodClaudeStateFixture(t, fixture, claudeStateConfig(fixture), true, "K8S_EXPECT_AUTOUPDATER=1")
	if err != nil {
		t.Fatalf("launch: %v\n%s", err, out)
	}
	if !strings.Contains(out, "provider ready") {
		t.Fatalf("provider never ran:\n%s", out)
	}
	state := readClaudeStateFile(t, fixture.statePath)
	if state["hasCompletedOnboarding"] != true {
		t.Errorf("hasCompletedOnboarding = %v, want true", state["hasCompletedOnboarding"])
	}
	if state["theme"] != "dark" {
		t.Errorf("theme = %v, want dark", state["theme"])
	}
	if state["bypassPermissionsModeAccepted"] != true {
		t.Errorf("bypassPermissionsModeAccepted = %v, want true", state["bypassPermissionsModeAccepted"])
	}
	projects, _ := state["projects"].(map[string]any)
	project, _ := projects[fixture.workDir].(map[string]any)
	if project["hasTrustDialogAccepted"] != true {
		t.Errorf("projects[%s].hasTrustDialogAccepted = %v, want true", fixture.workDir, project["hasTrustDialogAccepted"])
	}
	info, err := os.Stat(fixture.statePath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("state mode = %o, want 600", info.Mode().Perm())
	}
	fixture.assertPreserved(t)
}

// TestPodClaudeStateKeepsExistingValues checks the defaults only fill absent
// keys: present values (including false, empty string and null) and unrelated
// projects stay, and the existing file mode is kept.
func TestPodClaudeStateKeepsExistingValues(t *testing.T) {
	t.Run("keeps present values and fills missing defaults", func(t *testing.T) {
		fixture := newPodTrustFixture(t, "rigs/team", true)
		state := readClaudeStateFile(t, fixture.statePath)
		state["hasCompletedOnboarding"] = false
		state["custom"] = "keep"
		writeClaudeStateFile(t, fixture.statePath, state, 0o640)
		out, err := runPodClaudeStateFixture(t, fixture, claudeStateConfig(fixture), true, "K8S_EXPECT_AUTOUPDATER=1")
		if err != nil {
			t.Fatalf("launch: %v\n%s", err, out)
		}
		if !strings.Contains(out, "provider ready") {
			t.Fatalf("provider never ran:\n%s", out)
		}
		after := readClaudeStateFile(t, fixture.statePath)
		if after["theme"] != "keep" {
			t.Errorf("theme = %v, want keep", after["theme"])
		}
		if got, ok := after["hasCompletedOnboarding"]; !ok || got != false {
			t.Errorf("hasCompletedOnboarding = %v (present %v), want false", got, ok)
		}
		if after["bypassPermissionsModeAccepted"] != true {
			t.Errorf("bypassPermissionsModeAccepted = %v, want true", after["bypassPermissionsModeAccepted"])
		}
		if after["custom"] != "keep" {
			t.Errorf("custom = %v, want keep", after["custom"])
		}
		projects, _ := after["projects"].(map[string]any)
		project, _ := projects[fixture.workDir].(map[string]any)
		if project["hasTrustDialogAccepted"] != true {
			t.Errorf("projects[%s].hasTrustDialogAccepted = %v, want true", fixture.workDir, project["hasTrustDialogAccepted"])
		}
		if project["customSetting"] != "assigned-keep" {
			t.Errorf("projects[%s].customSetting = %v, want assigned-keep", fixture.workDir, project["customSetting"])
		}
		wantOutside := fixture.original["projects"].(map[string]any)["/outside/keep"]
		if !reflect.DeepEqual(projects["/outside/keep"], wantOutside) {
			t.Errorf("unrelated project changed: got %v, want %v", projects["/outside/keep"], wantOutside)
		}
		info, err := os.Stat(fixture.statePath)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o640 {
			t.Errorf("state mode = %o, want 640", info.Mode().Perm())
		}
		fixture.assertPreserved(t)
	})

	for _, tc := range []struct {
		name  string
		theme any
		want  any
	}{
		{"adds dark theme when absent", nil, "dark"},
		{"keeps empty theme", "", ""},
		{"keeps null theme", nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newPodTrustFixture(t, "rigs/team", true)
			state := map[string]any{
				"projects": map[string]any{
					fixture.workDir: map[string]any{"hasTrustDialogAccepted": false, "customSetting": "assigned-keep"},
				},
			}
			if tc.name != "adds dark theme when absent" {
				state["theme"] = tc.theme
			}
			writeClaudeStateFile(t, fixture.statePath, state, 0o600)
			out, err := runPodClaudeStateFixture(t, fixture, claudeStateConfig(fixture), true)
			if err != nil {
				t.Fatalf("launch: %v\n%s", err, out)
			}
			if !strings.Contains(out, "provider ready") {
				t.Fatalf("provider never ran:\n%s", out)
			}
			after := readClaudeStateFile(t, fixture.statePath)
			got, ok := after["theme"]
			if !ok || !reflect.DeepEqual(got, tc.want) {
				t.Errorf("theme = %v (present %v), want %v", got, ok, tc.want)
			}
			if after["hasCompletedOnboarding"] != true {
				t.Errorf("hasCompletedOnboarding = %v, want true", after["hasCompletedOnboarding"])
			}
			if after["bypassPermissionsModeAccepted"] != true {
				t.Errorf("bypassPermissionsModeAccepted = %v, want true", after["bypassPermissionsModeAccepted"])
			}
		})
	}
}

// TestPodClaudeStateIdempotentSecondLaunch checks a second real launch on an
// unchanged config directory leaves the state file untouched: same bytes,
// mode, inode and mtime, no temporary file and no new gc: line.
func TestPodClaudeStateIdempotentSecondLaunch(t *testing.T) {
	fixture := newPodTrustFixture(t, "rigs/team", false)
	cfg := claudeStateConfig(fixture)
	out, err := runPodClaudeStateFixture(t, fixture, cfg, true)
	if err != nil {
		t.Fatalf("first launch: %v\n%s", err, out)
	}
	if !strings.Contains(out, "provider ready") {
		t.Fatalf("first launch never reached the provider:\n%s", out)
	}
	first, err := os.ReadFile(fixture.statePath)
	if err != nil {
		t.Fatalf("first launch did not write Claude state: %v\n%s", err, out)
	}
	before, err := os.Lstat(fixture.statePath)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond)
	out, err = runPodClaudeStateFixture(t, fixture, cfg, true)
	if err != nil {
		t.Fatalf("second launch: %v\n%s", err, out)
	}
	if !strings.Contains(out, "provider ready") {
		t.Fatalf("second launch never reached the provider:\n%s", out)
	}
	if strings.Contains(out, "gc:") {
		t.Errorf("second launch logged a gc: line:\n%s", out)
	}
	second, err := os.ReadFile(fixture.statePath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(first, second) {
		t.Errorf("second launch changed state content:\nfirst:  %s\nsecond: %s", first, second)
	}
	after, err := os.Lstat(fixture.statePath)
	if err != nil {
		t.Fatal(err)
	}
	if before.Mode() != after.Mode() {
		t.Errorf("mode changed: %v -> %v", before.Mode(), after.Mode())
	}
	if !os.SameFile(before, after) {
		t.Error("second launch replaced the state file (inode changed)")
	}
	if !before.ModTime().Equal(after.ModTime()) {
		t.Errorf("mtime changed: %v -> %v", before.ModTime(), after.ModTime())
	}
	matches, err := filepath.Glob(filepath.Join(filepath.Dir(fixture.statePath), ".claude.json.*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(matches) != 0 {
		t.Errorf("temporary files left in config dir: %v", matches)
	}
}

// TestPodClaudeStateFailureWarnsWithoutBlocking checks a failing jq warns on
// stderr without blocking the provider, without changing the existing file,
// without leaving a temporary file and without printing state content.
func TestPodClaudeStateFailureWarnsWithoutBlocking(t *testing.T) {
	fixture := newPodTrustFixture(t, "rigs/team", true)
	state := readClaudeStateFile(t, fixture.statePath)
	const sentinel = "state-content-must-not-be-printed"
	state["custom"] = sentinel
	before := writeClaudeStateFile(t, fixture.statePath, state, 0o600)
	if err := os.WriteFile(filepath.Join(fixture.bin, "jq"), []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	out, err := runPodClaudeStateFixture(t, fixture, claudeStateConfig(fixture), false)
	if err != nil {
		t.Fatalf("provider was blocked: %v\n%s", err, out)
	}
	if !strings.Contains(out, "provider ready") {
		t.Fatalf("provider never ran:\n%s", out)
	}
	want := "gc: could not prepare Claude state in " + fixture.statePath
	if !strings.Contains(out, want) {
		t.Errorf("output does not contain %q:\n%s", want, out)
	}
	after, err := os.ReadFile(fixture.statePath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Errorf("existing state changed:\nbefore: %s\nafter:  %s", before, after)
	}
	matches, err := filepath.Glob(filepath.Join(filepath.Dir(fixture.statePath), ".claude.json.*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(matches) != 0 {
		t.Errorf("temporary files left in config dir: %v", matches)
	}
	if strings.Contains(out, sentinel) {
		t.Errorf("state content appeared in output:\n%s", out)
	}
}

// TestPodClaudeDisableAutoupdater checks DISABLE_AUTOUPDATER=1 reaches every
// Claude pod process (image user, dynamic user under su -, and the opt-out
// case without writing state) and never reaches a non-Claude pod.
func TestPodClaudeDisableAutoupdater(t *testing.T) {
	run := podTrustRunner(runPodTrustFixture)
	t.Run("image user process", func(t *testing.T) {
		fixture := newPodTrustFixture(t, "rigs/team", true)
		out, err := runPodClaudeStateFixture(t, fixture, claudeStateConfig(fixture), true, "K8S_EXPECT_AUTOUPDATER=1")
		if err != nil {
			t.Fatalf("launch: %v\n%s", err, out)
		}
		if !strings.Contains(out, "provider ready") {
			t.Fatalf("provider never ran:\n%s", out)
		}
	})
	t.Run("dynamic user login shell", func(t *testing.T) {
		checkPodTrustDynamicUserWithAutoupdater(t, run, "1")
	})
	t.Run("non-Claude pod", func(t *testing.T) {
		checkPodUnpreparedLaunch(t, run, "codex", false, "")
		cfg := runtime.Config{Command: "codex", WorkDir: "/controller-city/rigs/team", Env: map[string]string{"GC_CITY": "/controller-city"}}
		if script := buildAgentLaunchCommand(cfg, "tmux new-session -d -s main", true, ""); strings.Contains(script, "DISABLE_AUTOUPDATER") {
			t.Fatalf("non-Claude launch command exports DISABLE_AUTOUPDATER:\n%s", script)
		}
	})
	t.Run("Claude opt-out", func(t *testing.T) {
		checkPodUnpreparedLaunch(t, run, "claude", true, "1")
	})
}

// runPodClaudeDynamicUserFixture runs the launch command built for a
// LINUX_USERNAME pod through the same `su -` double as
// checkPodTrustDynamicUserWithAutoupdater and returns the captured output.
func runPodClaudeDynamicUserFixture(t *testing.T, fixture *podTrustFixture, cfg runtime.Config, expectAutoupdater string) (string, error) {
	t.Helper()
	fixture.statePath = filepath.Join(fixture.home, ".claude.json")
	if err := os.Remove(filepath.Join(fixture.home, ".claude", ".claude.json")); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if expectAutoupdater != "" {
		fixture.extraEnv = append(fixture.extraEnv, "K8S_EXPECT_AUTOUPDATER="+expectAutoupdater)
	}
	data, err := json.Marshal(fixture.original)
	if err != nil {
		t.Fatal(err)
	}
	// su - starts a login shell with a cleared environment: only HOME, PATH and
	// the probe's control variables survive, CLAUDE_CONFIG_DIR does not.
	suScript := `#!/bin/sh
set -eu
if [ "$1" != "-" ] || [ "$2" != "gcagent" ] || [ "$3" != "-c" ]; then
	exit 90
fi
exec env -i HOME="$HOME" PATH="$PATH" K8S_TRUST_PROBE="$K8S_TRUST_PROBE" K8S_TRUST_BINARY="$K8S_TRUST_BINARY" \
	K8S_EXPECTED_WORKDIR="$K8S_EXPECTED_WORKDIR" K8S_REQUIRE_TRUST="$K8S_REQUIRE_TRUST" K8S_SU_WORKDIR="$K8S_SU_WORKDIR" \
	${K8S_EXPECT_AUTOUPDATER:+K8S_EXPECT_AUTOUPDATER=$K8S_EXPECT_AUTOUPDATER} \
	/bin/sh -c 'cd() { command cd "$K8S_SU_WORKDIR"; }; eval "$1"' sh "$4"
`
	for file, content := range map[string]string{
		fixture.statePath: string(data),
		filepath.Join(fixture.home, ".claude", ".credentials.json"): `{"fixtureCredential":"must-survive"}`,
		filepath.Join(fixture.bin, "su"):                            suScript,
	} {
		mode := os.FileMode(0o600)
		if filepath.Base(file) == "su" {
			mode = 0o755
		}
		if err := os.WriteFile(file, []byte(content), mode); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(fixture.workDir, 0o755); err != nil {
		t.Fatal(err)
	}
	fixture.environment = append(fixture.environment, "K8S_SU_WORKDIR="+fixture.workDir)
	script := buildAgentLaunchCommand(cfg, "tmux new-session -d -s main", false, "")
	return runPodTrustFixture(*fixture, agentCommandShellArgs(script, cfg), fixture.workspace, true)
}

func assertClaudeStateIdempotent(t *testing.T, fixture podTrustFixture, cfg runtime.Config) {
	t.Helper()
	first, err := os.ReadFile(fixture.statePath)
	if err != nil {
		t.Fatal(err)
	}
	before, err := os.Lstat(fixture.statePath)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond)
	out, err := runPodClaudeStateFixture(t, fixture, cfg, true, "K8S_EXPECT_AUTOUPDATER=1")
	if err != nil {
		t.Fatalf("second launch: %v\n%s", err, out)
	}
	if !strings.Contains(out, "provider ready") {
		t.Fatalf("second launch never reached the provider:\n%s", out)
	}
	if strings.Contains(out, "gc:") {
		t.Errorf("second launch logged a gc: line:\n%s", out)
	}
	second, err := os.ReadFile(fixture.statePath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(first, second) {
		t.Errorf("second launch changed state content:\nfirst:  %s\nsecond: %s", first, second)
	}
	after, err := os.Lstat(fixture.statePath)
	if err != nil {
		t.Fatal(err)
	}
	if before.Mode() != after.Mode() {
		t.Errorf("mode changed: %v -> %v", before.Mode(), after.Mode())
	}
	if !os.SameFile(before, after) {
		t.Error("second launch replaced the state file (inode changed)")
	}
	if !before.ModTime().Equal(after.ModTime()) {
		t.Errorf("mtime changed: %v -> %v", before.ModTime(), after.ModTime())
	}
	matches, err := filepath.Glob(filepath.Join(filepath.Dir(fixture.statePath), ".claude.json.*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(matches) != 0 {
		t.Errorf("temporary files left in config dir: %v", matches)
	}
}

// TestPodClaudeStateCityOverrides checks city-declared state values win over an
// existing file and over the defaults on every start, ephemeral or persistent,
// and that invalid declarations are ignored.
func TestPodClaudeStateCityOverrides(t *testing.T) {
	t.Run("ephemeral directory gets the declared overrides", func(t *testing.T) {
		fixture := newPodTrustFixture(t, "rigs/team", false)
		cfg := claudeStateConfig(fixture)
		cfg.OperatorEnv = map[string]string{
			"GC_CLAUDE_THEME":                            "light",
			"GC_CLAUDE_HAS_COMPLETED_ONBOARDING":         "false",
			"GC_CLAUDE_BYPASS_PERMISSIONS_MODE_ACCEPTED": "false",
		}
		out, err := runPodClaudeStateFixture(t, fixture, cfg, true, "K8S_EXPECT_AUTOUPDATER=1")
		if err != nil {
			t.Fatalf("launch: %v\n%s", err, out)
		}
		if !strings.Contains(out, "provider ready") {
			t.Fatalf("provider never ran:\n%s", out)
		}
		state := readClaudeStateFile(t, fixture.statePath)
		if state["theme"] != "light" {
			t.Errorf("theme = %v, want light", state["theme"])
		}
		if state["hasCompletedOnboarding"] != false {
			t.Errorf("hasCompletedOnboarding = %v, want false", state["hasCompletedOnboarding"])
		}
		if state["bypassPermissionsModeAccepted"] != false {
			t.Errorf("bypassPermissionsModeAccepted = %v, want false", state["bypassPermissionsModeAccepted"])
		}
		projects, _ := state["projects"].(map[string]any)
		project, _ := projects[fixture.workDir].(map[string]any)
		if project["hasTrustDialogAccepted"] != true {
			t.Errorf("projects[%s].hasTrustDialogAccepted = %v, want true", fixture.workDir, project["hasTrustDialogAccepted"])
		}
		assertClaudeStateIdempotent(t, fixture, cfg)
	})

	t.Run("declared theme overrides a persistent existing theme and undeclared keys keep existing", func(t *testing.T) {
		fixture := newPodTrustFixture(t, "rigs/team", true)
		state := readClaudeStateFile(t, fixture.statePath)
		state["hasCompletedOnboarding"] = false
		state["custom"] = "keep"
		writeClaudeStateFile(t, fixture.statePath, state, 0o640)
		cfg := claudeStateConfig(fixture)
		cfg.OperatorEnv = map[string]string{"GC_CLAUDE_THEME": "light"}
		out, err := runPodClaudeStateFixture(t, fixture, cfg, true, "K8S_EXPECT_AUTOUPDATER=1")
		if err != nil {
			t.Fatalf("launch: %v\n%s", err, out)
		}
		if !strings.Contains(out, "provider ready") {
			t.Fatalf("provider never ran:\n%s", out)
		}
		after := readClaudeStateFile(t, fixture.statePath)
		if after["theme"] != "light" {
			t.Errorf("theme = %v, want light (declared over existing keep)", after["theme"])
		}
		if got, ok := after["hasCompletedOnboarding"]; !ok || got != false {
			t.Errorf("hasCompletedOnboarding = %v (present %v), want existing false", got, ok)
		}
		if after["bypassPermissionsModeAccepted"] != true {
			t.Errorf("bypassPermissionsModeAccepted = %v, want default true", after["bypassPermissionsModeAccepted"])
		}
		if after["custom"] != "keep" {
			t.Errorf("custom = %v, want keep", after["custom"])
		}
		projects, _ := after["projects"].(map[string]any)
		project, _ := projects[fixture.workDir].(map[string]any)
		if project["hasTrustDialogAccepted"] != true {
			t.Errorf("projects[%s].hasTrustDialogAccepted = %v, want true", fixture.workDir, project["hasTrustDialogAccepted"])
		}
		if project["customSetting"] != "assigned-keep" {
			t.Errorf("projects[%s].customSetting = %v, want assigned-keep", fixture.workDir, project["customSetting"])
		}
		wantOutside := fixture.original["projects"].(map[string]any)["/outside/keep"]
		if !reflect.DeepEqual(projects["/outside/keep"], wantOutside) {
			t.Errorf("unrelated project changed: got %v, want %v", projects["/outside/keep"], wantOutside)
		}
		info, err := os.Stat(fixture.statePath)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o640 {
			t.Errorf("state mode = %o, want 640", info.Mode().Perm())
		}
		assertClaudeStateIdempotent(t, fixture, cfg)
	})

	t.Run("declared booleans override existing true values", func(t *testing.T) {
		fixture := newPodTrustFixture(t, "rigs/team", true)
		state := readClaudeStateFile(t, fixture.statePath)
		state["hasCompletedOnboarding"] = true
		state["bypassPermissionsModeAccepted"] = true
		writeClaudeStateFile(t, fixture.statePath, state, 0o600)
		cfg := claudeStateConfig(fixture)
		cfg.OperatorEnv = map[string]string{
			"GC_CLAUDE_HAS_COMPLETED_ONBOARDING":         "false",
			"GC_CLAUDE_BYPASS_PERMISSIONS_MODE_ACCEPTED": "false",
		}
		out, err := runPodClaudeStateFixture(t, fixture, cfg, true, "K8S_EXPECT_AUTOUPDATER=1")
		if err != nil {
			t.Fatalf("launch: %v\n%s", err, out)
		}
		if !strings.Contains(out, "provider ready") {
			t.Fatalf("provider never ran:\n%s", out)
		}
		after := readClaudeStateFile(t, fixture.statePath)
		if after["theme"] != "keep" {
			t.Errorf("theme = %v, want undeclared existing keep", after["theme"])
		}
		if after["hasCompletedOnboarding"] != false {
			t.Errorf("hasCompletedOnboarding = %v, want declared false", after["hasCompletedOnboarding"])
		}
		if after["bypassPermissionsModeAccepted"] != false {
			t.Errorf("bypassPermissionsModeAccepted = %v, want declared false", after["bypassPermissionsModeAccepted"])
		}
		assertClaudeStateIdempotent(t, fixture, cfg)
	})

	for _, tc := range []struct {
		name     string
		existing bool
	}{
		{"invalid declared values are ignored on an ephemeral directory", false},
		{"invalid declared values are ignored on a persistent directory", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newPodTrustFixture(t, "rigs/team", tc.existing)
			cfg := claudeStateConfig(fixture)
			cfg.OperatorEnv = map[string]string{
				"GC_CLAUDE_THEME":                            "   ",
				"GC_CLAUDE_HAS_COMPLETED_ONBOARDING":         "oui",
				"GC_CLAUDE_BYPASS_PERMISSIONS_MODE_ACCEPTED": "1",
			}
			out, err := runPodClaudeStateFixture(t, fixture, cfg, true, "K8S_EXPECT_AUTOUPDATER=1")
			if err != nil {
				t.Fatalf("launch: %v\n%s", err, out)
			}
			if !strings.Contains(out, "provider ready") {
				t.Fatalf("provider never ran:\n%s", out)
			}
			after := readClaudeStateFile(t, fixture.statePath)
			wantTheme := "dark"
			if tc.existing {
				wantTheme = "keep"
			}
			if after["theme"] != wantTheme {
				t.Errorf("theme = %v, want %v", after["theme"], wantTheme)
			}
			if after["hasCompletedOnboarding"] != true {
				t.Errorf("hasCompletedOnboarding = %v, want default true", after["hasCompletedOnboarding"])
			}
			if after["bypassPermissionsModeAccepted"] != true {
				t.Errorf("bypassPermissionsModeAccepted = %v, want default true", after["bypassPermissionsModeAccepted"])
			}
		})
	}

	t.Run("dynamic user receives the declared overrides", func(t *testing.T) {
		fixture := newPodTrustFixture(t, "rigs/team", true)
		cfg := runtime.Config{Command: "claude", WorkDir: "/controller-city/rigs/team", Env: map[string]string{
			"GC_CITY": "/controller-city", "LINUX_USERNAME": "gcagent",
		}, ProcessNames: []string{"claude"}, OperatorEnv: map[string]string{
			"GC_CLAUDE_THEME":                            "light",
			"GC_CLAUDE_HAS_COMPLETED_ONBOARDING":         "false",
			"GC_CLAUDE_BYPASS_PERMISSIONS_MODE_ACCEPTED": "false",
		}}
		out, err := runPodClaudeDynamicUserFixture(t, &fixture, cfg, "1")
		if err != nil {
			t.Fatalf("launch: %v\n%s", err, out)
		}
		if !strings.Contains(out, "provider ready") {
			t.Fatalf("provider never ran:\n%s", out)
		}
		state := readClaudeStateFile(t, fixture.statePath)
		if state["theme"] != "light" {
			t.Errorf("theme = %v, want light", state["theme"])
		}
		if state["hasCompletedOnboarding"] != false {
			t.Errorf("hasCompletedOnboarding = %v, want declared false", state["hasCompletedOnboarding"])
		}
		if state["bypassPermissionsModeAccepted"] != false {
			t.Errorf("bypassPermissionsModeAccepted = %v, want declared false", state["bypassPermissionsModeAccepted"])
		}
		projects, _ := state["projects"].(map[string]any)
		project, _ := projects[fixture.workDir].(map[string]any)
		if project["hasTrustDialogAccepted"] != true {
			t.Errorf("projects[%s].hasTrustDialogAccepted = %v, want true", fixture.workDir, project["hasTrustDialogAccepted"])
		}
	})

	t.Run("city settings stay out of the container environment", func(t *testing.T) {
		fixture := newPodTrustFixture(t, "rigs/team", false)
		cfg := claudeStateConfig(fixture)
		city := map[string]string{
			"GC_CLAUDE_THEME":                            "light",
			"GC_CLAUDE_HAS_COMPLETED_ONBOARDING":         "false",
			"GC_CLAUDE_BYPASS_PERMISSIONS_MODE_ACCEPTED": "false",
		}
		cfg.OperatorEnv = city
		for name, value := range city {
			cfg.Env[name] = value
		}
		p := newProviderWithOps(newFakeK8sOps())
		p.prebaked = true
		pod, err := buildPod("claude-env-test", cfg, p)
		if err != nil {
			t.Fatal(err)
		}
		for _, variable := range pod.Spec.Containers[0].Env {
			if _, ok := city[variable.Name]; ok {
				t.Errorf("container env carries city Claude setting %s", variable.Name)
			}
		}
	})
}

// TestPodClaudeCityOverridesDisableAutoupdater checks a city declaration
// overrides the pod's DISABLE_AUTOUPDATER default for the image user and the
// dynamic user alike, and that an inherited controller value is not a city
// declaration.
func TestPodClaudeCityOverridesDisableAutoupdater(t *testing.T) {
	t.Run("declared 0 reaches the image user", func(t *testing.T) {
		fixture := newPodTrustFixture(t, "rigs/team", true)
		cfg := claudeStateConfig(fixture)
		cfg.OperatorEnv = map[string]string{"DISABLE_AUTOUPDATER": "0"}
		out, err := runPodClaudeStateFixture(t, fixture, cfg, true, "K8S_EXPECT_AUTOUPDATER=0")
		if err != nil {
			t.Fatalf("launch: %v\n%s", err, out)
		}
		if !strings.Contains(out, "provider ready") {
			t.Fatalf("provider never ran:\n%s", out)
		}
	})

	t.Run("declared 0 reaches the dynamic user", func(t *testing.T) {
		fixture := newPodTrustFixture(t, "rigs/team", true)
		cfg := runtime.Config{Command: "claude", WorkDir: "/controller-city/rigs/team", Env: map[string]string{
			"GC_CITY": "/controller-city", "LINUX_USERNAME": "gcagent",
		}, ProcessNames: []string{"claude"}, OperatorEnv: map[string]string{"DISABLE_AUTOUPDATER": "0"}}
		out, err := runPodClaudeDynamicUserFixture(t, &fixture, cfg, "0")
		if err != nil {
			t.Fatalf("launch: %v\n%s", err, out)
		}
		if !strings.Contains(out, "provider ready") {
			t.Fatalf("provider never ran:\n%s", out)
		}
	})

	t.Run("no declaration gives 1", func(t *testing.T) {
		fixture := newPodTrustFixture(t, "rigs/team", true)
		out, err := runPodClaudeStateFixture(t, fixture, claudeStateConfig(fixture), true, "K8S_EXPECT_AUTOUPDATER=1")
		if err != nil {
			t.Fatalf("launch: %v\n%s", err, out)
		}
		if !strings.Contains(out, "provider ready") {
			t.Fatalf("provider never ran:\n%s", out)
		}
	})

	t.Run("inherited controller value is not a declaration", func(t *testing.T) {
		fixture := newPodTrustFixture(t, "rigs/team", true)
		cfg := claudeStateConfig(fixture)
		cfg.Env["DISABLE_AUTOUPDATER"] = "0"
		out, err := runPodClaudeStateFixture(t, fixture, cfg, true, "K8S_EXPECT_AUTOUPDATER=1")
		if err != nil {
			t.Fatalf("launch: %v\n%s", err, out)
		}
		if !strings.Contains(out, "provider ready") {
			t.Fatalf("provider never ran:\n%s", out)
		}
	})
}

// TestPodLaunchFileQuotesCityValues checks a city theme carrying a single quote
// and a dollar sign reaches the state file verbatim and produces no stray
// output, and that the dynamic-user launch command carries the export and the
// state preparation.
func TestPodLaunchFileQuotesCityValues(t *testing.T) {
	for i, theme := range []string{
		`it's $HOME`,
		"mix ' \" \\ $HOME `tick`",
	} {
		t.Run(fmt.Sprintf("theme %d", i), func(t *testing.T) {
			fixture := newPodTrustFixture(t, "rigs/team", false)
			cfg := claudeStateConfig(fixture)
			cfg.OperatorEnv = map[string]string{"GC_CLAUDE_THEME": theme}
			out, err := runPodClaudeStateFixture(t, fixture, cfg, true, "K8S_EXPECT_AUTOUPDATER=1")
			if err != nil {
				t.Fatalf("launch: %v\n%s", err, out)
			}
			if !strings.Contains(out, "provider ready") {
				t.Fatalf("provider never ran:\n%s", out)
			}
			if strings.Contains(out, "gc:") {
				t.Errorf("launch logged a gc: line:\n%s", out)
			}
			state := readClaudeStateFile(t, fixture.statePath)
			if state["theme"] != theme {
				t.Errorf("theme = %q, want %q", state["theme"], theme)
			}
			if state["hasCompletedOnboarding"] != true {
				t.Errorf("hasCompletedOnboarding = %v, want true", state["hasCompletedOnboarding"])
			}
			if state["bypassPermissionsModeAccepted"] != true {
				t.Errorf("bypassPermissionsModeAccepted = %v, want true", state["bypassPermissionsModeAccepted"])
			}
			projects, _ := state["projects"].(map[string]any)
			project, _ := projects[fixture.workDir].(map[string]any)
			if project["hasTrustDialogAccepted"] != true {
				t.Errorf("projects[%s].hasTrustDialogAccepted = %v, want true", fixture.workDir, project["hasTrustDialogAccepted"])
			}
		})
	}

	t.Run("dynamic user launch command carries export and prep", func(t *testing.T) {
		cfg := runtime.Config{Command: "claude", WorkDir: "/controller-city/rigs/team", Env: map[string]string{
			"GC_CITY": "/controller-city", "LINUX_USERNAME": "gcagent",
		}, ProcessNames: []string{"claude"}, OperatorEnv: map[string]string{
			"DISABLE_AUTOUPDATER": "0",
			"GC_CLAUDE_THEME":     "light",
		}}
		script := buildAgentLaunchCommand(cfg, "tmux new-session -d -s main", false, "")
		if strings.Contains(script, "DISABLE_AUTOUPDATER=1") {
			t.Errorf("dynamic-user launch command still exports the default DISABLE_AUTOUPDATER=1:\n%s", script)
		}
		for _, want := range []string{"DISABLE_AUTOUPDATER=", ".claude.json", "light"} {
			if !strings.Contains(script, want) {
				t.Errorf("dynamic-user launch command misses %q:\n%s", want, script)
			}
		}
	})
}

// TestClaudeTrustPrepHasNoSingleQuote keeps claudeTrustPrep safe inside the
// single-quoted printf argument of the launch file write.
func TestClaudeTrustPrepHasNoSingleQuote(t *testing.T) {
	if strings.Contains(claudeTrustPrep, "'") {
		t.Fatal("claudeTrustPrep must not contain a single quote")
	}
}

func boolInt(value bool) int {
	if value {
		return 1
	}
	return 0
}
