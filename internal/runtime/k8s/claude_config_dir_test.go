package k8s

import (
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

func credentialCopyTarget(dir string) string {
	return "mkdir -p '" + dir + "' && cp -rL /tmp/claude-secret/. '" + dir + "'/"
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
	if !strings.Contains(entrypoint, credentialCopyTarget(dir)) {
		t.Errorf("entrypoint does not seed the credentials into %s:\n%s", dir, entrypoint)
	}
	if strings.Contains(entrypoint, podLocalClaudeDir) {
		t.Errorf("entrypoint still names the pod-local %s", podLocalClaudeDir)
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
			if !strings.Contains(agent.Args[0], credentialCopyTarget(podLocalClaudeDir)) {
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
