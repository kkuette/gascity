package runtime_test

import (
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/runtime"
)

// freshProvider is a provider that offers a fresh view of itself; the view is
// a distinct value so a test can tell it from the provider.
type freshProvider struct {
	*runtime.Fake
	views int
}

type freshView struct{ runtime.Provider }

func (f *freshProvider) FreshReads() runtime.Provider {
	f.views++
	return freshView{Provider: f.Fake}
}

// plainRouter routes every name to one backend.
type plainRouter struct {
	runtime.Provider
	to    runtime.Provider
	known bool
}

func (r plainRouter) RouteFor(string) runtime.Route {
	return runtime.Route{Backend: runtime.Backend{Label: "leaf", Provider: r.to}, Known: r.known}
}

// fallingRouter is a router that, like auto, looks at the other backend when
// the routed one answers "not running". Its answer is one no leaf view of these
// tests gives (running, not alive), so a read that unwraps the router and
// reads a leaf instead is told from one that asks the router.
type fallingRouter struct{ plainRouter }

func (fallingRouter) ObserveLivenessSince(string, []string, time.Time) (runtime.Liveness, error) {
	return runtime.Liveness{Running: true, Alive: false}, nil
}

func TestFreshReadsForFallsBackToSameProvider(t *testing.T) {
	plain := runtime.NewFake()

	if got := runtime.FreshReadsFor(nil, "sess-1"); got != nil {
		t.Fatalf("nil provider: got %v, want nil", got)
	}
	if got := runtime.FreshReadsFor(plain, "sess-1"); got != runtime.Provider(plain) {
		t.Fatalf("provider without the capability: got %T, want the provider itself", got)
	}

	// A router whose leaf has no capability hands back the router, not the leaf.
	router := plainRouter{Provider: plain, to: plain, known: true}
	if got := runtime.FreshReadsFor(router, "sess-1"); got != runtime.Provider(router) {
		t.Fatalf("router over a leaf without the capability: got %T, want the router itself", got)
	}

	// A route that is not known never sends a decision to a backend.
	leaf := &freshProvider{Fake: runtime.NewFake()}
	unknown := plainRouter{Provider: plain, to: leaf, known: false}
	if got := runtime.FreshReadsFor(unknown, "sess-1"); got != runtime.Provider(unknown) {
		t.Fatalf("unknown route: got %T, want the router itself", got)
	}
	if leaf.views != 0 {
		t.Fatalf("unknown route asked the leaf for a view %d times, want 0", leaf.views)
	}

	// A router that falls through to another backend keeps its own read.
	falling := fallingRouter{plainRouter{Provider: plain, to: leaf, known: true}}
	if got := runtime.FreshReadsFor(falling, "sess-1"); got != runtime.Provider(falling) {
		t.Fatalf("falling-through router: got %T, want the router itself", got)
	}
}

func TestFreshReadsForResolvesTheLeafView(t *testing.T) {
	leaf := &freshProvider{Fake: runtime.NewFake()}

	direct := runtime.FreshReadsFor(leaf, "sess-1")
	if _, ok := direct.(freshView); !ok {
		t.Fatalf("direct provider: got %T, want its fresh view", direct)
	}

	routed := runtime.FreshReadsFor(plainRouter{Provider: runtime.NewFake(), to: leaf, known: true}, "sess-1")
	if _, ok := routed.(freshView); !ok {
		t.Fatalf("known route: got %T, want the leaf's fresh view", routed)
	}
	if leaf.views != 2 {
		t.Fatalf("views asked = %d, want 2", leaf.views)
	}
}

// countingProvider reports fixed exec totals and serves a class view of itself.
type countingProvider struct {
	*runtime.Fake
	counts map[string]uint64
	class  string
}

func (c *countingProvider) ExecCounts() map[string]uint64 { return c.counts }

func (c *countingProvider) CallerView(class string) runtime.Provider {
	view := *c
	view.class = class
	return &view
}

// backends makes a provider a composite of the given leaves, as hybrid and
// auto are.
type backends struct {
	runtime.Provider
	leaves []runtime.Provider
}

