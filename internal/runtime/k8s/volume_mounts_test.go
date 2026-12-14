package k8s

import (
	"context"
	"encoding/json"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"

	"github.com/gastownhall/gascity/internal/runtime"
)

func volumeNames(pod *corev1.Pod) []string {
	names := make([]string, 0, len(pod.Spec.Volumes))
	for _, v := range pod.Spec.Volumes {
		names = append(names, v.Name)
	}
	return names
}

func mountByPath(mounts []corev1.VolumeMount, mountPath string) *corev1.VolumeMount {
	for i := range mounts {
		if mounts[i].MountPath == mountPath {
			return &mounts[i]
		}
	}
	return nil
}

func claimOf(t *testing.T, pod *corev1.Pod, volumeName string) *corev1.PersistentVolumeClaimVolumeSource {
	t.Helper()
	for _, v := range pod.Spec.Volumes {
		if v.Name == volumeName {
			if v.PersistentVolumeClaim == nil {
				t.Fatalf("volume %q is not a PersistentVolumeClaim: %#v", volumeName, v.VolumeSource)
			}
			return v.PersistentVolumeClaim
		}
	}
	t.Fatalf("pod has no volume %q (volumes: %v)", volumeName, volumeNames(pod))
	return nil
}

// stagedConfig is a session whose work_dir differs from the city, so a pod
// without a city volume stages it through an init container.
func stagedConfig() runtime.Config {
	return runtime.Config{
		Command: "/bin/bash",
		WorkDir: "/city/rig",
		Env:     map[string]string{"GC_AGENT": "rig/polecat", "GC_CITY": "/city"},
	}
}

func TestBuildPodWithoutVolumeMountsIsUnchanged(t *testing.T) {
	for _, mounts := range [][]runtime.K8sVolumeMount{nil, {}} {
		p := newProviderWithOps(newFakeK8sOps())
		p.volumeMounts = mounts
		pod, err := buildPod("test-session", stagedConfig(), p)
		if err != nil {
			t.Fatal(err)
		}
		if got, want := volumeNames(pod), []string{"ws", "claude-config", "city"}; !reflect.DeepEqual(got, want) {
			t.Errorf("volumes = %v, want %v", got, want)
		}
		for _, v := range pod.Spec.Volumes {
			if v.PersistentVolumeClaim != nil {
				t.Errorf("volume %q is a PersistentVolumeClaim without a volume_mounts setting", v.Name)
			}
		}
		if len(pod.Spec.InitContainers) != 1 {
			t.Fatalf("init containers = %d, want the staging container", len(pod.Spec.InitContainers))
		}
		if !strings.Contains(pod.Spec.Containers[0].Args[0], ".gc-workspace-ready") {
			t.Error("entrypoint does not wait for the workspace-ready marker")
		}
	}
}

func TestBuildPodMountsVolumeClaims(t *testing.T) {
	p := newProviderWithOps(newFakeK8sOps())
	p.volumeMounts = []runtime.K8sVolumeMount{
		{Claim: "shared-cache", MountPath: "/cache", ReadOnly: true},
		{Claim: "scratch", MountPath: "/scratch", SubPath: "agents/one"},
	}
	pod, err := buildPod("test-session", stagedConfig(), p)
	if err != nil {
		t.Fatal(err)
	}
	agent := pod.Spec.Containers[0]

	cache := mountByPath(agent.VolumeMounts, "/cache")
	if cache == nil || !cache.ReadOnly || cache.SubPath != "" {
		t.Fatalf("/cache mount = %#v, want a read-only mount without sub_path", cache)
	}
	if claim := claimOf(t, pod, cache.Name); claim.ClaimName != "shared-cache" || !claim.ReadOnly {
		t.Errorf("/cache volume = %#v, want shared-cache read-only", claim)
	}
	scratch := mountByPath(agent.VolumeMounts, "/scratch")
	if scratch == nil || scratch.ReadOnly || scratch.SubPath != "agents/one" {
		t.Fatalf("/scratch mount = %#v, want a writable mount of agents/one", scratch)
	}
	if claim := claimOf(t, pod, scratch.Name); claim.ClaimName != "scratch" || claim.ReadOnly {
		t.Errorf("/scratch volume = %#v, want scratch writable", claim)
	}

	// The staging init container writes only the workspace and the city stage,
	// so it mounts none of the claims.
	if len(pod.Spec.InitContainers) != 1 {
		t.Fatalf("init containers = %d, want the staging container", len(pod.Spec.InitContainers))
	}
	for _, m := range pod.Spec.InitContainers[0].VolumeMounts {
		if strings.HasPrefix(m.Name, "gc-volume-") {
			t.Errorf("init container mounts claim volume %q at %s", m.Name, m.MountPath)
		}
	}
	// The ws volume is still the workspace root of a staged pod.
	if m := mountByPath(agent.VolumeMounts, "/workspace"); m == nil || m.Name != "ws" {
		t.Errorf("/workspace mount = %#v, want the ws emptyDir", m)
	}

	seen := map[string]bool{}
	for _, v := range pod.Spec.Volumes {
		if seen[v.Name] {
			t.Errorf("volume name %q is duplicated", v.Name)
		}
		seen[v.Name] = true
	}
}

