package main

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/fsys"
	"github.com/gastownhall/gascity/internal/materialize"
	"github.com/gastownhall/gascity/internal/runtime"
)

// cityVolumeConfig returns a one-agent city whose sessions run on k8s with
// the claim of the city mounted at /workspace, and whose pack skills live in
// packSkills (a "cache" the pod cannot see).
func cityVolumeConfig(packSkills string) *config.City {
	return &config.City{
		PackSkillsDir: packSkills,
		Session: config.SessionConfig{
			Provider: "k8s",
			K8s: config.K8sConfig{
				VolumeMounts: []config.K8sVolumeMount{{Claim: "city-claim", MountPath: "/workspace"}},
			},
		},
		Agents: []config.Agent{{Name: "x", Scope: "city", Provider: "claude"}},
	}
}

// TestStage1CopiesSkillsOntoCityVolume is the end-to-end proof of point 2 of
// gascity#39. The session runs in a pod that reads the city directory through
// a volume shared with the controller, but not the controller's pack cache.
// Stage 1 must therefore write real skill directories into the scope root:
// after the cache is gone every sink entry still leads to a SKILL.md.
func TestStage1CopiesSkillsOntoCityVolume(t *testing.T) {
	clearGCEnv(t)
	t.Setenv("GC_SESSION", "k8s")
	cityPath := t.TempDir()
	cache := filepath.Join(t.TempDir(), "pack-cache", "skills")
	writeSkillSource(t, filepath.Join(cache, "plan"))
	writeSkillSource(t, filepath.Join(cache, "review"))
	cfg := cityVolumeConfig(cache)
	// The configured provider is empty and GC_SESSION selects the runtime,
	// the case that started the report.
	cfg.Session.Provider = ""
	sink := filepath.Join(cityPath, ".claude", "skills")

	var stderr bytes.Buffer
	if err := runStage1SkillMaterialization(cityPath, cfg, &stderr); err != nil {
		t.Fatalf("runStage1SkillMaterialization: %v", err)
	}
	if err := os.RemoveAll(filepath.Dir(cache)); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"plan", "review"} {
		fi, err := os.Lstat(filepath.Join(sink, name))
		if err != nil {
			t.Fatalf("skill %q missing from the sink (stderr: %s): %v", name, stderr.String(), err)
		}
		if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
			t.Errorf("skill %q is %v, want a real directory", name, fi.Mode())
		}
		body, err := os.ReadFile(filepath.Join(sink, name, "SKILL.md"))
		if err != nil || !strings.Contains(string(body), "name: "+name) {
			t.Errorf("skill %q SKILL.md unreadable without the cache: %v", name, err)
		}
	}
	if got := manifestCopies(t, sink); len(got) != 2 {
		t.Errorf("manifest records %d copies, want 2: %v", len(got), got)
	}
}

