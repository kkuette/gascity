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
