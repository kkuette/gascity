package main

import (
	"bytes"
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

// runtimeSelectionCase is one (configured provider, GC_SESSION) pair. The
// controller builds its session provider from the effective name (GC_SESSION
// first), so every materialization gate has to read the same name.
type runtimeSelectionCase struct {
	name       string
	provider   string // [session] provider
	gcSession  string // GC_SESSION
	wantDeliv  bool   // the city's agents read the controller's host filesystem
	wantRedOnV bool   // the row fails on the base (gates read the configured name only)
}

func runtimeSelectionCases() []runtimeSelectionCase {
	return []runtimeSelectionCase{
		{name: "empty provider, GC_SESSION=k8s", provider: "", gcSession: "k8s", wantDeliv: false, wantRedOnV: true},
		{name: "empty provider, GC_SESSION unset", provider: "", gcSession: "", wantDeliv: true},
		{name: "k8s provider, GC_SESSION unset", provider: "k8s", gcSession: "", wantDeliv: false},
		{name: "tmux provider, GC_SESSION=k8s", provider: "tmux", gcSession: "k8s", wantDeliv: false, wantRedOnV: true},
		{name: "k8s provider, GC_SESSION=tmux", provider: "k8s", gcSession: "tmux", wantDeliv: true, wantRedOnV: true},
	}
}

// TestStage1SkillsHonorGCSessionOverride pins that stage 1 asks the runtime
// the controller actually runs (GC_SESSION first), not only [session]
// provider: a city with an empty provider and GC_SESSION=k8s must not get
// links into the controller's pack cache, which a pod cannot follow.
func TestStage1SkillsHonorGCSessionOverride(t *testing.T) {
	for _, c := range runtimeSelectionCases() {
		c := c
		t.Run(c.name, func(t *testing.T) {
			clearGCEnv(t)
			t.Setenv("GC_SESSION", c.gcSession)
			cityPath := t.TempDir()
			writeSkillSource(t, filepath.Join(cityPath, "skills", "plan"))
			cfg := &config.City{
				PackSkillsDir: filepath.Join(cityPath, "skills"),
				Session:       config.SessionConfig{Provider: c.provider},
				Agents:        []config.Agent{{Name: "x", Scope: "city", Provider: "claude"}},
			}

			reqs := stage1SkillRequests(cityPath, cfg, io.Discard)
			if got := len(reqs) > 0; got != c.wantDeliv {
				t.Errorf("stage1SkillRequests returned %d request(s), want a request = %v", len(reqs), c.wantDeliv)
			}

			var stderr bytes.Buffer
			if err := runStage1SkillMaterialization(cityPath, cfg, &stderr); err != nil {
				t.Fatalf("runStage1SkillMaterialization: %v", err)
			}
			_, err := os.Lstat(filepath.Join(cityPath, ".claude", "skills", "plan"))
			if got := err == nil; got != c.wantDeliv {
				t.Errorf("sink entry exists = %v, want %v (stderr: %s)", got, c.wantDeliv, stderr.String())
			}
		})
	}
}

// TestAssignedSkillsSectionHonorsGCSessionOverride pins that the startup
// prompt only announces skills when a delivery path reaches the session. The
// params come from baseAgentBuildParams, the production constructor: a
// hand-built literal would never read GC_SESSION.
func TestAssignedSkillsSectionHonorsGCSessionOverride(t *testing.T) {
	for _, c := range runtimeSelectionCases() {
		c := c
		t.Run(c.name, func(t *testing.T) {
			clearGCEnv(t)
			t.Setenv("GC_SESSION", c.gcSession)
			cityPath := t.TempDir()
			writeTemplateResolveCityConfig(t, cityPath, "file")
			writeSkillSource(t, filepath.Join(cityPath, "skills", "plan"))
			sharedCat, err := materialize.LoadCityCatalog(filepath.Join(cityPath, "skills"))
			if err != nil {
				t.Fatal(err)
			}
			cfg := &config.City{
				Workspace: config.Workspace{Name: "city", Provider: "claude"},
				Providers: map[string]config.ProviderSpec{
					"claude": {Command: "echo", PromptMode: "none"},
				},
				Session: config.SessionConfig{Provider: c.provider},
				Agents:  []config.Agent{{Name: "mayor", Scope: "city", Provider: "claude"}},
			}
			params := baseAgentBuildParams("city", cityPath, cfg, runtime.NewFake(), time.Unix(0, 0), nil, io.Discard)
			params.lookPath = func(string) (string, error) { return "/bin/echo", nil }
			params.fs = fsys.OSFS{}
			params.skillCatalog = &sharedCat

			a := &cfg.Agents[0]
			tp, err := resolveTemplate(params, a, a.QualifiedName(), nil)
			if err != nil {
				t.Fatalf("resolveTemplate: %v", err)
			}
			got := strings.Contains(tp.Prompt, "Skills available to this session")
			if got != c.wantDeliv {
				t.Errorf("prompt announces skills = %v, want %v:\n%s", got, c.wantDeliv, tp.Prompt)
			}
		})
	}
}

// TestStage1MCPHonorsGCSessionOverride pins that MCP stage 1 reads the same
// effective runtime: with an empty provider and GC_SESSION=k8s a declared MCP
// server gets no stage-1 file and the configured-agent gate refuses it, as it
// does for an explicit provider = "k8s".
func TestStage1MCPHonorsGCSessionOverride(t *testing.T) {
	for _, c := range runtimeSelectionCases() {
		c := c
		t.Run(c.name, func(t *testing.T) {
			clearGCEnv(t)
			t.Setenv("GC_SESSION", c.gcSession)
			cityPath := t.TempDir()
			writeMCPSource(t, filepath.Join(cityPath, "mcp", "notes.toml"), "\nname = \"notes\"\ncommand = \"uvx\"\n")
			cfg := &config.City{
				PackMCPDir: filepath.Join(cityPath, "mcp"),
				Session:    config.SessionConfig{Provider: c.provider},
				Providers:  builtinProviderAliasesForTest("gemini"),
				Agents:     []config.Agent{{Name: "mayor", Scope: "city", Provider: "gemini"}},
			}

			targets, err := collectStage1MCPTargets(cityPath, cfg, stubLookPath, io.Discard, false)
			if err != nil {
				t.Fatalf("collectStage1MCPTargets: %v", err)
			}
			if got := len(targets.targets) > 0; got != c.wantDeliv {
				t.Errorf("stage-1 MCP targets = %d, want a target = %v", len(targets.targets), c.wantDeliv)
			}

			_, gateErr := resolveConfiguredAgentMCPProjectionWith(cityPath, cfg, &cfg.Agents[0], stubLookPath, false)
			refused := gateErr != nil && strings.Contains(gateErr.Error(), "effective MCP cannot be delivered")
			if refused == c.wantDeliv {
				t.Errorf("configured-agent MCP gate refused = %v (err = %v), want refused = %v", refused, gateErr, !c.wantDeliv)
			}
		})
	}
}

// TestSessionRuntimeNameSameForConstructionAndGates pins that provider
// construction and the materialization gates resolve one runtime name, over
// every way of setting it.
func TestSessionRuntimeNameSameForConstructionAndGates(t *testing.T) {
	cases := []struct {
		name      string
		provider  string
		gcSession string
		want      string
	}{
		{"both empty", "", "", sessionProviderRuntimeDefault},
		{"provider only", "k8s", "", "k8s"},
		{"env only", "", "k8s", "k8s"},
		{"env wins over provider", "tmux", "k8s", "k8s"},
		{"provider differs, env tmux", "k8s", "tmux", "tmux"},
		{"padded provider is kept as written", " k8s ", "", " k8s "},
		{"unknown name is kept as written", "nonesuch", "", "nonesuch"},
	}
	for _, c := range cases {
		c := c
		t.Run(c.name, func(t *testing.T) {
			clearGCEnv(t)
			t.Setenv("GC_SESSION", c.gcSession)
			cityPath := t.TempDir()
			cfg := &config.City{Session: config.SessionConfig{Provider: c.provider}}

			if got := resolveSessionRuntimeName(c.gcSession, c.provider); got != c.want {
				t.Errorf("resolveSessionRuntimeName(%q, %q) = %q, want %q", c.gcSession, c.provider, got, c.want)
			}
			construction := sessionProviderContextForCity(cfg, cityPath, os.Getenv("GC_SESSION")).providerName
			effective := effectiveProviderName(cfg.Session.Provider)
			gate := cityMaterializationRuntime(cfg, cityPath).name
			if construction != c.want || effective != c.want || gate != c.want {
				t.Errorf("construction = %q, effective = %q, gates = %q; all want %q", construction, effective, gate, c.want)
			}
		})
	}

	// A padded or unknown name reaches the registry as written, so the gates
	// report the tmux fallback that construction runs it on.
	fallback := materializationRuntimeFor(nil, "city", "/city", "").host
	for _, name := range []string{" k8s ", "nonesuch"} {
		if got := materializationRuntimeFor(nil, "city", "/city", name).host; got != fallback {
			t.Errorf("materializationRuntimeFor(%q).host = %+v, want the fallback %+v", name, got, fallback)
		}
	}
}