// TestStage1CityVolumeCopyLifecycle follows the sink over later passes: a
// second pass writes nothing, a skill removed from the pack is pruned, a
// dangling link left by an earlier link-mode pass is replaced, and a skill the
// user placed by hand is never touched.
func TestStage1CityVolumeCopyLifecycle(t *testing.T) {
	clearGCEnv(t)
	t.Setenv("GC_SESSION", "k8s")
	cityPath := t.TempDir()
	cache := filepath.Join(t.TempDir(), "skills")
	writeSkillSource(t, filepath.Join(cache, "plan"))
	writeSkillSource(t, filepath.Join(cache, "review"))
	cfg := cityVolumeConfig(cache)
	sink := filepath.Join(cityPath, ".claude", "skills")

	// A link-mode pass of an earlier configuration left a dangling gc link,
	// and the user keeps a skill of their own next to it.
	if err := os.MkdirAll(sink, 0o755); err != nil {
		t.Fatal(err)
	}
	// Its target is under the pack's cache root, which gc owns, and no longer
	// exists: a link the controller laid and a pod cannot follow.
	gone := filepath.Join(cache, "retired-plan")
	if err := os.Symlink(gone, filepath.Join(sink, "plan")); err != nil {
		t.Fatal(err)
	}
	mine := filepath.Join(sink, "mine")
	writeSkillSource(t, mine)
	mineBody, err := os.ReadFile(filepath.Join(mine, "SKILL.md"))
	if err != nil {
		t.Fatal(err)
	}

	var stderr bytes.Buffer
	run := func() {
		t.Helper()
		stderr.Reset()
		if err := runStage1SkillMaterialization(cityPath, cfg, &stderr); err != nil {
			t.Fatalf("runStage1SkillMaterialization: %v", err)
		}
	}
	run()
	fi, err := os.Lstat(filepath.Join(sink, "plan"))
	if err != nil || fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		t.Fatalf("dangling link at plan not replaced by a directory: %v, %v (stderr: %s)", fi, err, stderr.String())
	}
	if got, err := os.ReadFile(filepath.Join(mine, "SKILL.md")); err != nil || string(got) != string(mineBody) {
		t.Errorf("hand-placed skill changed: %q, %v", got, err)
	}
	if _, ok := manifestCopies(t, sink)["mine"]; ok {
		t.Error("hand-placed skill is recorded as gc-owned")
	}

	// Second pass: nothing is rewritten.
	before := snapshotModTimes(t, sink)
	manifestBefore, err := os.ReadFile(filepath.Join(sink, ".gc-skill-ownership.json"))
	if err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	for path := range before {
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatal(err)
		}
	}
	before = snapshotModTimes(t, sink)
	run()
	if after := snapshotModTimes(t, sink); !equalModTimes(before, after) {
		t.Errorf("second pass rewrote the sink:\nbefore %v\nafter  %v", before, after)
	}
	if got, err := os.ReadFile(filepath.Join(sink, ".gc-skill-ownership.json")); err != nil || !bytes.Equal(got, manifestBefore) {
		t.Errorf("second pass changed the manifest (err %v)", err)
	}

	// A skill removed from the pack is pruned; the other stays.
	if err := os.RemoveAll(filepath.Join(cache, "review")); err != nil {
		t.Fatal(err)
	}
	run()
	if _, err := os.Lstat(filepath.Join(sink, "review")); !os.IsNotExist(err) {
		t.Errorf("skill removed from the pack is still in the sink: %v", err)
	}
	if _, err := os.Stat(filepath.Join(sink, "plan", "SKILL.md")); err != nil {
		t.Errorf("remaining skill lost: %v", err)
	}
	if _, err := os.Stat(filepath.Join(mine, "SKILL.md")); err != nil {
		t.Errorf("hand-placed skill pruned: %v", err)
	}
}

func snapshotModTimes(t *testing.T, root string) map[string]time.Time {
	t.Helper()
	out := make(map[string]time.Time)
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		out[path] = info.ModTime()
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func equalModTimes(a, b map[string]time.Time) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if w, ok := b[k]; !ok || !v.Equal(w) {
			return false
		}
	}
	return true
}

// manifestCopies reads the copies recorded in the sink's ownership manifest.
func manifestCopies(t *testing.T, sink string) map[string]json.RawMessage {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(sink, ".gc-skill-ownership.json"))
	if err != nil {
		t.Fatal(err)
	}
	var m struct {
		Copies map[string]json.RawMessage `json:"copies"`
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	return m.Copies
}