func TestBuildPodMountsClaimUnderWorkspaceOnlyWhenTheCityIsInPlace(t *testing.T) {
	nested := runtime.K8sVolumeMount{Claim: "rig-data", MountPath: "/workspace/rigs/gascity", SubPath: "rigs/gascity"}
	cityVolume := runtime.K8sVolumeMount{Claim: "city-data", MountPath: "/workspace"}

	// Staging would copy the controller's files over a claim mounted under
	// /workspace, so a pod that stages refuses it.
	staged := newProviderWithOps(newFakeK8sOps())
	staged.volumeMounts = []runtime.K8sVolumeMount{nested}
	_, err := buildPod("test-session", stagedConfig(), staged)
	if err == nil || !strings.Contains(err.Error(), "staging would copy") || !strings.Contains(err.Error(), "/workspace/rigs/gascity") {
		t.Fatalf("staged pod with a claim under /workspace: error = %v, want the staging refusal", err)
	}
	if err := staged.validateVolumeMountsForCity("", ""); err == nil {
		t.Error("the construction-time check accepts a claim under /workspace on a staging provider")
	}

	for name, configure := range map[string]func(p *Provider){
		"prebaked":    func(p *Provider) { p.prebaked = true; p.volumeMounts = []runtime.K8sVolumeMount{nested} },
		"city volume": func(p *Provider) { p.volumeMounts = []runtime.K8sVolumeMount{cityVolume, nested} },
	} {
		t.Run(name, func(t *testing.T) {
			p := newProviderWithOps(newFakeK8sOps())
			configure(p)
			pod, err := buildPod("test-session", stagedConfig(), p)
			if err != nil {
				t.Fatalf("buildPod: %v", err)
			}
			if len(pod.Spec.InitContainers) != 0 {
				t.Errorf("init containers = %d, want none: the city is in place", len(pod.Spec.InitContainers))
			}
			m := mountByPath(pod.Spec.Containers[0].VolumeMounts, "/workspace/rigs/gascity")
			if m == nil || m.SubPath != "rigs/gascity" {
				t.Fatalf("nested mount = %#v, want the rig claim with its sub_path", m)
			}
			if claim := claimOf(t, pod, m.Name); claim.ClaimName != "rig-data" {
				t.Errorf("nested volume claim = %q, want rig-data", claim.ClaimName)
			}
		})
	}
}

func TestBuildPodRefusesClaimOverlappingTheControllerCityVolume(t *testing.T) {
	cfg := stagedConfig() // work_dir /city/rig under GC_CITY /city: gc mounts a city volume at /city
	for _, mountPath := range []string{"/city", "/city/rigs"} {
		p := newProviderWithOps(newFakeK8sOps())
		p.volumeMounts = []runtime.K8sVolumeMount{{Claim: "c", MountPath: mountPath}}
		_, err := buildPod("test-session", cfg, p)
		if err == nil || !strings.Contains(err.Error(), "controller city path") {
			t.Errorf("mount at %s: error = %v, want the city volume overlap refusal", mountPath, err)
		}
	}
	// A sibling that only shares a name prefix does not overlap.
	p := newProviderWithOps(newFakeK8sOps())
	p.volumeMounts = []runtime.K8sVolumeMount{{Claim: "c", MountPath: "/city-cache"}}
	if _, err := buildPod("test-session", cfg, p); err != nil {
		t.Errorf("mount at /city-cache: %v", err)
	}
	// With the work directory at the city root gc mounts no city volume, so the
	// controller city path is free.
	cfg.WorkDir = "/city"
	p = newProviderWithOps(newFakeK8sOps())
	p.volumeMounts = []runtime.K8sVolumeMount{{Claim: "c", MountPath: "/city"}}
	if _, err := buildPod("test-session", cfg, p); err != nil {
		t.Errorf("mount at /city with no city volume: %v", err)
	}
}

