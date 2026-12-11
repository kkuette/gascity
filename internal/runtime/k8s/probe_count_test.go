package k8s

import (
	"fmt"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	execerr "k8s.io/client-go/util/exec"

	"github.com/gastownhall/gascity/internal/runtime"
)

// This file counts the pod execs one question costs on the production provider
// (seamBackedProvider over a *Provider), the path the controller and the API
// use. A count is not a duration: these tests say that a call has disappeared,
// nothing more.

// probeActivity is the fake pod's raw tmux window activity, in Unix seconds.
const probeActivity = 1709300000

// newSeamBackedForTest builds the production provider (the seams served as a
// runtime.Provider, plus the raw overrides) around ops, through the same
// constructor NewSeamBackedWithConfig uses. Count tests go through it rather
// than through the bare *Provider, because the amplification lives in the seam
// adapter.
func newSeamBackedForTest(ops *fakeK8sOps) *seamBackedProvider {
	return newSeamBacked(newProviderWithOps(ops))
}

// addProbePod adds a Running pod for session name whose agent container is
// running, the shape the informer and the apiserver report for a live session.
func addProbePod(fake *fakeK8sOps, name string) {
	addRunningPod(fake, name, name)
	fake.pods[name].Status.ContainerStatuses = []corev1.ContainerStatus{{
		Name:  "agent",
		State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
	}}
}

// tmuxDeadErr is what a pod exec reports when tmux ran and found no session.
func tmuxDeadErr() error {
	return execerr.CodeExitError{Err: fmt.Errorf("command terminated with exit code 1"), Code: 1}
}

// newProbeFake returns a fake whose sessions answer every question a running
// session answers: tmux alive, one attached client, pane text, a window
// activity clock, and a found process. alive[name] = false makes has-session
// report no session for that pod.
func newProbeFake(names ...string) (*fakeK8sOps, map[string]bool) {
	fake := newFakeK8sOps()
	alive := make(map[string]bool, len(names))
	for _, n := range names {
		addProbePod(fake, n)
		alive[n] = true
	}
	fake.execFunc = func(pod string, cmd []string) (string, error) {
		if len(cmd) == 0 {
			return "", nil
		}
		switch {
		case cmd[0] == "tmux" && len(cmd) > 1 && cmd[1] == "has-session":
			if alive[pod] {
				return "", nil
			}
			return "", tmuxDeadErr()
		case cmd[0] == "tmux" && len(cmd) > 1 && cmd[1] == "display-message":
			return "1\n", nil
		case cmd[0] == "tmux" && len(cmd) > 1 && cmd[1] == "list-windows":
			return fmt.Sprintf("%d\n", probeActivity), nil
		case cmd[0] == "tmux" && len(cmd) > 1 && cmd[1] == "capture-pane":
			return "pane text\n", nil
		case cmd[0] == "tmux" && len(cmd) > 1 && cmd[1] == "show-environment":
			return "GC_PROBE=value\n", nil
		case cmd[0] == "pgrep":
			return "1234\n", nil
		}
		return "", nil
	}
	return fake, alive
}

// execSummary lists the exec commands recorded so far, for failure messages.
func execSummary(fake *fakeK8sOps) string {
	fake.mu.Lock()
	defer fake.mu.Unlock()
	var parts []string
	for _, c := range fake.calls {
		if c.method == "execInPod" {
			parts = append(parts, strings.Join(c.cmd, " "))
		}
	}
	return strings.Join(parts, " | ")
}

// requireExecBound reports a count above max with the commands that made it.
func requireExecBound(t *testing.T, fake *fakeK8sOps, what string, max int) {
	t.Helper()
	if got := fake.execCount(); got > max {
		t.Errorf("%s: want ≤%d exec, got %d (%s)", what, max, got, execSummary(fake))
	}
}

func TestSeamBackedIsRunningExecCount(t *testing.T) {
	fake, _ := newProbeFake("sess-1")
	sp := newSeamBackedForTest(fake)
	if !sp.IsRunning("sess-1") {
		t.Fatal("IsRunning = false for a running session")
	}
	requireExecBound(t, fake, "IsRunning", 1)
}

