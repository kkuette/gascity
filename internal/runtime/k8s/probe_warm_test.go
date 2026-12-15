package k8s

import (
	"fmt"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"

	"github.com/gastownhall/gascity/internal/runtime"
)

func warmNames(n int) []string {
	names := make([]string, n)
	for i := range names {
		names[i] = fmt.Sprintf("sess-%02d", i+1)
	}
	return names
}

// TestWarmSessionProbesPageExecBound (REQ-010, REQ-011): a page of N running
// sessions with an empty memory costs at most N execs for the warm-up, counted
// under the class of the view that asked, and nothing after it: the rows' reads
// (IsRunning, the attachment read that wake_reasons=true makes for an inactive
// row, the activity read) are answered from the memory. A second warm-up
// inside the memory window costs no exec at all.
func TestWarmSessionProbesPageExecBound(t *testing.T) {
	const n = 15
	names := warmNames(n)
	fake, _ := newProbeFake(names...)
	sp := newSeamBackedForTest(fake)
	api := runtime.CallerView(sp, runtime.CallerClassAPI)

	runtime.WarmSessionProbes(api, names)
	if got := probes(fake); got != n {
		t.Fatalf("cold warm-up of %d sessions ran %d probes, want %d (%s)", n, got, n, execSummary(fake))
	}
	requireExecCounts(t, sp, map[string]uint64{"api.liveness": n})

	for _, name := range names {
		if !api.IsRunning(name) {
			t.Errorf("IsRunning(%s) = false after the warm-up", name)
		}
		if !api.IsAttached(name) {
			t.Errorf("IsAttached(%s) = false after the warm-up", name)
		}
		if _, err := api.GetLastActivity(name); err != nil {
			t.Errorf("GetLastActivity(%s): %v", name, err)
		}
	}
	if got := probes(fake); got != n {
		t.Errorf("the rows ran %d more probes after the warm-up (%s), want 0", got-n, execSummary(fake))
	}

	runtime.WarmSessionProbes(api, names)
	if got := probes(fake); got != n {
		t.Errorf("a warm-up inside the memory window ran %d probes, want 0 more", got-n)
	}
	requireExecCounts(t, sp, map[string]uint64{"api.liveness": n})
}

// TestWarmSessionProbesBoundsConcurrency: no more than the bound is in flight
// at once, and every session is probed.
func TestWarmSessionProbesBoundsConcurrency(t *testing.T) {
	const n = 15
	names := warmNames(n)
	fake, _ := newProbeFake(names...)
	p := newProviderWithOps(fake)
	g := newGate()
	g.install(fake)

	done := make(chan struct{})
	go func() {
		defer close(done)
		p.warmProbes(runtime.CallerClassDefault, names, probeWarmConcurrency, time.Minute)
	}()
	g.waitEntered(t, probeWarmConcurrency)
	time.Sleep(100 * time.Millisecond)
	if extra := len(g.entered); extra != 0 {
		t.Fatalf("%d probes started beyond the bound of %d", extra, probeWarmConcurrency)
	}
	close(g.release)
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("the warm-up did not finish")
	}
	if got := probes(fake); got != n {
		t.Errorf("probes = %d, want %d", got, n)
	}
}

// TestWarmSessionProbesBlockedExecIsBounded (review condition C-1): with
// every exec blocked, the warm-up returns after its waves of timeouts, not
// when the execs end; the probes it left running still publish when they
// answer, so the rows read them from the memory. This bounds the warm-up
// phase only. TestWarmSessionProbesDoesNotKeepADeadTmux below shows why it is
// not a bound on a page: what is not kept is probed again by its row.
func TestWarmSessionProbesBlockedExecIsBounded(t *testing.T) {
	const (
		n           = 5
		concurrency = 2
		timeout     = 80 * time.Millisecond
		waves       = (n + concurrency - 1) / concurrency
	)
	names := warmNames(n)
	fake, _ := newProbeFake(names...)
	p := newProviderWithOps(fake)
	g := newGate()
	g.install(fake)
	t.Cleanup(func() {
		select {
		case <-g.release:
		default:
			close(g.release)
		}
	})

	start := time.Now()
	p.warmProbes(runtime.CallerClassDefault, names, concurrency, timeout)
	elapsed := time.Since(start)
	if lower := time.Duration(waves-1) * timeout; elapsed < lower {
		t.Errorf("returned after %v, before %d waves of %v: the waits were not honored", elapsed, waves, timeout)
	}
	if upper := time.Duration(waves)*timeout + 2*time.Second; elapsed > upper {
		t.Errorf("returned after %v with every exec blocked, want about %d x %v", elapsed, waves, timeout)
	}
	if got := probes(fake); got != n {
		t.Fatalf("probes started = %d, want %d", got, n)
	}

	// The probes were left to finish: once they answer they publish, and the
	// rows read them without another exec.
	close(g.release)
	for _, name := range names {
		if !p.IsRunning(name) {
			t.Errorf("IsRunning(%s) = false after the left-over probe answered", name)
		}
	}
	if got := probes(fake); got != n {
		t.Errorf("probes = %d after the rows read, want %d: a probe left running must be joined or read, not repeated", got, n)
	}
}

