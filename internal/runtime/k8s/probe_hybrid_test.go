package k8s

import (
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/runtime/hybrid"
)

// This file runs the probe paths through a real hybrid router whose remote leaf
// is the production k8s provider: the city the operator runs. The tests that
// stop at the provider (probe_class_test.go, probe_fresh_test.go) cannot see a
// router that fails to pass the class of a caller or the fresh read on.

func allRemote(string) bool { return true }

// newHybridOverPods is a hybrid router over a local fake and the seam-backed
// k8s provider around a pod fake, with the injected clock. Every name routes to
// the pods.
func newHybridOverPods(names ...string) (*hybrid.Provider, *seamBackedProvider, *fakeK8sOps, map[string]bool, *testClock) {
	fake, alive := newProbeFake(names...)
	raw := newProviderWithOps(fake)
	clock := newTestClock()
	raw.now = clock.Now
	leaf := newSeamBacked(raw)
	return hybrid.New(runtime.NewFake(), leaf, allRemote), leaf, fake, alive, clock
}

// TestCallerViewThroughHybridCountsUnderTheAPIClass (REQ-009, REQ-014): the
// API reads its provider through CallerView; behind a hybrid router the class
// must reach the k8s leaf, or the whole city counts under "default" and the
// split of the exec load between the API and the controller is not readable.
// The totals are the same either way, so the test names the keys.
func TestCallerViewThroughHybridCountsUnderTheAPIClass(t *testing.T) {
	h, leaf, fake, _, _ := newHybridOverPods("sess-1", "sess-2", "sess-3")
	api := runtime.CallerView(h, runtime.CallerClassAPI)
	if api == runtime.Provider(h) {
		t.Fatal("CallerView(hybrid) returned the router itself: its leaves count under the default class")
	}

	if !api.IsRunning("sess-1") {
		t.Fatal("IsRunning = false for a running session")
	}
	requireExecCounts(t, leaf, map[string]uint64{"api.liveness": 1})

	// The warm-up groups names by leaf of the view it is handed.
	runtime.WarmSessionProbes(api, []string{"sess-2", "sess-3"})
	want := map[string]uint64{"api.liveness": 3}
	requireExecCounts(t, leaf, want)
	if got := runtime.ExecCountsOf(api); !equalCounts(got, want) {
		t.Errorf("ExecCountsOf(view) = %v, want %v", got, want)
	}
	// The controller's provider is the router itself: its calls are "default",
	// and share the memory the API warmed.
	if !h.IsRunning("sess-2") {
		t.Fatal("IsRunning through the router = false")
	}
	if _, err := h.Peek("sess-1", 10); err != nil {
		t.Fatalf("Peek: %v", err)
	}
	requireExecCounts(t, leaf, map[string]uint64{"api.liveness": 3, "default.peek": 1})
	// Three probes, one per session, and the capture of the Peek: the router
	// added no exec of its own.
	if n := fake.execCount(); n != 4 {
		t.Errorf("the pods saw %d execs, want 4 (%s)", n, execSummary(fake))
	}
}

func equalCounts(a, b map[string]uint64) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range b {
		if a[k] != v {
			return false
		}
	}
	return true
}

// TestFreshReadsThroughHybridHearThePod (REQ-013): a decision site reads fresh
// through a router. With a "yes" remembered and tmux dead in a pod that is
// still Running, FreshReadsFor and ObserveLivenessSince answer the truth in one
// probe each, while the plain read still hears the memory: the freshness comes
// from the view, not from a memory that is off.
func TestFreshReadsThroughHybridHearThePod(t *testing.T) {
	h, _, fake, alive, clock := newHybridOverPods("sess-1")

	if !h.IsRunning("sess-1") {
		t.Fatal("setup: IsRunning = false for a running session")
	}
	remembered := probes(fake)

	alive["sess-1"] = false
	clock.Advance(time.Second)

	fresh := runtime.FreshReadsFor(h, "sess-1")
	if fresh == runtime.Provider(h) {
		t.Fatal("FreshReadsFor returned the router itself, so the decision would read the memory")
	}
	before := probes(fake)
	if fresh.IsRunning("sess-1") {
		t.Error("fresh IsRunning = true with tmux dead")
	}
	if n := probes(fake) - before; n != 1 {
		t.Errorf("fresh IsRunning made %d probes, want 1 (%s)", n, execSummary(fake))
	}

	before = probes(fake)
	live, err := runtime.ObserveLivenessSince(h, "sess-1", nil, clock.Now())
	if err != nil {
		t.Fatalf("ObserveLivenessSince: %v", err)
	}
	if live.Running {
		t.Errorf("ObserveLivenessSince = %+v with tmux dead, want not running", live)
	}
	if n := probes(fake) - before; n != 1 {
		t.Errorf("ObserveLivenessSince made %d probes, want 1 (%s)", n, execSummary(fake))
	}

	// The plain read still hears the remembered yes, at no cost.
	before = probes(fake)
	if !h.IsRunning("sess-1") {
		t.Error("the plain read did not hear the memory")
	}
	if n := probes(fake) - before; n != 0 {
		t.Errorf("the plain read made %d probes, want 0", n)
	}
	// An attachment read that gates a destructive action reads the pod.
	attached, err := runtime.IsAttachedWithError(h, "sess-1")
	if err != nil || attached {
		t.Errorf("IsAttachedWithError = %v, %v; want false, nil with tmux dead", attached, err)
	}
	if n := probes(fake) - remembered; n < 3 {
		t.Errorf("fresh reads made %d probes in all, want at least 3 (%s)", n, execSummary(fake))
	}
}