func TestBuildPodRefusesLinuxUsernameOnACityVolume(t *testing.T) {
	cfg := stagedConfig()
	cfg.Env["LINUX_USERNAME"] = "agent"
	p := newProviderWithOps(newFakeK8sOps())
	p.volumeMounts = []runtime.K8sVolumeMount{{Claim: "city-data", MountPath: "/workspace"}}
	_, err := buildPod("test-session", cfg, p)
	if err == nil || !strings.Contains(err.Error(), "LINUX_USERNAME") || !strings.Contains(err.Error(), "ownership") {
		t.Fatalf("error = %v, want the LINUX_USERNAME refusal", err)
	}

	// A claim elsewhere leaves the legacy path alone.
	p = newProviderWithOps(newFakeK8sOps())
	p.volumeMounts = []runtime.K8sVolumeMount{{Claim: "shared-cache", MountPath: "/cache"}}
	if _, err := buildPod("test-session", cfg, p); err != nil {
		t.Fatalf("LINUX_USERNAME with a /cache volume: %v", err)
	}
}

func TestBuildPodVolumeCoveringTheCitySkipsStaging(t *testing.T) {
	p := newProviderWithOps(newFakeK8sOps())
	p.volumeMounts = []runtime.K8sVolumeMount{
		{Claim: "data-example-city-0", MountPath: "/workspace", SubPath: "cities/example-city"},
		{Claim: "shared-cache", MountPath: "/cache", ReadOnly: true},
	}
	cfg := stagedConfig()
	cfg.OverlayDir = "/some/overlay"
	cfg.CopyFiles = []runtime.CopyEntry{{Src: "/some/file", RelDst: "file"}}
	pod, err := buildPod("test-session", cfg, p)
	if err != nil {
		t.Fatal(err)
	}
	if len(pod.Spec.InitContainers) != 0 {
		t.Errorf("init containers = %d, want none: the volume already holds the city", len(pod.Spec.InitContainers))
	}
	for _, name := range volumeNames(pod) {
		if name == "ws" || name == "city" {
			t.Errorf("pod keeps the %q emptyDir next to a volume at /workspace", name)
		}
	}
	agent := pod.Spec.Containers[0]
	city := mountByPath(agent.VolumeMounts, "/workspace")
	if city == nil || city.SubPath != "cities/example-city" || city.ReadOnly {
		t.Fatalf("/workspace mount = %#v, want the writable city sub_path", city)
	}
	if claim := claimOf(t, pod, city.Name); claim.ClaimName != "data-example-city-0" {
		t.Errorf("/workspace volume claim = %q, want data-example-city-0", claim.ClaimName)
	}
	if mountByPath(agent.VolumeMounts, "/cache") == nil {
		t.Error("the volume that does not hold the city is not mounted")
	}
	entrypoint := agent.Args[0]
	if strings.Contains(entrypoint, ".gc-workspace-ready") {
		t.Error("entrypoint waits for a workspace-ready marker nobody writes on a city volume")
	}
	marker := pod.Annotations[storeReadyMarkerAnnotation]
	if !strings.HasPrefix(marker, "/tmp/gc-store-ready-") || !strings.Contains(entrypoint, marker) {
		t.Errorf("entrypoint does not wait on the store-ready marker %q", marker)
	}
}

func TestBuildPodCityVolumeWithRigHasNoProjectionMarker(t *testing.T) {
	p := newProviderWithOps(newFakeK8sOps())
	p.volumeMounts = []runtime.K8sVolumeMount{{Claim: "city", MountPath: "/workspace"}}
	cfg := rigProjectionTestFixture(t)
	pod, err := buildPod("rig-agent", cfg, p)
	if err != nil {
		t.Fatal(err)
	}
	if podEnvValue(pod, "GC_RIG_PROJECTION_MARKER") != "" || strings.Contains(pod.Spec.Containers[0].Args[0], "gc-rig-projection-ready-") {
		t.Error("a city volume pod waits for a rig projection nobody applies")
	}
}

