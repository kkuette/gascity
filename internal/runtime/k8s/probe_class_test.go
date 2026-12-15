package k8s

import (
	"reflect"
	"testing"

	"github.com/gastownhall/gascity/internal/runtime"
)

// requireExecCounts compares the provider's counters with want, in full: a key
// that is not wanted must not be there, so a call counted under the wrong class
// or question fails.
func requireExecCounts(t *testing.T, sp runtime.ExecCountReporter, want map[string]uint64) {
	t.Helper()
	got := sp.ExecCounts()
	if got == nil {
		got = map[string]uint64{}
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("ExecCounts = %v, want %v", got, want)
	}
}

// TestExecCountsPerCallerClass: every exec a question costs is counted once,
// under the class of the view it was asked through and the question that
// started it, and the counters are the provider's: both views read the same
// totals. The total agrees with the execs the fake saw, so no exec on the probe
// paths escapes the count.
func TestExecCountsPerCallerClass(t *testing.T) {
	fake, _ := newProbeFake("sess-1", "sess-2", "sess-3", "sess-4", "sess-5", "sess-6", "sess-7")
	sp := newSeamBackedForTest(fake)
	api := runtime.CallerView(sp, runtime.CallerClassAPI)

	// One session per question, so that the memory of a probe never answers
	// another question and every call is a probe of its own.
	api.IsRunning("sess-1")
	api.IsAttached("sess-2")
	if _, err := api.GetLastActivity("sess-3"); err != nil {
		t.Fatalf("GetLastActivity: %v", err)
	}
	api.ProcessAlive("sess-4", []string{"worker"})
	if _, err := api.Peek("sess-5", 10); err != nil {
		t.Fatalf("Peek: %v", err)
	}
	if _, err := api.GetMeta("sess-6", "GC_PROBE"); err != nil {
		t.Fatalf("GetMeta: %v", err)
	}
	// The default class: the reconciler and the lanes hold the provider itself.
	if _, err := sp.ObserveLivenessWithError("sess-7", nil); err != nil {
		t.Fatalf("ObserveLivenessWithError: %v", err)
	}
	if _, err := sp.Peek("sess-7", 10); err != nil {
		t.Fatalf("Peek: %v", err)
	}

	want := map[string]uint64{
		"api.liveness":     1,
		"api.attachment":   1,
		"api.activity":     1,
		"api.process":      1,
		"api.peek":         1,
		"api.meta":         1,
		"default.liveness": 1,
		"default.peek":     1,
	}
	requireExecCounts(t, sp, want)
	requireExecCounts(t, api.(runtime.ExecCountReporter), want)

	var total uint64
	for _, v := range sp.ExecCounts() {
		total += v
	}
	if got := uint64(fake.execCount()); total != got {
		t.Errorf("counted %d execs, the pods saw %d (%s)", total, got, execSummary(fake))
	}
}

// TestExecCountsAnswerFromMemoryCostNothing: a question the probe memory
// answers runs no exec and so counts none, whichever class asks it. The count
// is the cost, not the number of questions.
func TestExecCountsAnswerFromMemoryCostNothing(t *testing.T) {
	fake, _ := newProbeFake("sess-1")
	sp := newSeamBackedForTest(fake)
	api := runtime.CallerView(sp, runtime.CallerClassAPI)

	if !sp.IsRunning("sess-1") { // default class pays the probe
		t.Fatal("IsRunning = false")
	}
	api.IsRunning("sess-1")
	api.IsAttached("sess-1")
	if _, err := api.GetLastActivity("sess-1"); err != nil {
		t.Fatalf("GetLastActivity: %v", err)
	}
	requireExecCounts(t, sp, map[string]uint64{"default.liveness": 1})
}