// TestSharesCityVolumeCapability pins when the k8s runtime claims to share
// the city volume, and what stage 1 does with it. The claim rests on the
// declared mounts alone; every row that does not show a mount at /workspace
// for a scope root inside the city is false.
func TestSharesCityVolumeCapability(t *testing.T) {
	clearGCEnv(t)
	cityPath := t.TempDir()
	rigInside := filepath.Join(cityPath, "rigs", "app")
	rigOutside := filepath.Join(t.TempDir(), "app")
	rigs := []config.Rig{{Name: "inside", Path: rigInside}, {Name: "outside", Path: rigOutside}}
	mount := []config.K8sVolumeMount{{Claim: "city-claim", MountPath: "/workspace"}}
	cityAgent := config.Agent{Name: "x", Scope: "city"}
	insideAgent := config.Agent{Name: "x", Dir: "inside"}
	outsideAgent := config.Agent{Name: "x", Dir: "outside"}

	cases := []struct {
		name     string
		provider string
		mounts   []config.K8sVolumeMount
		env      map[string]string
		agent    config.Agent
		want     materialize.Delivery
		wantOK   bool
	}{
		{name: "k8s, city volume, city agent", provider: "k8s", mounts: mount, agent: cityAgent, want: materialize.DeliverCopy, wantOK: true},
		{name: "k8s, city volume, rig inside the city", provider: "k8s", mounts: mount, agent: insideAgent, want: materialize.DeliverCopy, wantOK: true},
		{name: "k8s, no mount", provider: "k8s", agent: cityAgent},
		{name: "k8s, mount at /workspace/data", provider: "k8s", mounts: []config.K8sVolumeMount{{Claim: "c", MountPath: "/workspace/data"}}, agent: cityAgent},
		{name: "k8s, prebaked without a mount", provider: "k8s", env: map[string]string{"GC_K8S_PREBAKED": "true"}, agent: cityAgent},
		{name: "k8s, config has /workspace, env list lacks it", provider: "k8s", mounts: mount, env: map[string]string{"GC_K8S_VOLUME_MOUNTS": `[{"claim":"c","mount_path":"/data"}]`}, agent: cityAgent},
		{name: "k8s, env list is empty", provider: "k8s", mounts: mount, env: map[string]string{"GC_K8S_VOLUME_MOUNTS": `[]`}, agent: cityAgent},
		{name: "k8s, env list supplies the mount", provider: "k8s", env: map[string]string{"GC_K8S_VOLUME_MOUNTS": `[{"claim":"c","mount_path":"/workspace"}]`}, agent: cityAgent, want: materialize.DeliverCopy, wantOK: true},
		{name: "k8s, rig outside the city", provider: "k8s", mounts: mount, agent: outsideAgent},
		{name: "k8s, acp agent", provider: "k8s", mounts: mount, agent: config.Agent{Name: "x", Scope: "city", Session: "acp"}},
		{name: "hybrid with the mount", provider: "hybrid", mounts: mount, agent: cityAgent},
		{name: "acp with the mount", provider: "acp", mounts: mount, agent: cityAgent},
		{name: "ssh with the mount", provider: "ssh:host", mounts: mount, agent: cityAgent},
		{name: "exec with the mount", provider: "exec:./x", mounts: mount, agent: cityAgent},
		{name: "tmux with the mount stays on links", provider: "tmux", mounts: mount, agent: cityAgent, want: materialize.DeliverLink, wantOK: true},
	}
	for _, c := range cases {
		c := c
		t.Run(c.name, func(t *testing.T) {
			clearGCEnv(t)
			t.Setenv("GC_SESSION", "")
			for k, v := range c.env {
				t.Setenv(k, v)
			}
			cfg := &config.City{
				Session: config.SessionConfig{Provider: c.provider, K8s: config.K8sConfig{VolumeMounts: c.mounts}},
				Rigs:    rigs,
			}
			rt := cityMaterializationRuntime(cfg, cityPath)
			agent := c.agent
			delivery, ok := stage1SkillDelivery(rt, &agent, cityPath, rigs)
			if ok != c.wantOK || (ok && delivery != c.want) {
				t.Errorf("stage1SkillDelivery = (%v, %v), want (%v, %v); host = %+v", delivery, ok, c.want, c.wantOK, rt.host)
			}
			if rt.host.SharesCityVolume && c.provider != "k8s" {
				t.Errorf("runtime %q claims SharesCityVolume", c.provider)
			}
		})
	}

	t.Run("a runtime with both capabilities stays on links", func(t *testing.T) {
		rt := materializationRuntime{name: "both", host: runtime.HostCapabilities{SharesHostFilesystem: true, SharesCityVolume: true}}
		agent := cityAgent
		if delivery, ok := stage1SkillDelivery(rt, &agent, cityPath, rigs); !ok || delivery != materialize.DeliverLink {
			t.Errorf("stage1SkillDelivery = (%v, %v), want (link, true)", delivery, ok)
		}
	})
	t.Run("nil agent", func(t *testing.T) {
		if _, ok := stage1SkillDelivery(materializationRuntime{host: runtime.HostCapabilities{SharesCityVolume: true}}, nil, cityPath, rigs); ok {
			t.Error("a nil agent gets a delivery")
		}
	})
}

