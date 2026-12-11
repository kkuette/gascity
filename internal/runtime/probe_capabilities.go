package runtime

import "reflect"

// FreshReader is an optional capability for providers that may answer a
// liveness, activity or attachment question from a short memory of an earlier
// probe (the k8s provider shares one probe per session between its readers).
// FreshReads returns a view of the same provider whose six reads (IsRunning,
// IsAttached, IsAttachedWithError, GetLastActivity, ProcessAlive,
// ObserveLivenessWithError) never come from that memory: each one reads the
// runtime now. Every other method of the view is the provider's own.
//
// No provider is obliged to implement it. Without it, the read a caller gets
// is the one it always got, and [FreshReadsFor] hands back the provider
// unchanged.
type FreshReader interface {
	FreshReads() Provider
}

// FreshReadsFor returns the provider a caller must read through when it acts
// destructively on what it reads (stops, restarts, quarantines, drains or
// closes a seat, or deletes a pod on an attachment, an activity, an idle proof
// or a confirmation that a session is stopped or absent). The caller calls the
// same methods as before on the returned view, so the change at a call site is
// the one line that says "this read decides".
//
// The view is the one the [ResolveBackend] leaf serving name offers through
// [FreshReader]. sp itself is returned, unchanged, when:
//   - sp is nil;
//   - the route to the leaf is not known (a stale route must not send a
//     decision to the wrong backend);
//   - a router on the way falls through to another backend when the routed one
//     answers "not running" (it implements [FreshLivenessObserver]): a view of
//     the leaf alone would drop that second look;
//   - the leaf does not implement [FreshReader].
func FreshReadsFor(sp Provider, name string) Provider {
	if sp == nil {
		return sp
	}
	cur := sp
	for {
		router, ok := cur.(Router)
		if !ok {
			break
		}
		if _, fallsThrough := cur.(FreshLivenessObserver); fallsThrough {
			return sp
		}
		route := router.RouteFor(name)
		if !route.Known || route.Provider == nil {
			return sp
		}
		cur = route.Provider
	}
	reader, ok := cur.(FreshReader)
	if !ok {
		return sp
	}
	if view := reader.FreshReads(); view != nil {
		return view
	}
	return sp
}

// The classes of caller a provider can count its pod probes for. The class of a
// call is the one of the provider view it was made through ([CallerView]); a
// provider that does not know a class counts it as the default one.
const (
	// CallerClassDefault is every caller that was not given another class: the
	// reconciler, the lanes, the CLI.
	CallerClassDefault = "default"
	// CallerClassAPI is the HTTP API, which reads its provider through
	// the controller state's SessionProvider.
	CallerClassAPI = "api"
)

// CallerClassViewer is an optional capability for providers that count what
// their probes cost per class of caller. CallerView returns a view of the same
// provider, of the same concrete type so that every other capability it has
// still holds, that shares its state (memory, counters) and whose calls are
// counted under class.
//
// No provider is obliged to implement it.
type CallerClassViewer interface {
	CallerView(class string) Provider
}

// CallerView returns the view of sp whose calls are counted under class, or sp
// itself, unchanged, when sp is nil or does not implement [CallerClassViewer].
// It does not look through a [Router]: a composite copies itself, leaf by leaf,
// only if it implements [CallerClassViewer] (hybrid does). One that does not
// (auto) is returned as it is, so a city served through it counts every call
// under the default class.
func CallerView(sp Provider, class string) Provider {
	if viewer, ok := sp.(CallerClassViewer); ok {
		if view := viewer.CallerView(class); view != nil {
			return view
		}
	}
	return sp
}

// ExecCountReporter is an optional capability for providers that count the
// pod execs their probes cost. ExecCounts returns the cumulative totals since
// the provider was built, keyed "class.question" ("api.liveness",
// "default.peek"); a key with no exec yet may be left out. A reader takes the
// difference between two readings.
type ExecCountReporter interface {
	ExecCounts() map[string]uint64
}

// ExecCountsOf returns the exec totals of sp: its own when it reports them,
// else the sum over the leaf backends of a composite ([BackendsProvider], walked
// to the leaves, as auto and hybrid are), by key. It returns nil when no
// provider on the way reports any, so a city whose providers do not count
// carries no field.
func ExecCountsOf(sp Provider) map[string]uint64 {
	var total map[string]uint64
	collectExecCounts(sp, &total, 0)
	return total
}

// maxCompositeDepth bounds the walk of nested composites.
const maxCompositeDepth = 8

func collectExecCounts(sp Provider, total *map[string]uint64, depth int) {
	if sp == nil || depth > maxCompositeDepth {
		return
	}
	if reporter, ok := sp.(ExecCountReporter); ok {
		counts := reporter.ExecCounts()
		if counts == nil {
			return
		}
		if *total == nil {
			*total = make(map[string]uint64, len(counts))
		}
		for k, v := range counts {
			(*total)[k] += v
		}
		return
	}
	if composite, ok := sp.(BackendsProvider); ok {
		for _, b := range composite.Backends() {
			collectExecCounts(b.Provider, total, depth+1)
		}
	}
}

// ProbeWarmer is an optional capability for providers whose reads of a session
// share a short memory of an earlier probe (see [FreshReader]) and that can
// fill that memory for many sessions at once. WarmSessionProbes asks, for each
// name, the one probe the page of a list will ask next, with a bounded number
// in flight, and keeps the answers in the provider's memory only: it returns
// nothing, reports no error, and a session it could not probe is left for the
// reader to ask, as it would have been without the warm-up.
//
// No provider is obliged to implement it.
type ProbeWarmer interface {
	WarmSessionProbes(names []string)
}

// WarmSessionProbes warms the probe memory for the sessions of one page of a
// list. It groups names by the leaf backend [ResolveBackend] names, so a
// router (auto, hybrid) sends each session to the backend that serves it, and
// hands each group to a leaf that implements [ProbeWarmer]. It does nothing
// for a nil provider, a blank or repeated name, a name whose route is not
// known, and a leaf without the capability: no probe is added for them.
func WarmSessionProbes(sp Provider, names []string) {
	if sp == nil || len(names) == 0 {
		return
	}
	type group struct {
		warmer ProbeWarmer
		names  []string
	}
	var groups []group
	seen := make(map[string]bool, len(names))
	for _, name := range names {
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		leaf, _, known := ResolveBackend(sp, name)
		if !known || leaf == nil {
			continue
		}
		warmer, ok := leaf.(ProbeWarmer)
		if !ok {
			continue
		}
		placed := false
		for i := range groups {
			if sameLeaf(groups[i].warmer, warmer) {
				groups[i].names = append(groups[i].names, name)
				placed = true
				break
			}
		}
		if !placed {
			groups = append(groups, group{warmer: warmer, names: []string{name}})
		}
	}
	for _, g := range groups {
		g.warmer.WarmSessionProbes(g.names)
	}
}

// sameLeaf reports whether a and b are the same provider. Providers of a
// non-comparable type are never the same as another, so each name of such a
// leaf is warmed in a group of its own rather than panicking on the comparison.
func sameLeaf(a, b ProbeWarmer) bool {
	ta, tb := reflect.TypeOf(a), reflect.TypeOf(b)
	return ta == tb && ta.Comparable() && a == b
}
