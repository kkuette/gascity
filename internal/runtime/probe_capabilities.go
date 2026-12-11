package runtime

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