// TestAssignedSkillsSectionWithCityVolume pins when the startup prompt
// announces skills on a city volume: only when a copy lands in the scope root
// the agent starts in.
func TestAssignedSkillsSectionWithCityVolume(t *testing.T) {
	cases := []struct {
		name     string
		provider string
		mounts   bool
		session  string
		workDir  string // relative to the city; "" is the scope root
		want     bool
	}{
		{name: "k8s, city volume, scope-root work dir", provider: "k8s", mounts: true, want: true},
		{name: "k8s, city volume, work dir below the scope root", provider: "k8s", mounts: true, workDir: "worktrees/x", want: false},
		{name: "k8s, no city volume", provider: "k8s", want: false},
		{name: "k8s, city volume, acp agent", provider: "k8s", mounts: true, session: "acp", want: false},
		{name: "tmux", provider: "tmux", want: true},
		{name: "subprocess", provider: "subprocess", want: true},
		{name: "herdr", provider: "herdr", want: true},
	}
	for _, c := range cases {
		c := c
		t.Run(c.name, func(t *testing.T) {
			clearGCEnv(t)
			t.Setenv("GC_SESSION", "")
			cityPath := t.TempDir()
			writeTemplateResolveCityConfig(t, cityPath, "file")
			writeSkillSource(t, filepath.Join(cityPath, "skills", "plan"))
			sharedCat, err := materialize.LoadCityCatalog(filepath.Join(cityPath, "skills"))
			if err != nil {
				t.Fatal(err)
			}
			cfg := &config.City{
				Workspace: config.Workspace{Name: "city", Provider: "claude"},
				Providers: map[string]config.ProviderSpec{"claude": {Command: "echo", PromptMode: "none"}},
				Session:   config.SessionConfig{Provider: c.provider},
				Agents:    []config.Agent{{Name: "mayor", Scope: "city", Provider: "claude", Session: c.session}},
			}
			if c.mounts {
				cfg.Session.K8s.VolumeMounts = []config.K8sVolumeMount{{Claim: "city-claim", MountPath: "/workspace"}}
			}
			a := &cfg.Agents[0]
			if c.workDir != "" {
				a.WorkDir = filepath.Join(cityPath, c.workDir)
			}
			params := baseAgentBuildParams("city", cityPath, cfg, runtime.NewFake(), time.Unix(0, 0), nil, io.Discard)
			params.lookPath = func(string) (string, error) { return "/bin/echo", nil }
			params.fs = fsys.OSFS{}
			params.skillCatalog = &sharedCat

			tp, err := resolveTemplate(params, a, a.QualifiedName(), nil)
			if err != nil {
				t.Fatalf("resolveTemplate: %v", err)
			}
			if got := strings.Contains(tp.Prompt, "Skills available to this session"); got != c.want {
				t.Errorf("prompt announces skills = %v, want %v:\n%s", got, c.want, tp.Prompt)
			}
		})
	}

	// Stage 2 stays closed for k8s even with the capability: it needs a
	// runtime that runs PreStart on the host.
	clearGCEnv(t)
	t.Setenv("GC_SESSION", "")
	cfg := cityVolumeConfig("")
	rt := cityMaterializationRuntime(cfg, t.TempDir())
	if !rt.host.SharesCityVolume {
		t.Fatalf("fixture does not share the city volume: %+v", rt.host)
	}
	if isStage2EligibleSession(rt, &config.Agent{Name: "x", Scope: "city"}) {
		t.Error("a runtime that only shares the city volume is stage-2 eligible")
	}
}