func TestSeamBackedIsAttachedExecCount(t *testing.T) {
	fake, _ := newProbeFake("sess-1")
	sp := newSeamBackedForTest(fake)
	if !sp.IsAttached("sess-1") {
		t.Fatal("IsAttached = false with #{session_attached}=1")
	}
	requireExecBound(t, fake, "IsAttached", 1)
}

func TestSeamBackedGetLastActivityExecCount(t *testing.T) {
	fake, _ := newProbeFake("sess-1")
	sp := newSeamBackedForTest(fake)
	got, err := sp.GetLastActivity("sess-1")
	if err != nil {
		t.Fatalf("GetLastActivity: %v", err)
	}
	if want := time.Unix(probeActivity, 0); !got.Equal(want) {
		t.Errorf("GetLastActivity = %v, want %v", got, want)
	}
	requireExecBound(t, fake, "GetLastActivity", 1)
}

func TestSeamBackedProcessAliveExecCount(t *testing.T) {
	t.Run("no names", func(t *testing.T) {
		fake, _ := newProbeFake("sess-1")
		sp := newSeamBackedForTest(fake)
		if !sp.ProcessAlive("sess-1", nil) {
			t.Fatal("ProcessAlive(nil) = false for a running session")
		}
		requireExecBound(t, fake, "ProcessAlive(nil)", 1)
	})
	t.Run("names", func(t *testing.T) {
		fake, _ := newProbeFake("sess-1")
		sp := newSeamBackedForTest(fake)
		names := []string{"worker"}
		if !sp.ProcessAlive("sess-1", names) {
			t.Fatal("ProcessAlive(worker) = false with pgrep finding it")
		}
		// One has-session for the tmux gate (D-3) plus one pgrep per name.
		requireExecBound(t, fake, "ProcessAlive(names)", 1+len(names))
	})
}

// TestSeamBackedProcessAliveKeepsTmuxGate pins D-3: through the seam adapter a
// process is alive only while tmux is, even when pgrep still finds the name.
// Calling the raw provider's pgrep alone would change that value.
func TestSeamBackedProcessAliveKeepsTmuxGate(t *testing.T) {
	fake, alive := newProbeFake("sess-1")
	alive["sess-1"] = false
	sp := newSeamBackedForTest(fake)
	if sp.ProcessAlive("sess-1", []string{"worker"}) {
		t.Error("ProcessAlive(worker) = true with tmux dead; the adapter answers false")
	}
	if sp.ProcessAlive("sess-1", nil) {
		t.Error("ProcessAlive(nil) = true with tmux dead; the adapter answers IsRunning")
	}
}

func TestSeamBackedPeekExecCount(t *testing.T) {
	fake, _ := newProbeFake("sess-1")
	sp := newSeamBackedForTest(fake)
	got, err := sp.Peek("sess-1", 20)
	if err != nil {
		t.Fatalf("Peek: %v", err)
	}
	if got != "pane text\n" {
		t.Errorf("Peek = %q, want the pane text", got)
	}
	requireExecBound(t, fake, "Peek", 1)
}

func TestSeamBackedObserveLivenessExecCount(t *testing.T) {
	t.Run("no names", func(t *testing.T) {
		fake, _ := newProbeFake("sess-1")
		sp := newSeamBackedForTest(fake)
		live, err := sp.ObserveLivenessWithError("sess-1", nil)
		if err != nil || !live.Running || !live.Alive {
			t.Fatalf("ObserveLivenessWithError = %+v, %v; want running and alive", live, err)
		}
		requireExecBound(t, fake, "ObserveLivenessWithError(nil)", 1)
	})
	t.Run("names", func(t *testing.T) {
		fake, _ := newProbeFake("sess-1")
		sp := newSeamBackedForTest(fake)
		names := []string{"worker", "helper"}
		live, err := sp.ObserveLivenessWithError("sess-1", names)
		if err != nil || !live.Running || !live.Alive {
			t.Fatalf("ObserveLivenessWithError = %+v, %v; want running and alive", live, err)
		}
		requireExecBound(t, fake, "ObserveLivenessWithError(names)", 1+len(names))
	})
}