func (b backends) Backends() []runtime.Backend {
	out := make([]runtime.Backend, len(b.leaves))
	for i, leaf := range b.leaves {
		out[i] = runtime.Backend{Label: "leaf", Provider: leaf}
	}
	return out
}

func TestCallerViewFallsBackToSameProvider(t *testing.T) {
	plain := runtime.NewFake()
	if got := runtime.CallerView(nil, runtime.CallerClassAPI); got != nil {
		t.Fatalf("nil provider: got %v, want nil", got)
	}
	if got := runtime.CallerView(plain, runtime.CallerClassAPI); got != runtime.Provider(plain) {
		t.Fatalf("provider without the capability: got %T, want the provider itself", got)
	}
	// A composite is not copied: its leaves are not looked through.
	leaf := &countingProvider{Fake: runtime.NewFake()}
	composite := backends{Provider: plain, leaves: []runtime.Provider{leaf}}
	if got := runtime.CallerView(composite, runtime.CallerClassAPI); got.(backends).leaves[0] != runtime.Provider(leaf) {
		t.Fatalf("composite: got %T, want the composite itself", got)
	}
	view, ok := runtime.CallerView(leaf, runtime.CallerClassAPI).(*countingProvider)
	if !ok || view.class != runtime.CallerClassAPI {
		t.Fatalf("provider with the capability: got %T, want its API view", view)
	}
}

func TestExecCountsOfSumsTheLeaves(t *testing.T) {
	plain := runtime.NewFake()
	if got := runtime.ExecCountsOf(nil); got != nil {
		t.Fatalf("nil provider: got %v, want nil", got)
	}
	if got := runtime.ExecCountsOf(plain); got != nil {
		t.Fatalf("provider that does not count: got %v, want nil", got)
	}

	a := &countingProvider{Fake: runtime.NewFake(), counts: map[string]uint64{"api.liveness": 2, "default.peek": 1}}
	b := &countingProvider{Fake: runtime.NewFake(), counts: map[string]uint64{"api.liveness": 3}}
	if got := runtime.ExecCountsOf(a); got["api.liveness"] != 2 || got["default.peek"] != 1 || len(got) != 2 {
		t.Fatalf("a counting provider: got %v, want its own totals", got)
	}

	// A composite is read at its leaves, nested ones included, and leaves that
	// do not count add nothing.
	nested := backends{Provider: plain, leaves: []runtime.Provider{b, plain}}
	outer := backends{Provider: plain, leaves: []runtime.Provider{a, nested}}
	got := runtime.ExecCountsOf(outer)
	if got["api.liveness"] != 5 || got["default.peek"] != 1 || len(got) != 2 {
		t.Fatalf("composite: got %v, want api.liveness=5 default.peek=1", got)
	}
	// The totals are copies: summing must not write into a leaf's own map.
	if a.counts["api.liveness"] != 2 {
		t.Fatalf("summing changed a leaf's totals: %v", a.counts)
	}

	// A composite none of whose leaves counts reports nothing.
	if got := runtime.ExecCountsOf(backends{Provider: plain, leaves: []runtime.Provider{plain}}); got != nil {
		t.Fatalf("composite of providers that do not count: got %v, want nil", got)
	}
}

// warmer records the names it was asked to warm.
type warmer struct {
	*runtime.Fake
	calls [][]string
}

func (w *warmer) WarmSessionProbes(names []string) {
	w.calls = append(w.calls, append([]string(nil), names...))
}

// namedRouter routes a name to the backend its table names; a name missing
// from the table has an unknown route.
type namedRouter struct {
	runtime.Provider
	to map[string]runtime.Provider
}

func (r namedRouter) RouteFor(name string) runtime.Route {
	leaf, ok := r.to[name]
	if !ok {
		return runtime.Route{Backend: runtime.Backend{Label: "none", Provider: r.Provider}}
	}
	return runtime.Route{Backend: runtime.Backend{Label: "leaf", Provider: leaf}, Known: true}
}

