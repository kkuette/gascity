package main

import (
	"io"
	"maps"
	"path/filepath"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/clock"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/fsys"
)

// churnRuntimeLossMeta is the row of a session whose runtime vanished 90
// seconds after its wake: past the stability window and short of the
// productivity threshold, so the death classifies as churn by lifetime alone,
// whatever took the runtime away.
func churnRuntimeLossMeta(now time.Time, extra map[string]string) map[string]string {
	meta := map[string]string{
		"session_name": "worker", "template": "worker", "provider": "claude", "work_dir": "/work",
		"session_key": "k-1", "started_config_hash": "h-1",
		"last_woke_at": now.Add(-90 * time.Second).Format(time.RFC3339),
	}
	maps.Copy(meta, extra)
	return meta
}

var namedAlwaysMeta = map[string]string{
	namedSessionMetadataKey: "true", namedSessionIdentityMetadata: "worker", namedSessionModeMetadata: "always",
}

// Kills a churn death that resets the conversation of a session whose runtime
// was lost from outside (a deleted pod), in legacy's recordChurn and v2's death
// accrual alike: a named always session keeps its session_key and takes no
// pending reset while the churn cycles are below the quarantine bound, and the
// cycle that quarantines it resets it, so the quarantine and the escape from a
// conversation that keeps dying are as before. Another named session and an
// automatic one reset on their first cycle.
func TestChurnOfALostRuntimeKeepsANamedAlwaysConversation(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		name  string
		extra map[string]string
		reset bool
		quar  bool
	}{
		{"named always, first cycle", mergeMeta(namedAlwaysMeta, "churn_count", "0"), false, false},
		{"named always, last cycle before the bound", mergeMeta(namedAlwaysMeta, "churn_count", "1"), false, false},
		{"named always, the cycle that quarantines", mergeMeta(namedAlwaysMeta, "churn_count", "2"), true, true},
		{"named on demand", mergeMeta(namedAlwaysMeta, "churn_count", "0", namedSessionModeMetadata, "on_demand"), true, false},
		{"automatic", map[string]string{"churn_count": "0"}, true, false},
	} {
		meta := churnRuntimeLossMeta(now, c.extra)

		store := newTestStore()
		session := makeBead("b1", maps.Clone(meta))
		store.persistRow(session)
		recordChurn(seedSessionInfo(session), sessionFrontDoor(store), &clock.Fake{Time: now}, "worker")
		syncBeadFromStore(&session, store)
		checkChurnRow(t, "legacy, "+c.name, session.Metadata, c.reset, c.quar)

		row := sessionRow("gc-1", append([]string{"state", "awake", "session_name", "s-gc-1"}, flatten(meta)...)...)
		patch, class, accrued, _ := deadRuntimePatch(&rowFacts{w: &World{Now: now}, row: censusRowOf(t, row), entry: &selectionEntry{Liveness: livenessGone, Desired: desireSleep}}, true)
		if !accrued {
			t.Fatalf("v2, %s: no accrual", c.name)
		}
		maps.Copy(patch, class.Fold())
		checkChurnRow(t, "v2, "+c.name, patch.Apply(maps.Clone(row.Metadata)), c.reset, c.quar)
	}
}

// mergeMeta is base with the key/value pairs kv laid over it.
func mergeMeta(base map[string]string, kv ...string) map[string]string {
	out := maps.Clone(base)
	for i := 0; i+1 < len(kv); i += 2 {
		out[kv[i]] = kv[i+1]
	}
	return out
}