func TestBuildPodRejectsMalformedVolumeMounts(t *testing.T) {
	tests := []struct {
		name         string
		secretMounts []runtime.K8sSecretMount
		mounts       []runtime.K8sVolumeMount
		want         string
	}{
		{"blank claim", nil, []runtime.K8sVolumeMount{{MountPath: "/data"}}, "non-blank"},
		{"relative mount path", nil, []runtime.K8sVolumeMount{{Claim: "c", MountPath: "data"}}, "absolute"},
		{"duplicate mount path", nil, []runtime.K8sVolumeMount{{Claim: "a", MountPath: "/data"}, {Claim: "b", MountPath: "/data"}}, "duplicated"},
		{"default secret mount", nil, []runtime.K8sVolumeMount{{Claim: "c", MountPath: "/tmp/claude-secret"}}, "Secret mount"},
		{"configured secret mount", []runtime.K8sSecretMount{{Secret: "s", MountPath: "/run/service"}}, []runtime.K8sVolumeMount{{Claim: "c", MountPath: "/run/service"}}, "Secret mount"},
		{"absolute sub path", nil, []runtime.K8sVolumeMount{{Claim: "c", MountPath: "/data", SubPath: "/x"}}, "relative"},
		{"dot-dot sub path", nil, []runtime.K8sVolumeMount{{Claim: "c", MountPath: "/data", SubPath: "../x"}}, ".."},
		{"read-only city", nil, []runtime.K8sVolumeMount{{Claim: "c", MountPath: "/workspace", ReadOnly: true}}, "read_only"},
		{"under workspace without a city volume", nil, []runtime.K8sVolumeMount{{Claim: "c", MountPath: "/workspace/rigs/x"}}, "staging would copy"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := newProviderWithOps(newFakeK8sOps())
			p.secretMounts, p.volumeMounts = tt.secretMounts, tt.mounts
			_, err := buildPod("test-session", runtime.Config{}, p)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("buildPod error = %v, want text %q", err, tt.want)
			}
		})
	}
}

func TestResolveVolumeMountsExportedWrapper(t *testing.T) {
	configured := []runtime.K8sVolumeMount{{Claim: "from-config", MountPath: "/workspace"}}
	t.Setenv(volumeMountsEnv, "")
	got, err := ResolveVolumeMounts(configured, nil)
	if err != nil || !reflect.DeepEqual(got, configured) {
		t.Fatalf("ResolveVolumeMounts = %#v, %v; want the configured list", got, err)
	}
	t.Setenv(volumeMountsEnv, "not json")
	if _, err := ResolveVolumeMounts(configured, nil); err == nil {
		t.Fatal("ResolveVolumeMounts accepted an unparsable GC_K8S_VOLUME_MOUNTS")
	}
}

