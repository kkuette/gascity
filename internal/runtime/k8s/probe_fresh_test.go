package k8s

import (
	"fmt"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/runtime"
)

// freshFixture is a provider whose session answers from a remembered probe,
// then changes under it: tmux dies, the client detaches, the activity moves.
// Both shapes a caller can hold are built: the bare Provider and the
// seam-backed one production uses.
type freshFixture struct {
	name     string
	sp       runtime.Provider
	raw      *Provider
	fake     *fakeK8sOps
	alive    map[string]bool
	attached *string
	activity *int64
	clock    *testClock
}

func newFreshFixtures(t *testing.T) []freshFixture {
	t.Helper()
	build := func(name string, wrap func(*Provider) runtime.Provider) freshFixture {
		fake, alive := newProbeFake("sess-1")
		attached, activity := "1\n", int64(probeActivity)
		base := fake.execFunc
		fake.execFunc = func(pod string, cmd []string) (string, error) {
			if len(cmd) > 1 && cmd[0] == "tmux" {
				switch cmd[1] {
				case "display-message":
					return attached, nil
				case "list-windows":
					return fmt.Sprintf("%d\n", activity), nil
				}
			}
			return base(pod, cmd)
		}
		raw := newProviderWithOps(fake)
		clock := newTestClock()
		raw.now = clock.Now
		return freshFixture{name: name, sp: wrap(raw), raw: raw, fake: fake, alive: alive, attached: &attached, activity: &activity, clock: clock}
	}
	return []freshFixture{
		build("provider", func(p *Provider) runtime.Provider { return p }),
		build("seam-backed", func(p *Provider) runtime.Provider { return newSeamBacked(p) }),
	}
}

// TestFreshReadsBypassMemory (h): with a "yes" remembered and the session
// changed since, the readers that do not decide still hear the memory and the
// view FreshReadsFor returns hears the pod, on all six reads.
func TestFreshReadsBypassMemory(t *testing.T) {
	for _, fx := range newFreshFixtures(t) {
		t.Run(fx.name, func(t *testing.T) {
			names := []string{"worker"}
			if !fx.sp.IsRunning("sess-1") || !fx.sp.IsAttached("sess-1") {
				t.Fatal("setup: the session is not running and attached")
			}
			if _, err := runtime.ObserveLivenessWithError(fx.sp, "sess-1", names); err != nil {
				t.Fatalf("setup: ObserveLivenessWithError: %v", err)
			}
			before, _ := fx.sp.GetLastActivity("sess-1")
			remembered := probes(fx.fake)

			fx.alive["sess-1"] = false
			*fx.attached = "0\n"
			*fx.activity = probeActivity + 90
			fx.clock.Advance(time.Second)

			// The readers that do not decide are served the remembered yes.
			if !fx.sp.IsRunning("sess-1") || !fx.sp.IsAttached("sess-1") {
				t.Fatal("the plain readers did not hear the memory")
			}
			if got, _ := fx.sp.GetLastActivity("sess-1"); !got.Equal(before) {
				t.Fatalf("plain GetLastActivity = %v, want the remembered %v", got, before)
			}
			if n := probes(fx.fake); n != remembered {
				t.Fatalf("plain readers made %d probes, want 0 (%s)", n-remembered, execSummary(fx.fake))
			}

			fresh := runtime.FreshReadsFor(fx.sp, "sess-1")
			if fresh == fx.sp {
				t.Fatalf("FreshReadsFor returned the provider itself, want a fresh view")
			}
			if fresh.IsRunning("sess-1") {
				t.Error("fresh IsRunning = true with tmux dead")
			}
			if fresh.IsAttached("sess-1") {
				t.Error("fresh IsAttached = true with tmux dead")
			}
			if attached, err := runtime.IsAttachedWithError(fresh, "sess-1"); attached || err != nil {
				t.Errorf("fresh IsAttachedWithError = %v, %v; want false, nil", attached, err)
			}
			if got, _ := fresh.GetLastActivity("sess-1"); !got.IsZero() {
				t.Errorf("fresh GetLastActivity = %v with tmux dead, want zero", got)
			}
			if fresh.ProcessAlive("sess-1", names) {
				t.Error("fresh ProcessAlive = true with tmux dead")
			}
			live, err := runtime.ObserveLivenessWithError(fresh, "sess-1", names)
			if err != nil || live != (runtime.Liveness{}) {
				t.Errorf("fresh ObserveLivenessWithError = %+v, %v; want the zero observation", live, err)
			}
			// Six reads, six probes: none came from the memory.
			if n := probes(fx.fake) - remembered; n < 6 {
				t.Errorf("fresh reads made %d probes, want at least 6 (%s)", n, execSummary(fx.fake))
			}
			// The negatives did not clear the valid snapshot.
			if !fx.sp.IsRunning("sess-1") {
				t.Error("a fresh negative cleared the remembered yes")
			}
		})
	}
}

// TestFreshReadsSeeTheChangeThePlainReadersMiss: with tmux alive, the view
// reads the new attachment and activity at once, and the answer it publishes
// is the one the other readers hear next.
func TestFreshReadsSeeTheChangeThePlainReadersMiss(t *testing.T) {
	for _, fx := range newFreshFixtures(t) {
		t.Run(fx.name, func(t *testing.T) {
			fx.sp.IsRunning("sess-1")
			*fx.attached = "0\n"
			*fx.activity = probeActivity + 90
			fx.clock.Advance(time.Second)

			if !fx.sp.IsAttached("sess-1") {
				t.Fatal("setup: the plain reader should still hear the memory")
			}
			fresh := runtime.FreshReadsFor(fx.sp, "sess-1")
			if fresh.IsAttached("sess-1") {
				t.Error("fresh IsAttached = true after the client detached")
			}
			if got, _ := fresh.GetLastActivity("sess-1"); !got.Equal(time.Unix(probeActivity+90, 0)) {
				t.Errorf("fresh GetLastActivity = %v, want the new activity", got)
			}
			after := probes(fx.fake)
			if fx.sp.IsAttached("sess-1") {
				t.Error("plain IsAttached = true after a fresh read saw the client leave: the fresh answer should be shared")
			}
			if n := probes(fx.fake); n != after {
				t.Errorf("the plain reader made %d probes after the fresh read, want 0", n-after)
			}
		})
	}
}