func TestSeamBackedGetMetaExecCount(t *testing.T) {
	fake, _ := newProbeFake("sess-1")
	sp := newSeamBackedForTest(fake)
	got, err := sp.GetMeta("sess-1", "GC_PROBE")
	if err != nil || got != "value" {
		t.Fatalf("GetMeta = %q, %v; want value", got, err)
	}
	requireExecBound(t, fake, "GetMeta", 1)
}

// TestSeamBackedStopExecCount: Stop deletes the pods by label and asks the pod
// nothing; the adapter's Attachment.Close it used to open for is a no-op here.
func TestSeamBackedStopExecCount(t *testing.T) {
	fake, _ := newProbeFake("sess-1")
	sp := newSeamBackedForTest(fake)
	if err := sp.Stop("sess-1"); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	requireExecBound(t, fake, "Stop", 0)
	if _, still := fake.pods["sess-1"]; still {
		t.Error("Stop left the pod in place")
	}
}

// TestSeamBackedDriveVerbsExecCount: a driving verb is gated on one fresh
// has-session, not the two the adapter's attach pays.
func TestSeamBackedDriveVerbsExecCount(t *testing.T) {
	verbs := map[string]func(runtime.Provider) error{
		"Nudge":           func(p runtime.Provider) error { return p.Nudge("sess-1", runtime.TextContent("wake up")) },
		"SendKeys":        func(p runtime.Provider) error { return p.SendKeys("sess-1", "Enter") },
		"Interrupt":       func(p runtime.Provider) error { return p.Interrupt("sess-1") },
		"ClearScrollback": func(p runtime.Provider) error { return p.ClearScrollback("sess-1") },
	}
	for name, verb := range verbs {
		t.Run(name, func(t *testing.T) {
			fake, _ := newProbeFake("sess-1")
			sp := newSeamBackedForTest(fake)
			if err := verb(sp); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			if got := fake.execCountBy("tmux", "has-session"); got != 1 {
				t.Errorf("%s: want 1 has-session (the gate), got %d (%s)", name, got, execSummary(fake))
			}
		})
	}
}

// TestSeamBackedDriveVerbsAbsentSession: a verb aimed at a session that is not
// running is a no-op that answers nil without asking any pod, as the adapter does.
func TestSeamBackedDriveVerbsAbsentSession(t *testing.T) {
	for name, verb := range map[string]func(runtime.Provider) error{
		"Nudge":           func(p runtime.Provider) error { return p.Nudge("sess-9", runtime.TextContent("wake up")) },
		"SendKeys":        func(p runtime.Provider) error { return p.SendKeys("sess-9", "Enter") },
		"Interrupt":       func(p runtime.Provider) error { return p.Interrupt("sess-9") },
		"ClearScrollback": func(p runtime.Provider) error { return p.ClearScrollback("sess-9") },
	} {
		t.Run(name, func(t *testing.T) {
			fake, _ := newProbeFake("sess-1")
			sp := newSeamBackedForTest(fake)
			if err := verb(sp); err != nil {
				t.Errorf("%s on an absent session = %v, want nil", name, err)
			}
			requireExecBound(t, fake, name+" on an absent session", 0)
		})
	}
}

// TestSeamBackedDriveVerbsTmuxDead: a pod that exists but whose tmux is gone
// gets no keystrokes and no error, the adapter's "absent → nil" rule.
func TestSeamBackedDriveVerbsTmuxDead(t *testing.T) {
	fake, alive := newProbeFake("sess-1")
	alive["sess-1"] = false
	sp := newSeamBackedForTest(fake)
	if err := sp.Nudge("sess-1", runtime.TextContent("wake up")); err != nil {
		t.Errorf("Nudge with tmux dead = %v, want nil", err)
	}
	if got := fake.execCountBy("tmux", "send-keys"); got != 0 {
		t.Errorf("Nudge with tmux dead sent keys %d times, want 0", got)
	}
}