func TestResolveVolumeMountsEnvironment(t *testing.T) {
	configured := []runtime.K8sVolumeMount{{Claim: "from-config", MountPath: "/workspace"}}
	fromEnv := []runtime.K8sVolumeMount{
		{Claim: "from-env", MountPath: "/workspace", SubPath: "cities/example-city"},
		{Claim: "shared-cache", MountPath: "/cache", ReadOnly: true},
	}
	const envJSON = `[{"claim":"from-env","mount_path":"/workspace","sub_path":"cities/example-city"},` +
		`{"claim":"shared-cache","mount_path":"/cache","read_only":true}]`

	t.Run("unset keeps the configured list", func(t *testing.T) {
		t.Setenv(volumeMountsEnv, "")
		got, err := resolveVolumeMounts(configured, nil)
		if err != nil || !reflect.DeepEqual(got, configured) {
			t.Fatalf("resolveVolumeMounts = %#v, %v; want the configured list", got, err)
		}
	})
	t.Run("environment replaces the configured list", func(t *testing.T) {
		t.Setenv(volumeMountsEnv, envJSON)
		got, err := resolveVolumeMounts(configured, nil)
		if err != nil || !reflect.DeepEqual(got, fromEnv) {
			t.Fatalf("resolveVolumeMounts = %#v, %v; want %#v", got, err, fromEnv)
		}
	})
	t.Run("environment alone", func(t *testing.T) {
		t.Setenv(volumeMountsEnv, envJSON)
		got, err := resolveVolumeMounts(nil, nil)
		if err != nil || !reflect.DeepEqual(got, fromEnv) {
			t.Fatalf("resolveVolumeMounts = %#v, %v; want %#v", got, err, fromEnv)
		}
	})
	t.Run("empty array clears the configured list", func(t *testing.T) {
		t.Setenv(volumeMountsEnv, "[]")
		got, err := resolveVolumeMounts(configured, nil)
		if err != nil || len(got) != 0 {
			t.Fatalf("resolveVolumeMounts = %#v, %v; want an empty list", got, err)
		}
	})
	t.Run("same pod from either source", func(t *testing.T) {
		t.Setenv(volumeMountsEnv, envJSON)
		viaEnv, err := resolveVolumeMounts(nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Setenv(volumeMountsEnv, "")
		viaConfig, err := resolveVolumeMounts(fromEnv, nil)
		if err != nil {
			t.Fatal(err)
		}
		build := func(mounts []runtime.K8sVolumeMount) *corev1.Pod {
			p := newProviderWithOps(newFakeK8sOps())
			p.volumeMounts = mounts
			pod, err := buildPod("test-session", stagedConfig(), p)
			if err != nil {
				t.Fatal(err)
			}
			return pod
		}
		a, b := build(viaEnv), build(viaConfig)
		// The container environment is built from a map, so its order varies
		// from run to run; compare it by name.
		for _, pod := range []*corev1.Pod{a, b} {
			for i := range pod.Spec.Containers {
				env := pod.Spec.Containers[i].Env
				sort.Slice(env, func(x, y int) bool { return env[x].Name < env[y].Name })
			}
		}
		// The store-ready marker carries a per-pod nonce.
		nonce := regexp.MustCompile(`gc-store-ready-[0-9a-f]+`)
		aJSON, _ := json.MarshalIndent(a.Spec, "", " ")
		bJSON, _ := json.MarshalIndent(b.Spec, "", " ")
		aJSON, bJSON = nonce.ReplaceAll(aJSON, []byte("gc-store-ready-N")), nonce.ReplaceAll(bJSON, []byte("gc-store-ready-N"))
		if string(aJSON) != string(bJSON) {
			t.Errorf("pod from GC_K8S_VOLUME_MOUNTS differs from the pod from volume_mounts:\n%s\n----\n%s", aJSON, bJSON)
		}
	})
	for _, tc := range []struct {
		name, value, want string
	}{
		{"not json", `not json`, "parsing GC_K8S_VOLUME_MOUNTS"},
		{"not an array", `{"claim":"c","mount_path":"/data"}`, "parsing GC_K8S_VOLUME_MOUNTS"},
		{"unknown field", `[{"claim":"c","mount_path":"/data","readonly":true}]`, "parsing GC_K8S_VOLUME_MOUNTS"},
		{"trailing data", `[] []`, "parsing GC_K8S_VOLUME_MOUNTS"},
		{"invalid entry", `[{"claim":"c","mount_path":"data"}]`, "GC_K8S_VOLUME_MOUNTS[0].mount_path"},
		{"collides with a secret mount", `[{"claim":"c","mount_path":"/tmp/claude-secret"}]`, "Secret mount"},
	} {
		t.Run("rejects "+tc.name, func(t *testing.T) {
			t.Setenv(volumeMountsEnv, tc.value)
			_, err := resolveVolumeMounts(configured, nil)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("resolveVolumeMounts error = %v, want text %q", err, tc.want)
			}
		})
	}
	t.Run("configured list is validated too", func(t *testing.T) {
		t.Setenv(volumeMountsEnv, "")
		_, err := resolveVolumeMounts([]runtime.K8sVolumeMount{{Claim: "c", MountPath: "data"}}, nil)
		if err == nil || !strings.Contains(err.Error(), "session.k8s.volume_mounts[0].mount_path") {
			t.Fatalf("resolveVolumeMounts error = %v, want it to name session.k8s.volume_mounts", err)
		}
	})
}