// TestIsAttachedWithErrorIsFresh (h): the capability the destructive callers
// use reads the pod on both shapes, answers (value, nil) as the fallback to
// IsAttached did, and is found by the runtime helper.
func TestIsAttachedWithErrorIsFresh(t *testing.T) {
	for _, fx := range newFreshFixtures(t) {
		t.Run(fx.name, func(t *testing.T) {
			if _, ok := fx.sp.(runtime.AttachmentObserverWithError); !ok {
				t.Fatalf("%T does not implement AttachmentObserverWithError", fx.sp)
			}
			if !fx.sp.IsAttached("sess-1") {
				t.Fatal("setup: not attached")
			}
			*fx.attached = "0\n"
			fx.clock.Advance(time.Second)
			if !fx.sp.IsAttached("sess-1") {
				t.Fatal("setup: the plain reader should still hear the memory")
			}
			attached, err := runtime.IsAttachedWithError(fx.sp, "sess-1")
			if attached || err != nil {
				t.Errorf("IsAttachedWithError = %v, %v; want false, nil: the capability reads fresh", attached, err)
			}

			// A session whose pod is gone is not attached, and says so without error,
			// as IsAttached always did.
			fx.alive["sess-1"] = false
			attached, err = runtime.IsAttachedWithError(fx.sp, "sess-1")
			if attached || err != nil {
				t.Errorf("IsAttachedWithError with tmux dead = %v, %v; want false, nil", attached, err)
			}
		})
	}
}

// TestFreshViewKeepsProcessAliveMeaning: ProcessAlive without names is the
// seam-backed provider's IsRunning and the bare provider's constant true; the
// view keeps each.
func TestFreshViewKeepsProcessAliveMeaning(t *testing.T) {
	fixtures := newFreshFixtures(t)
	for _, fx := range fixtures {
		t.Run(fx.name, func(t *testing.T) {
			fx.alive["sess-1"] = false
			want := fx.sp.ProcessAlive("sess-1", nil)
			got := runtime.FreshReadsFor(fx.sp, "sess-1").ProcessAlive("sess-1", nil)
			if got != want {
				t.Errorf("view ProcessAlive(nil) = %v, provider = %v", got, want)
			}
		})
	}
}

// TestFreshViewIsOnlyTheSixReads: the view hands every other method to the
// provider it wraps, so a caller that asks it something else is not changed.
func TestFreshViewIsOnlyTheSixReads(t *testing.T) {
	fx := newFreshFixtures(t)[1]
	fresh := runtime.FreshReadsFor(fx.sp, "sess-1")
	if _, ok := fresh.(runtime.RelaunchProvider); ok {
		t.Error("the view claims a capability (RelaunchProvider) the six reads do not need")
	}
	if got, err := fresh.Peek("sess-1", 5); err != nil || got == "" {
		t.Errorf("view Peek = %q, %v; want the provider's capture", got, err)
	}
}

// TestObserveLivenessSinceReadsThroughFreshView: runtime.ObserveLivenessSince
// is the v2 "fresh for the effect" read (nudge delivery, entry and turn
// fences, chat, healing a sleeping row, ownerless reap). The k8s provider does
// not implement runtime.FreshLivenessObserver (it would change FreshReadable),
// so the helper's fallback must read through FreshReadsFor: a remembered "yes"
// never answers it. Kills: the fallback reading the 5 s memory on k8s.
func TestObserveLivenessSinceReadsThroughFreshView(t *testing.T) {
	for _, fx := range newFreshFixtures(t) {
		t.Run(fx.name, func(t *testing.T) {
			if _, ok := fx.sp.(runtime.FreshLivenessObserver); ok {
				t.Fatal("k8s implements FreshLivenessObserver: FreshReadable would turn true for it")
			}
			names := []string{"worker"}
			if l, err := runtime.ObserveLivenessWithError(fx.sp, "sess-1", names); err != nil || !l.Running || !l.Alive {
				t.Fatalf("setup: ObserveLivenessWithError = (%+v, %v), want running and alive", l, err)
			}
			fx.alive["sess-1"] = false
			fx.clock.Advance(time.Second)

			// The plain read still hears the memory.
			if l, _ := runtime.ObserveLivenessWithError(fx.sp, "sess-1", names); !l.Running {
				t.Fatal("setup: the plain read did not hear the memory")
			}
			before := probes(fx.fake)
			got, err := runtime.ObserveLivenessSince(fx.sp, "sess-1", names, fx.clock.Now())
			if err != nil || got.Running || got.Alive {
				t.Fatalf("ObserveLivenessSince = (%+v, %v), want not running and not alive from the pod", got, err)
			}
			if n := probes(fx.fake) - before; n != 1 {
				t.Fatalf("ObserveLivenessSince ran %d probes, want 1", n)
			}
			if got, err := runtime.ObserveLivenessSince(fx.sp, "sess-1", nil, fx.clock.Now()); err != nil || got.Running {
				t.Fatalf("ObserveLivenessSince without names = (%+v, %v), want not running", got, err)
			}
		})
	}
}