func TestWarmSessionProbesGroupsByLeaf(t *testing.T) {
	a := &warmer{Fake: runtime.NewFake()}
	b := &warmer{Fake: runtime.NewFake()}
	plain := runtime.NewFake()
	router := namedRouter{Provider: plain, to: map[string]runtime.Provider{
		"s1": a, "s2": b, "s3": a, "s4": plain,
	}}

	runtime.WarmSessionProbes(router, []string{"s1", "s2", "s3", "s4", "s1", "", "unrouted"})
	if len(a.calls) != 1 || len(a.calls[0]) != 2 || a.calls[0][0] != "s1" || a.calls[0][1] != "s3" {
		t.Errorf("leaf a asked %v, want one call [s1 s3]: repeated and blank names left out, one call per leaf", a.calls)
	}
	if len(b.calls) != 1 || len(b.calls[0]) != 1 || b.calls[0][0] != "s2" {
		t.Errorf("leaf b asked %v, want one call [s2]", b.calls)
	}
}

func TestWarmSessionProbesIsANoOpWithoutTheCapability(t *testing.T) {
	// Nothing to assert beyond "does not panic and asks no one": a nil
	// provider, a provider without the capability, a router over one, and a
	// router whose route is not known.
	runtime.WarmSessionProbes(nil, []string{"s1"})
	plain := runtime.NewFake()
	runtime.WarmSessionProbes(plain, []string{"s1"})
	runtime.WarmSessionProbes(plainRouter{Provider: plain, to: plain, known: true}, []string{"s1"})

	leaf := &warmer{Fake: runtime.NewFake()}
	runtime.WarmSessionProbes(plainRouter{Provider: plain, to: leaf, known: false}, []string{"s1"})
	runtime.WarmSessionProbes(leaf, nil)
	if len(leaf.calls) != 0 {
		t.Errorf("a leaf behind an unknown route, or asked for no name, was warmed: %v", leaf.calls)
	}
}

// viewLivenessProvider answers its liveness read from its label.
type viewLivenessProvider struct {
	*runtime.Fake
	label string
}

func (v viewLivenessProvider) ObserveLivenessWithError(string, []string) (runtime.Liveness, error) {
	if v.label == "view" {
		return runtime.Liveness{Running: false}, nil
	}
	return runtime.Liveness{Running: true, Alive: true}, nil
}

// freshViewLeaf offers a fresh view whose liveness read differs from its own.
type freshViewLeaf struct{ viewLivenessProvider }

func (l freshViewLeaf) FreshReads() runtime.Provider {
	return viewLivenessProvider{Fake: l.Fake, label: "view"}
}

// ObserveLivenessSince falls back to the error-bearing read; a provider that
// keeps a short memory (FreshReader) is read through its fresh view, a provider
// without the capability is read as before, and a router that implements
// FreshLivenessObserver answers for itself, never unwrapped.
// Kills: the fallback reading a caching provider's memory.
func TestObserveLivenessSinceFallbackReadsThroughFreshView(t *testing.T) {
	fake := runtime.NewFake()
	leaf := freshViewLeaf{viewLivenessProvider{Fake: fake, label: "own"}}
	since := time.Now()

	got, err := runtime.ObserveLivenessSince(leaf, "sess-1", nil, since)
	if err != nil || got.Running {
		t.Fatalf("FreshReader leaf: got (%+v, %v), want the view's not running", got, err)
	}

	plain := viewLivenessProvider{Fake: fake, label: "own"}
	got, err = runtime.ObserveLivenessSince(plain, "sess-1", nil, since)
	if err != nil || !got.Running || !got.Alive {
		t.Fatalf("provider without the capability: got (%+v, %v), want its own read", got, err)
	}

	router := fallingRouter{plainRouter{Provider: plain, to: leaf, known: true}}
	got, err = runtime.ObserveLivenessSince(router, "sess-1", nil, since)
	if err != nil || !got.Running || got.Alive {
		t.Fatalf("FreshLivenessObserver router: got (%+v, %v), want the router's own answer (running, not alive), not unwrapped", got, err)
	}
}
