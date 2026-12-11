package hybrid

import (
	"testing"

	"github.com/gastownhall/gascity/internal/runtime"
)

// classLeaf stands in for a leaf that counts per class of caller (the k8s
// provider does): CallerView answers a copy of itself that remembers the class.
type classLeaf struct {
	*runtime.Fake
	class string
}

func (l *classLeaf) CallerView(class string) runtime.Provider {
	view := *l
	view.class = class
	return &view
}

// Kills: a hybrid that does not copy itself over the class views of its leaves,
// so that the API's reads reach the leaves under the default class, and a copy
// that routes differently from the provider it was made from.
func TestCallerViewCopiesOverTheLeafViews(t *testing.T) {
	local, remote := &classLeaf{Fake: runtime.NewFake()}, &classLeaf{Fake: runtime.NewFake()}
	h := New(local, remote, isRemote)

	got := runtime.CallerView(h, runtime.CallerClassAPI)
	view, ok := got.(*Provider)
	if !ok {
		t.Fatalf("CallerView = %T, want a *hybrid.Provider", got)
	}
	if view == h {
		t.Fatal("CallerView returned the provider itself, so its leaves would count under the default class")
	}
	for _, leaf := range []struct {
		name string
		got  runtime.Provider
	}{{"local", view.local}, {"remote", view.remote}} {
		l, ok := leaf.got.(*classLeaf)
		if !ok || l.class != runtime.CallerClassAPI {
			t.Errorf("%s leaf of the view = %T, want the API view of the leaf", leaf.name, leaf.got)
		}
	}
	if local.class != "" || remote.class != "" {
		t.Error("taking the API view changed the leaves the reconciler holds")
	}

	// The copy routes as the original does, to the class views.
	if r := view.RouteFor("local-agent"); !r.Known || r.Provider != view.local {
		t.Errorf("RouteFor(local-agent) = %+v, want the local leaf view", r)
	}
	if r := view.RouteFor("remote-agent-1"); !r.Known || r.Provider != view.remote {
		t.Errorf("RouteFor(remote-agent-1) = %+v, want the remote leaf view", r)
	}
	if h.RouteFor("remote-agent-1").Provider != runtime.Provider(remote) {
		t.Error("the original provider no longer routes to its own leaves")
	}

	// A copy is still a CallerClassViewer, and a capability the provider has
	// the copy has.
	if _, ok := got.(runtime.CallerClassViewer); !ok {
		t.Error("the view lost CallerClassViewer")
	}
	if _, ok := got.(runtime.LivenessObserverWithError); !ok {
		t.Error("the view lost LivenessObserverWithError")
	}
	if _, ok := got.(runtime.Router); !ok {
		t.Error("the view lost Router")
	}
}

// Kills: a leaf that does not count per class being replaced or wrapped by the
// copy: it is kept as it is.
func TestCallerViewKeepsALeafThatDoesNotCount(t *testing.T) {
	local, remote := runtime.NewFake(), &classLeaf{Fake: runtime.NewFake()}
	h := New(local, remote, isRemote)

	view := runtime.CallerView(h, runtime.CallerClassAPI).(*Provider)
	if view.local != runtime.Provider(local) {
		t.Errorf("local leaf = %T, want the leaf itself", view.local)
	}
	if l, ok := view.remote.(*classLeaf); !ok || l.class != runtime.CallerClassAPI {
		t.Errorf("remote leaf = %T, want the API view of the leaf", view.remote)
	}
}
