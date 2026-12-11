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
// the routed one answers "not running".
type fallingRouter struct{ plainRouter }

func (fallingRouter) ObserveLivenessSince(string, []string, time.Time) (runtime.Liveness, error) {
	return runtime.Liveness{}, nil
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