// checkChurnRow requires meta, a row after a churn death, to hold the
// conversation (key k-1, no pending reset) or to have reset it, and to be
// quarantined or not; the churn count always advances and a kept conversation
// keeps its committed config hash (a reset one may lose it to the runtime-lost
// heal, as before).
func checkChurnRow(t *testing.T, name string, meta map[string]string, reset, quarantined bool) {
	t.Helper()
	if gotReset := meta["session_key"] == ""; gotReset != reset || (meta["continuation_reset_pending"] == "true") != reset {
		t.Errorf("%s: session_key %q continuation_reset_pending %q; want reset %v", name, meta["session_key"], meta["continuation_reset_pending"], reset)
	}
	if !reset && meta["session_key"] != "k-1" {
		t.Errorf("%s: session_key %q, want k-1 kept", name, meta["session_key"])
	}
	if (meta["quarantined_until"] != "") != quarantined {
		t.Errorf("%s: quarantined_until %q, want quarantined %v", name, meta["quarantined_until"], quarantined)
	}
	if !reset && meta["started_config_hash"] != "h-1" {
		t.Errorf("%s: started_config_hash %q, want h-1 kept with the conversation", name, meta["started_config_hash"])
	}
	if meta["churn_count"] == "0" || meta["churn_count"] == "" {
		t.Errorf("%s: churn_count %q, want it advanced", name, meta["churn_count"])
	}
}

// Kills a probe that reads a different directory from the one the pod writes:
// an agent's [[patches.agent]] env (CLAUDE_CONFIG_DIR under the city volume)
// is part of the operator's env the resolved template carries, so the resume
// probe searches exactly <dir>/projects, the root the pod's transcript lands
// in (internal/runtime/k8s podClaudeConfigDir reads the same OperatorEnv).
func TestLaunchTranscriptRootsFollowAnAgentPatchEnv(t *testing.T) {
	cityPath := t.TempDir()
	writeTemplateResolveCityConfig(t, cityPath, "file")
	home := filepath.Join(cityPath, ".home", "worker")
	cfg := &config.City{Agents: []config.Agent{{Name: "worker"}}}
	patched := map[string]string{"HOME": home, "CLAUDE_CONFIG_DIR": filepath.Join(home, ".claude")}
	if err := config.ApplyPatches(cfg, config.Patches{Agents: []config.AgentPatch{{Name: "worker", Env: patched}}}); err != nil {
		t.Fatalf("ApplyPatches: %v", err)
	}
	params := &agentBuildParams{
		cityName:   "city",
		cityPath:   cityPath,
		workspace:  &config.Workspace{Provider: "test"},
		providers:  map[string]config.ProviderSpec{"test": {Command: "echo", PromptMode: "none"}},
		lookPath:   func(string) (string, error) { return "/bin/echo", nil },
		fs:         fsys.OSFS{},
		beaconTime: time.Unix(0, 0),
		beadNames:  make(map[string]string),
		stderr:     io.Discard,
	}
	t.Setenv("CLAUDE_CONFIG_DIR", "/ambient/dir")
	agent := &cfg.Agents[0]
	tp, err := resolveTemplate(params, agent, agent.QualifiedName(), nil)
	if err != nil {
		t.Fatalf("resolveTemplate: %v", err)
	}
	if got := tp.OperatorEnv["CLAUDE_CONFIG_DIR"]; got != patched["CLAUDE_CONFIG_DIR"] {
		t.Fatalf("OperatorEnv CLAUDE_CONFIG_DIR = %q, want the patch's %q", got, patched["CLAUDE_CONFIG_DIR"])
	}
	want := []string{filepath.Join(patched["CLAUDE_CONFIG_DIR"], "projects")}
	if got := launchTranscriptRoots(cfg, tp); len(got) != 1 || got[0] != want[0] {
		t.Fatalf("probe roots %v, want %v", got, want)
	}
}

// The tick that finds a named always session's runtime gone 90 seconds after
// its wake keeps its conversation (session_key, no pending reset) with the
// churn accounted, and the start on the next tick resumes it: the transcript
// reads present to the resume probe, so the same key is handed to the start,
// not replaced.
func TestReconcileSessionBeads_LostRuntimeResumesANamedAlwaysConversation(t *testing.T) {
	lostRuntimeNamedAlways(t, true)
}