// TestWarmSessionProbesDoesNotKeepADeadTmux (REQ-005, C-1): a session whose
// tmux is dead in a Running pod is probed by the warm-up, and the answer is
// not kept (only a "yes" is), so its row probes it again. That is the cost of
// the warm-up for such a session: one probe more than without it. A fresh
// read after a warm-up still reads the pod.
func TestWarmSessionProbesDoesNotKeepADeadTmux(t *testing.T) {
	names := warmNames(3)
	fake, alive := newProbeFake(names...)
	alive[names[1]] = false
	p := newProviderWithOps(fake)

	p.warmProbes(runtime.CallerClassDefault, names, probeWarmConcurrency, time.Minute)
	if got := probes(fake); got != 3 {
		t.Fatalf("warm-up probes = %d, want 3", got)
	}
	for _, name := range names {
		if want := name != names[1]; p.IsRunning(name) != want {
			t.Errorf("IsRunning(%s) = %v, want %v", name, !want, want)
		}
	}
	if got := probes(fake); got != 4 {
		t.Errorf("probes = %d after the rows read, want 4: two from memory and one repeated for the dead tmux (%s)", got, execSummary(fake))
	}

	if !p.isRunningFresh(names[0]) {
		t.Error("isRunningFresh = false for a live session")
	}
	if got := probes(fake); got != 5 {
		t.Errorf("probes = %d after a fresh read, want 5: a decision reads the pod after a warm-up too", got)
	}
}

// TestWarmSessionProbesSkipsWhatNeedsNoProbe: a session with no pod, a pod that
// is not running, an agent container known stopped, or a status without the
// identity the memory keys on is not probed: the status answers the first
// three without an exec, and an answer for the last is never kept. Blank and
// repeated names are probed at most once.
func TestWarmSessionProbesSkipsWhatNeedsNoProbe(t *testing.T) {
	fake, _ := newProbeFake("live")
	addFailedPod(fake, "failed", "failed")
	addProbePod(fake, "stopped")
	fake.pods["stopped"].Status.ContainerStatuses[0].State = corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{}}
	addRunningPod(fake, "unknown", "unknown") // Running, no container status
	p := newProviderWithOps(fake)

	p.warmProbes(runtime.CallerClassDefault, []string{"absent", "failed", "stopped", "unknown", "", "live", "live"}, probeWarmConcurrency, time.Minute)
	if got := probes(fake); got != 1 {
		t.Errorf("probes = %d, want 1 (only the live session): %s", got, execSummary(fake))
	}
	p.warmProbes(runtime.CallerClassDefault, nil, probeWarmConcurrency, time.Minute)
	p.warmProbes(runtime.CallerClassDefault, []string{""}, probeWarmConcurrency, time.Minute)
	if got := probes(fake); got != 1 {
		t.Errorf("probes = %d after empty warm-ups, want 1", got)
	}
}

// TestWarmSessionProbesJoinsAProbeInFlight: the warm-up does not start a probe
// for a session another reader is already probing, and the reader's answer
// serves both (REQ-005: concurrent callers share one exec). Run under -race.
func TestWarmSessionProbesJoinsAProbeInFlight(t *testing.T) {
	fake, _ := newProbeFake("sess-1")
	p := newProviderWithOps(fake)
	g := newGate()
	g.install(fake)

	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); p.IsRunning("sess-1") }()
	g.waitEntered(t, 1)

	warmed := make(chan struct{})
	go func() {
		defer close(warmed)
		p.warmProbes(runtime.CallerClassDefault, []string{"sess-1"}, probeWarmConcurrency, time.Minute)
	}()
	time.Sleep(50 * time.Millisecond)
	close(g.release)
	wg.Wait()
	<-warmed
	if got := probes(fake); got != 1 {
		t.Errorf("probes = %d, want 1 shared by the reader and the warm-up", got)
	}
}