func TestStartOnCityVolumeLeavesTheControllersCityAlone(t *testing.T) {
	cfg := rigProjectionTestFixture(t)
	cfg.Env["GC_BEADS_PROJECT_ID"] = "project-cs"
	cfg.Env["GC_BEADS_PREFIX"] = "cs"
	cfg.Env["GC_DOLT_DATABASE"] = "bd_project_cs"
	cfg.Env["GC_DOLT_PORT"] = "31364"
	cfg.Env["GC_STORE_ROOT"] = cfg.Env["GC_CITY"]

	fake := newFakeK8sOps()
	p := newProviderWithOps(fake)
	p.postStartSettle = 0
	p.volumeMounts = []runtime.K8sVolumeMount{{Claim: "data-example-city-0", MountPath: "/workspace", SubPath: "cities/example-city"}}
	fake.setExecResult(SanitizeName("rig-agent"), []string{"tmux", "has-session", "-t", "main"}, "", nil)
	if err := p.Start(context.Background(), "rig-agent", cfg); err != nil {
		t.Fatalf("Start: %v", err)
	}

	for _, call := range fake.calls {
		switch call.method {
		case "execInPod":
			cmd := call.cmd
			switch {
			case call.stdin != "":
				// City copies and the remote-stage record both stream stdin.
				t.Errorf("data streamed into a pod whose volume already holds the city: %v", cmd)
			case isPodCityInit(cmd):
				t.Errorf("gc init ran in a pod whose volume already holds the city: %v", cmd)
			case len(cmd) >= 2 && cmd[0] == "touch" && strings.Contains(cmd[1], ".gc-workspace-ready"):
				t.Errorf("workspace-ready marker touched: %v", cmd)
			case len(cmd) >= 3 && cmd[0] == "sh" && strings.Contains(cmd[2], "remote-stage.toml"):
				t.Errorf("remote-stage record written into the controller's city: %v", cmd)
			case len(cmd) >= 3 && cmd[0] == "sh" && strings.Contains(cmd[2], "__GC_SITE_BINDING_MISSING__"):
				t.Errorf("site binding read for a projection a city volume must not get: %v", cmd)
			case len(cmd) >= 4 && cmd[0] == "sh" && cmd[3] == "gc-rig-projection":
				t.Errorf("rig projection written over the controller's city: %v", cmd)
			case len(cmd) >= 3 && cmd[0] == "sh" && strings.Contains(cmd[2], "m.update(p)"):
				t.Errorf(".beads/metadata.json rewritten on the controller's own store: %v", cmd)
			}
		}
	}

	// The scope identity is still verified, and the entrypoint is released
	// only after that check, as for a prebaked pod.
	check := findExecCall(fake.calls, func(cmd []string) bool {
		return len(cmd) >= 3 && cmd[0] == "sh" && strings.Contains(cmd[2], "hosted Dolt scoped beads files are incomplete")
	})
	release := findExecCall(fake.calls, func(cmd []string) bool {
		return len(cmd) == 2 && cmd[0] == "touch" && strings.HasPrefix(cmd[1], "/tmp/gc-store-ready-")
	})
	if check < 0 || release < check {
		t.Fatalf("store check at %d, release at %d; want the check first", check, release)
	}
	if pod := fake.pods[SanitizeName("rig-agent")]; pod == nil || len(pod.Spec.InitContainers) != 0 {
		t.Fatal("Start left an init container on a city volume pod")
	}
}

func TestStartWithoutCityVolumeStillStages(t *testing.T) {
	// The same session on a provider with no volume at /workspace takes the
	// historical path: the city is copied in and initialized.
	fake := newFakeK8sOps()
	p := newProviderWithOps(fake)
	p.postStartSettle = 0
	p.volumeMounts = []runtime.K8sVolumeMount{{Claim: "shared-cache", MountPath: "/cache", ReadOnly: true}}
	fake.setExecResult(SanitizeName("gc-test-agent"), []string{"tmux", "has-session", "-t", "main"}, "", nil)
	// work_dir is the city root, so no init container waits to be staged.
	// The city is a path no machine has, so staging it copies nothing.
	city := absentHostPath(t, "city")
	cfg := stagedConfig()
	cfg.WorkDir = city
	cfg.Env["GC_CITY"] = city
	if err := p.Start(context.Background(), "gc-test-agent", cfg); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if findExecCall(fake.calls, func(cmd []string) bool { return isPodCityInit(cmd) }) < 0 {
		t.Error("a pod with only a /cache volume did not get the city initialized in it")
	}
	if findExecCall(fake.calls, func(cmd []string) bool {
		return len(cmd) >= 2 && cmd[0] == "touch" && strings.Contains(cmd[1], ".gc-workspace-ready")
	}) < 0 {
		t.Error("a pod with only a /cache volume was not released through the workspace-ready marker")
	}
}
