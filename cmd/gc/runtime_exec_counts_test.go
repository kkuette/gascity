package main

import (
	"reflect"
	"testing"

	"github.com/gastownhall/gascity/internal/runtime"
)

// execCountingProvider stands in for a provider that counts the pod execs its
// probes cost (the k8s provider does; its own tests prove what it counts). It
// answers a class view of itself, as that provider does, and reports totals.
type execCountingProvider struct {
	*runtime.Fake
	counts map[string]uint64
	class  string
}

func (p *execCountingProvider) ExecCounts() map[string]uint64 { return p.counts }

func (p *execCountingProvider) CallerView(class string) runtime.Provider {
	view := *p
	view.class = class
	return &view
}

// execCountingComposite is a composite (hybrid, auto) over leaf providers.
type execCountingComposite struct {
	runtime.Provider
	leaves []runtime.Provider
}

func (c execCountingComposite) Backends() []runtime.Backend {
	out := make([]runtime.Backend, len(c.leaves))
	for i, leaf := range c.leaves {
		out[i] = runtime.Backend{Label: "leaf", Provider: leaf}
	}
	return out
}

// Kills: the API reading the same provider the reconciler does (its execs
// counted under the default class, so the API's share of a pod's exec load is
// never told apart), and a provider that does not count, or a composite, being
// wrapped or replaced.
func TestSessionProviderIsTheAPIClassView(t *testing.T) {
	counting := &execCountingProvider{Fake: runtime.NewFake()}
	cs := &controllerState{sp: counting}

	view, ok := cs.SessionProvider().(*execCountingProvider)
	if !ok {
		t.Fatalf("SessionProvider() = %T, want the counting provider's own type", cs.SessionProvider())
	}
	if view.class != runtime.CallerClassAPI {
		t.Errorf("SessionProvider() class = %q, want %q", view.class, runtime.CallerClassAPI)
	}
	if cs.sp != runtime.Provider(counting) || counting.class != "" {
		t.Error("taking the API view changed the provider the reconciler holds")
	}

	plain := runtime.NewFake()
	cs = &controllerState{sp: plain}
	if got := cs.SessionProvider(); got != runtime.Provider(plain) {
		t.Errorf("provider that does not count: SessionProvider() = %T, want the provider itself", got)
	}

	// A composite that does not implement CallerClassViewer (auto) is not
	// copied: its leaves are not looked through, so a city served through it
	// counts every call under the default class. Hybrid copies itself; that is
	// proved over the real k8s provider in internal/runtime/k8s.
	composite := execCountingComposite{Provider: plain, leaves: []runtime.Provider{counting}}
	cs = &controllerState{sp: composite}
	got, ok := cs.SessionProvider().(execCountingComposite)
	if !ok || got.leaves[0] != runtime.Provider(counting) {
		t.Errorf("composite: SessionProvider() = %T, want the composite itself", cs.SessionProvider())
	}
}

func TestTickEndPayloadCarriesExecCounts(t *testing.T) {
	plain := runtime.NewFake()
	got := tickEndPayload(plain, "patrol")
	if _, there := got["runtime_exec_counts"]; there {
		t.Errorf("provider that does not count: payload = %v, want no runtime_exec_counts", got)
	}
	if got["phase"] != "tick" || got["trigger"] != "patrol" {
		t.Errorf("payload = %v, want phase tick and trigger patrol", got)
	}

	counting := &execCountingProvider{Fake: runtime.NewFake(), counts: map[string]uint64{"api.liveness": 2, "default.peek": 1}}
	want := map[string]uint64{"api.liveness": 2, "default.peek": 1}
	if got := tickEndPayload(counting, "patrol")["runtime_exec_counts"]; !reflect.DeepEqual(got, want) {
		t.Errorf("counting provider: runtime_exec_counts = %v, want %v", got, want)
	}

	// C-2(b): a composite is read at its leaves, by key.
	other := &execCountingProvider{Fake: runtime.NewFake(), counts: map[string]uint64{"api.liveness": 3}}
	composite := execCountingComposite{Provider: plain, leaves: []runtime.Provider{counting, plain, other}}
	want = map[string]uint64{"api.liveness": 5, "default.peek": 1}
	if got := tickEndPayload(composite, "patrol")["runtime_exec_counts"]; !reflect.DeepEqual(got, want) {
		t.Errorf("composite: runtime_exec_counts = %v, want %v", got, want)
	}
}

// Kills: the exec totals left out of the pass's end record, or written only
// when a trace is armed (A-6: the cycle result is the always-on record, so
// the measure needs no `gc trace start`; nothing is armed here).
func TestTickEndRecordCarriesExecCountsWithoutArmedTrace(t *testing.T) {
	cr, _ := newPhaseFixtureRuntime(t, false, false)
	counting := &execCountingProvider{Fake: runtime.NewFake(), counts: map[string]uint64{"api.liveness": 4, "default.activity": 7}}
	cr.sp = counting
	cr.cs.sp = counting
	if state, err := cr.trace.armStore.list(); err != nil || len(state.Arms) != 0 {
		t.Fatalf("trace arms = %v, %v; the test needs none", state.Arms, err)
	}

	runFixtureTick(cr, "patrol")
	var counts any
	for _, r := range closeTrace(t, cr) {
		if r.RecordType == TraceRecordCycleResult && r.Fields["phase"] == "tick" {
			counts = r.Fields["runtime_exec_counts"]
		}
	}
	// The record round-trips through JSON: totals come back as numbers.
	got, ok := counts.(map[string]any)
	if !ok {
		t.Fatalf("tick record runtime_exec_counts = %#v, want the provider's totals", counts)
	}
	if got["api.liveness"] != float64(4) || got["default.activity"] != float64(7) || len(got) != 2 {
		t.Errorf("tick record runtime_exec_counts = %v, want api.liveness=4 default.activity=7", got)
	}
}