// TestStage1MCPNotAdmittedByCityVolume pins that the capability does not open
// MCP delivery: an MCP target names files the pod does not read.
func TestStage1MCPNotAdmittedByCityVolume(t *testing.T) {
	clearGCEnv(t)
	t.Setenv("GC_SESSION", "k8s")
	cityPath := t.TempDir()
	writeMCPSource(t, filepath.Join(cityPath, "mcp", "notes.toml"), "\nname = \"notes\"\ncommand = \"uvx\"\n")
	cfg := &config.City{
		PackMCPDir: filepath.Join(cityPath, "mcp"),
		Session: config.SessionConfig{K8s: config.K8sConfig{
			VolumeMounts: []config.K8sVolumeMount{{Claim: "city-claim", MountPath: "/workspace"}},
		}},
		Providers: builtinProviderAliasesForTest("gemini"),
		Agents:    []config.Agent{{Name: "mayor", Scope: "city", Provider: "gemini"}},
	}
	if rt := cityMaterializationRuntime(cfg, cityPath); !rt.host.SharesCityVolume {
		t.Fatalf("fixture does not share the city volume: %+v", rt.host)
	}
	targets, err := collectStage1MCPTargets(cityPath, cfg, stubLookPath, io.Discard, false)
	if err != nil {
		t.Fatalf("collectStage1MCPTargets: %v", err)
	}
	if len(targets.targets) != 0 {
		t.Errorf("stage-1 MCP targets = %d on a city volume, want none", len(targets.targets))
	}
	_, gateErr := resolveConfiguredAgentMCPProjectionWith(cityPath, cfg, &cfg.Agents[0], stubLookPath, false)
	if gateErr == nil || !strings.Contains(gateErr.Error(), "effective MCP cannot be delivered") {
		t.Errorf("configured-agent MCP gate error = %v, want the delivery refusal", gateErr)
	}
}

// TestPlanStage1SkillMaterializationCopyWording pins the dry-run wording for
// copy delivery, and that it writes nothing.
func TestPlanStage1SkillMaterializationCopyWording(t *testing.T) {
	clearGCEnv(t)
	t.Setenv("GC_SESSION", "")
	cityPath := t.TempDir()
	cache := filepath.Join(t.TempDir(), "skills")
	writeSkillSource(t, filepath.Join(cache, "plan"))
	writeSkillSource(t, filepath.Join(cache, "review"))
	cfg := cityVolumeConfig(cache)
	sink := filepath.Join(cityPath, ".claude", "skills")

	lines := planStage1SkillMaterialization(cityPath, cfg, io.Discard)
	if got, want := strings.Join(lines, "\n"), "copy 2 skills in "+sink; got != want {
		t.Fatalf("plan = %q, want %q", got, want)
	}
	if _, err := os.Stat(sink); !os.IsNotExist(err) {
		t.Fatalf("plan created the sink, stat err = %v", err)
	}

	if err := runStage1SkillMaterialization(cityPath, cfg, io.Discard); err != nil {
		t.Fatal(err)
	}
	if lines := planStage1SkillMaterialization(cityPath, cfg, io.Discard); len(lines) != 0 {
		t.Fatalf("plan after the real pass = %q, want nothing to do", lines)
	}

	if err := os.RemoveAll(filepath.Join(cache, "review")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cache, "plan", "SKILL.md"), []byte("---\nname: plan\ndescription: changed\n---\nnew\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	lines = planStage1SkillMaterialization(cityPath, cfg, io.Discard)
	if got, want := strings.Join(lines, "\n"), "refresh 1 skill copy, remove 1 stale skill entry in "+sink; got != want {
		t.Fatalf("plan = %q, want %q", got, want)
	}
	if _, err := os.Stat(filepath.Join(sink, "review", "SKILL.md")); err != nil {
		t.Errorf("plan removed a skill: %v", err)
	}
}