// probeSessionNames returns n session names.
func probeSessionNames(n int) []string {
	names := make([]string, n)
	for i := range names {
		names[i] = fmt.Sprintf("sess-%d", i+1)
	}
	return names
}

// TestReconcilerLivenessPassExecBound: one liveness pass over N running
// sessions (the reconciler's observeRuntimeProviderLiveness loop) costs at most
// N execs when cold. The 0-execs-inside-the-window half arrives with the memory.
func TestReconcilerLivenessPassExecBound(t *testing.T) {
	const n = 5
	names := probeSessionNames(n)
	t.Run("no names", func(t *testing.T) {
		fake, _ := newProbeFake(names...)
		sp := newSeamBackedForTest(fake)
		for _, name := range names {
			live, err := sp.ObserveLivenessWithError(name, nil)
			if err != nil || !live.Running || !live.Alive {
				t.Fatalf("%s: ObserveLivenessWithError = %+v, %v", name, live, err)
			}
		}
		requireExecBound(t, fake, "liveness pass without names", n)
	})
	t.Run("names", func(t *testing.T) {
		fake, _ := newProbeFake(names...)
		sp := newSeamBackedForTest(fake)
		procs := []string{"worker"}
		for _, name := range names {
			if live, err := sp.ObserveLivenessWithError(name, procs); err != nil || !live.Alive {
				t.Fatalf("%s: ObserveLivenessWithError = %+v, %v", name, live, err)
			}
		}
		// has-session plus one pgrep per name for each session; the single
		// batched exec comes with the probe batch.
		requireExecBound(t, fake, "liveness pass with names", n*(1+len(procs)))
	})
}

// TestReadActivitiesPassExecBound: one activity pass over N running sessions
// (readActivities loops GetLastActivity) costs at most N execs when cold; the
// adapter's re-probes made it 4N.
func TestReadActivitiesPassExecBound(t *testing.T) {
	const n = 5
	names := probeSessionNames(n)
	fake, _ := newProbeFake(names...)
	sp := newSeamBackedForTest(fake)
	for _, name := range names {
		got, err := sp.GetLastActivity(name)
		if err != nil || !got.Equal(time.Unix(probeActivity, 0)) {
			t.Fatalf("%s: GetLastActivity = %v, %v", name, got, err)
		}
	}
	requireExecBound(t, fake, "activity pass", n)
}

// TestSessionListRowExecBound: a row of GET …/sessions asks IsRunning and, with
// peek=true, Peek: at most 1 exec for the first and 1 more for the second.
func TestSessionListRowExecBound(t *testing.T) {
	t.Run("default row", func(t *testing.T) {
		fake, _ := newProbeFake("sess-1")
		sp := newSeamBackedForTest(fake)
		if !sp.IsRunning("sess-1") {
			t.Fatal("IsRunning = false")
		}
		requireExecBound(t, fake, "default list row", 1)
	})
	t.Run("peek row", func(t *testing.T) {
		fake, _ := newProbeFake("sess-1")
		sp := newSeamBackedForTest(fake)
		if !sp.IsRunning("sess-1") {
			t.Fatal("IsRunning = false")
		}
		if _, err := sp.Peek("sess-1", 20); err != nil {
			t.Fatalf("Peek: %v", err)
		}
		requireExecBound(t, fake, "peek list row", 2)
	})
	t.Run("page of rows", func(t *testing.T) {
		const n = 5
		names := probeSessionNames(n)
		fake, _ := newProbeFake(names...)
		sp := newSeamBackedForTest(fake)
		for _, name := range names {
			if !sp.IsRunning(name) {
				t.Fatalf("%s: IsRunning = false", name)
			}
		}
		requireExecBound(t, fake, "default list page", n)
	})
}