// The same death with no transcript the resume probe can read starts fresh, as before: the stale-key clear at the start replaces the key
// the churn tick kept, and the churn is accounted all the same.
func TestReconcileSessionBeads_LostRuntimeWithoutTranscriptStartsFresh(t *testing.T) {
	lostRuntimeNamedAlways(t, false)
}

// lostRuntimeNamedAlways drives a named always claude row whose runtime vanished
// 90 seconds after its wake through the death tick and the ticks that follow,
// its k-1 transcript readable by the resume probe or not.
func lostRuntimeNamedAlways(t *testing.T, readable bool) {
	t.Helper()
	// The probe is the seam: what it reads is TestLaunchTranscriptRootsFollowAnAgentPatchEnv's.
	prevProbe := staleResumeKeyProbe
	staleResumeKeyProbe = func([]string, string, string, string) (present, probeable bool) { return readable, true }
	t.Cleanup(func() { staleResumeKeyProbe = prevProbe })
	env := newReconcilerTestEnv(t)
	workDir := t.TempDir()
	env.cfg = &config.City{
		Workspace:     config.Workspace{Name: "test-city"},
		Agents:        []config.Agent{{Name: "worker", StartCommand: "true", WorkDir: workDir}},
		NamedSessions: []config.NamedSession{{Template: "worker", Mode: "always"}},
	}
	sessionName := config.NamedSessionRuntimeName(env.cfg.Workspace.Name, env.cfg.Workspace, "worker")
	env.desiredState[sessionName] = TemplateParams{
		Command: "true", SessionName: sessionName, TemplateName: "worker", WorkDir: workDir,
		ConfiguredNamedIdentity: "worker", ConfiguredNamedMode: "always",
	}
	session := env.createSessionBead(sessionName, "worker")
	env.setSessionMetadata(&session, map[string]string{
		namedSessionMetadataKey: "true", namedSessionIdentityMetadata: "worker", namedSessionModeMetadata: "always",
		"state": "active", "provider": "claude", "work_dir": workDir, "session_key": "k-1", "started_config_hash": "h-1",
		"last_woke_at": env.clk.Now().Add(-90 * time.Second).UTC().Format(time.RFC3339),
	})

	env.reconcile([]beads.Bead{session})
	reloaded, err := env.store.Get(session.ID)
	if err != nil {
		t.Fatalf("Get(%s): %v", session.ID, err)
	}
	if reloaded.Metadata["churn_count"] != "1" || reloaded.Metadata["session_key"] != "k-1" || reloaded.Metadata["continuation_reset_pending"] != "" {
		t.Fatalf("after the death: churn_count %q session_key %q continuation_reset_pending %q; want 1, k-1 kept, no pending reset",
			reloaded.Metadata["churn_count"], reloaded.Metadata["session_key"], reloaded.Metadata["continuation_reset_pending"])
	}

	// The committed hash is rebaselined to the current config on a tick of its
	// own, so the start may take a tick or two more.
	final := reloaded
	for tick := 0; tick < 3 && !env.sp.IsRunning(sessionName); tick++ {
		env.clk.Time = env.clk.Time.Add(30 * time.Second)
		env.reconcile([]beads.Bead{final})
		final, _ = env.store.Get(session.ID)
	}
	if !env.sp.IsRunning(sessionName) {
		t.Fatalf("not restarted: state %q, stderr %s", final.Metadata["state"], env.stderr.String())
	}
	if kept := final.Metadata["session_key"] == "k-1"; kept != readable {
		t.Fatalf("restarted with session_key %q (churn_count %q); want k-1 kept: %v", final.Metadata["session_key"], final.Metadata["churn_count"], readable)
	}
	if final.Metadata["churn_count"] != "1" {
		t.Fatalf("churn_count %q after the restart, want 1: the churn stays accounted", final.Metadata["churn_count"])
	}
}