// TestExecCountsDrivingVerbsAndFreshReads: the keystrokes of a driving verb are
// counted under "other", its fresh gate under liveness, and a fresh view keeps
// the class it was taken from.
func TestExecCountsDrivingVerbsAndFreshReads(t *testing.T) {
	fake, _ := newProbeFake("sess-1", "sess-2")
	sp := newSeamBackedForTest(fake)
	api := runtime.CallerView(sp, runtime.CallerClassAPI)

	if err := api.Nudge("sess-1", runtime.TextContent("wake up")); err != nil {
		t.Fatalf("Nudge: %v", err)
	}
	view := runtime.FreshReadsFor(api, "sess-2")
	if !view.IsRunning("sess-2") {
		t.Fatal("fresh IsRunning = false")
	}

	got := sp.ExecCounts()
	if got["api.liveness"] != 2 { // the Nudge gate and the fresh read
		t.Errorf("api.liveness = %d, want 2 (%v)", got["api.liveness"], got)
	}
	if got["api.other"] == 0 {
		t.Errorf("the keystrokes of a Nudge were not counted under api.other: %v", got)
	}
	for k := range got {
		if len(k) >= 8 && k[:8] == "default." {
			t.Errorf("a call made through the API view was counted under %s: %v", k, got)
		}
	}
}

// TestCallerViewKeepsCapabilities: the view is a copy of the provider of the
// same concrete type, so every capability a caller asserts on the provider
// still holds on the view, and it shares the provider's state.
func TestCallerViewKeepsCapabilities(t *testing.T) {
	fake, _ := newProbeFake("sess-1")
	sp := newSeamBackedForTest(fake)
	view := runtime.CallerView(sp, runtime.CallerClassAPI)

	if reflect.TypeOf(view) != reflect.TypeOf(sp) {
		t.Fatalf("view is a %T, want the provider's own type %T", view, sp)
	}
	if view == runtime.Provider(sp) {
		t.Error("the API view is the provider itself: it would count under the default class")
	}
	if _, ok := view.(runtime.RelaunchProvider); !ok {
		t.Error("view lost RelaunchProvider")
	}
	if _, ok := view.(runtime.ListingAttestation); !ok {
		t.Error("view lost ListingAttestation")
	}
	if _, ok := view.(runtime.SharedListing); !ok {
		t.Error("view lost SharedListing")
	}
	if _, ok := view.(runtime.LivenessObserverWithError); !ok {
		t.Error("view lost LivenessObserverWithError")
	}
	if _, ok := view.(runtime.AttachmentObserverWithError); !ok {
		t.Error("view lost AttachmentObserverWithError")
	}
	if _, ok := view.(runtime.SleepCapabilityProvider); !ok {
		t.Error("view lost SleepCapabilityProvider")
	}
	if _, ok := view.(runtime.FreshReader); !ok {
		t.Error("view lost FreshReader")
	}
	if _, ok := view.(runtime.CallerClassViewer); !ok {
		t.Error("view lost CallerClassViewer")
	}
	if _, ok := view.(runtime.ExecCountReporter); !ok {
		t.Error("view lost ExecCountReporter")
	}

	// The default class and an unknown one are served by the provider itself.
	if got := runtime.CallerView(sp, runtime.CallerClassDefault); got != runtime.Provider(sp) {
		t.Errorf("CallerView(default) = %p, want the provider", got)
	}
	if got := runtime.CallerView(sp, "no-such-class"); got != runtime.Provider(sp) {
		t.Errorf("CallerView(unknown) = %p, want the provider", got)
	}
	// A view asked for the default class is the provider's default view.
	if got := view.(runtime.CallerClassViewer).CallerView(runtime.CallerClassDefault); got.(*seamBackedProvider).class == runtime.CallerClassAPI {
		t.Error("CallerView(default) of an API view stayed on the API class")
	}

	// Shared state: a probe taken through the view is the memory's, so the
	// provider reads it without an exec.
	view.IsRunning("sess-1")
	before := fake.execCount()
	sp.IsRunning("sess-1")
	if got := fake.execCount(); got != before {
		t.Errorf("the provider paid %d exec(s) for a session its API view had just probed", got-before)
	}
}

// TestExecCountsAreEmptyWithoutExecs: a provider that has run no exec reports no
// key, so a city that has asked nothing yet adds an empty field, not zeros.
func TestExecCountsAreEmptyWithoutExecs(t *testing.T) {
	fake, _ := newProbeFake("sess-1")
	sp := newSeamBackedForTest(fake)
	if got := sp.ExecCounts(); len(got) != 0 {
		t.Errorf("ExecCounts of an idle provider = %v, want none", got)
	}
}
