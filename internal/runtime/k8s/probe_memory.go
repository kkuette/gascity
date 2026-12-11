package k8s

import (
	"context"
	"fmt"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"

	"github.com/gastownhall/gascity/internal/runtime"
)

// probeMemoryTTL is how long a probe answer that found the session running is
// served to readers who do not decide anything on it. The age is counted from
// the start of the exec that produced the answer.
//
// What this costs, in one place: a tmux that died inside a pod that is still
// Running is seen dead immediately by a fresh reader (the reconciler's stop,
// restart and quarantine decisions read fresh, see [Provider.isRunningFresh])
// and at most probeMemoryTTL later than without the memory by every other
// reader, at the first read after the answer expires. A dead session is never
// remembered: only a probe that found tmux alive is kept, so a session that is
// not running costs one exec per question, as it always did, and never more.
//
// The value stays below [livenessObservationTimeout], the bound on one probe.
const probeMemoryTTL = 5 * time.Second

// probeKey says which pod and which container incarnation an answer is about.
// A replaced pod has another UID and a restarted agent container another
// ContainerID, so the answer of the old one is never served for the new one,
// and no exec is needed to find that out: both come with the pod's status.
type probeKey struct {
	podUID      string
	containerID string
}

// valid reports whether the key names an incarnation. A pod whose status does
// not carry an agent container ID yet (podUnknownContainer) proves nothing, so
// nothing is kept for it.
func (k probeKey) valid() bool { return k.podUID != "" && k.containerID != "" }

// podProbeKey reads the key from the pod's status.
func podProbeKey(pod *corev1.Pod) probeKey {
	k := probeKey{podUID: string(pod.UID)}
	for _, cs := range pod.Status.ContainerStatuses {
		if cs.Name == "agent" {
			k.containerID = cs.ContainerID
			break
		}
	}
	return k
}

// probeSnapshot is one complete probe answer in which tmux was found alive,
// with tmux's other two commands also answered. Nothing else is ever kept: not
// an error, not "no tmux", not a partial output.
type probeSnapshot struct {
	key    probeKey
	readAt time.Time // start of the exec that produced the answer
	// r is the answer without its process section.
	r podProbe
	// found holds the process names a probe found, each with the start of the
	// exec that found it. A name that was not found is not here: a process that
	// looks dead leads to a restart, so the next question asks again.
	found map[string]time.Time
}

// answer builds the probe result for a question about names from the snapshot,
// or reports that the snapshot does not cover it. Without names the snapshot
// always does; with names it needs one of them found in the last
// probeMemoryTTL.
func (s *probeSnapshot) answer(names []string, now time.Time) (podProbe, bool) {
	r := s.r
	r.procs = nil
	if len(names) == 0 {
		return r, true
	}
	covered := false
	for _, n := range names {
		rc := 1
		if at, ok := s.found[n]; ok && now.Sub(at) < probeMemoryTTL {
			rc, covered = 0, true
		}
		r.procs = append(r.procs, rc)
	}
	return r, covered
}

// probeFlight is a probe in progress, shared by the callers that asked for the
// same thing while it ran.
type probeFlight struct {
	gen       uint64
	key       probeKey
	names     []string
	startedAt time.Time
	done      chan struct{}
	// r and err are set before done is closed and read only after.
	r   podProbe
	err error
}

// covers reports whether the flight asked about every name in names.
func (f *probeFlight) covers(names []string) bool {
	for _, n := range names {
		if !containsString(f.names, n) {
			return false
		}
	}
	return true
}

func containsString(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// probeEntry is the memory of one session.
type probeEntry struct {
	// gen changes whenever the session is invalidated. A probe publishes only
	// into the generation it started in, so an answer that left before a stop,
	// a start or a keystroke cannot land on top of it, and a caller never joins
	// a probe from an earlier generation.
	gen     uint64
	snap    *probeSnapshot
	flights []*probeFlight
}

// probeMemory is the short memory of probe answers, shared by every reader of
// a Provider (the controller and the API hold the same one). The zero value is
// ready to use.
type probeMemory struct {
	mu       sync.Mutex
	counter  uint64 // source of generations, never reused, so a dropped entry cannot be confused with a new one
	sessions map[string]*probeEntry
}

// entry returns the session's entry, creating it. The caller holds mu.
func (m *probeMemory) entry(name string) *probeEntry {
	if m.sessions == nil {
		m.sessions = make(map[string]*probeEntry)
	}
	e := m.sessions[name]
	if e == nil {
		m.counter++
		e = &probeEntry{gen: m.counter}
		m.sessions[name] = e
	}
	return e
}

// invalidate drops the session's snapshot and opens a new generation. It is
// called by whatever this process does to the session: start, relaunch, stop,
// interrupt and the keystrokes (nudge, send-keys, clear-scrollback).
func (m *probeMemory) invalidate(name string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if e := m.sessions[name]; e != nil {
		m.counter++
		e.gen = m.counter
		e.snap = nil
	}
}

// forget removes the session's entry, as a stop does: the probes still in
// flight find no entry and publish nothing.
func (m *probeMemory) forget(name string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.sessions, name)
}

// sweep drops the entries nothing is waiting on and whose snapshot has
// expired. The caller holds mu. It runs when an answer is published, which
// costs an exec, so its cost is of no account.
func (m *probeMemory) sweep(now time.Time) {
	for name, e := range m.sessions {
		if e.snap != nil && now.Sub(e.snap.readAt) >= probeMemoryTTL {
			e.snap = nil
		}
		if e.snap == nil && len(e.flights) == 0 {
			delete(m.sessions, name)
		}
	}
}

// probeServing answers the probe for a serving pod. With a valid key the
// answer comes from the memory when it covers the question and is younger than
// probeMemoryTTL, else from a probe shared with every concurrent caller of the
// same generation. fresh skips the memory and never joins a probe that left
// before it: it reads the pod now. Without a valid key nothing is read from or
// written to the memory.
//
// ctx is this caller's own deadline: waiting behind a shared probe never
// stretches it, and when it expires the answer is unknown. The probe itself
// runs detached from every caller, bounded by [livenessObservationTimeout].
func (p *Provider) probeServing(ctx context.Context, name string, pod *corev1.Pod, names []string, fresh bool) (podProbe, error) {
	key := podProbeKey(pod)
	if !key.valid() {
		// No key, no memory and no detached probe: bound this caller's own
		// probe here, as runFlight bounds the others.
		ctx, cancel := context.WithTimeout(ctx, livenessObservationTimeout)
		defer cancel()
		return p.probeSession(ctx, pod, names)
	}
	now := p.clock()
	m := &p.probes

	m.mu.Lock()
	e := m.entry(name)
	if e.snap != nil && (e.snap.key != key || now.Sub(e.snap.readAt) >= probeMemoryTTL) {
		e.snap = nil
	}
	if !fresh && e.snap != nil {
		if r, ok := e.snap.answer(names, now); ok {
			m.mu.Unlock()
			return r, nil
		}
	}
	var fl *probeFlight
	if !fresh {
		for _, f := range e.flights {
			if f.gen == e.gen && f.key == key && f.covers(names) {
				fl = f
				break
			}
		}
	}
	if fl == nil {
		fl = &probeFlight{gen: e.gen, key: key, names: append([]string(nil), names...), startedAt: now, done: make(chan struct{})}
		e.flights = append(e.flights, fl)
		go p.runFlight(context.WithoutCancel(ctx), name, pod, fl)
	}
	m.mu.Unlock()

	select {
	case <-fl.done:
		if fl.err != nil {
			return fl.r, fl.err
		}
		return restrictProbe(fl.r, fl.names, names), nil
	case <-ctx.Done():
		return podProbe{}, fmt.Errorf("probing pod %s: waiting for the shared probe: %w", pod.Name, ctx.Err())
	}
}

// runFlight runs the probe of fl and, when its answer is complete and tmux was
// alive, publishes it.
func (p *Provider) runFlight(ctx context.Context, name string, pod *corev1.Pod, fl *probeFlight) {
	ctx, cancel := context.WithTimeout(ctx, livenessObservationTimeout)
	defer cancel()
	r, err := p.probeSession(ctx, pod, fl.names)

	m := &p.probes
	m.mu.Lock()
	defer m.mu.Unlock()
	fl.r, fl.err = r, err
	defer close(fl.done)
	e := m.sessions[name]
	if e == nil {
		return // stopped while the probe ran
	}
	for i, f := range e.flights {
		if f == fl {
			e.flights = append(e.flights[:i], e.flights[i+1:]...)
			break
		}
	}
	if err == nil && r.has == 0 && r.win == 0 && r.att == 0 && e.gen == fl.gen &&
		(e.snap == nil || !fl.startedAt.Before(e.snap.readAt)) {
		e.snap = fl.snapshot(e.snap)
	}
	m.sweep(p.clock())
}

// snapshot builds what the flight's answer keeps. Names found less than
// probeMemoryTTL before by the snapshot it replaces are carried over: a probe
// that did not ask about them does not say they are gone.
func (f *probeFlight) snapshot(prev *probeSnapshot) *probeSnapshot {
	s := &probeSnapshot{key: f.key, readAt: f.startedAt, r: f.r, found: make(map[string]time.Time)}
	s.r.procs = nil
	if prev != nil && prev.key == f.key {
		for n, at := range prev.found {
			if f.startedAt.Sub(at) < probeMemoryTTL {
				s.found[n] = at
			}
		}
	}
	for i, n := range f.names {
		if i < len(f.r.procs) && f.r.procs[i] == 0 {
			s.found[n] = f.startedAt
		}
	}
	return s
}

// restrictProbe rewrites the process section of r, which answers the names
// from, as the answer for the names to (every one of which from covers).
func restrictProbe(r podProbe, from, to []string) podProbe {
	procs := make([]int, 0, len(to))
	for _, n := range to {
		rc := 1
		for i, f := range from {
			if f == n && i < len(r.procs) {
				rc = r.procs[i]
				break
			}
		}
		procs = append(procs, rc)
	}
	r.procs = procs
	return r
}

// freshView is what [Provider.FreshReads] and [seamBackedProvider.FreshReads]
// return: the provider, with the six reads a decision rests on taken from the
// pod instead of the probe memory. A fresh read that finds tmux alive still
// publishes its answer for the readers that do not decide (under the
// generation rule), so a decision does not cost the others a second probe.
//
// Only those six methods are the view's own. Every other method, and every
// optional capability a caller asserts, is the wrapped provider's: the view is
// handed to the one call that decides, never kept as the provider.
type freshView struct {
	runtime.Provider
	raw *Provider
	// class is the class of caller the view reads for (see [runtime.CallerView]);
	// its execs are counted under it.
	class string
	// seamed is true when the wrapped provider is the seam-backed one, whose
	// ProcessAlive without names is IsRunning (see [seamBackedProvider.ProcessAlive]).
	seamed bool
}

var (
	_ runtime.Provider                    = freshView{}
	_ runtime.LivenessObserverWithError   = freshView{}
	_ runtime.AttachmentObserverWithError = freshView{}
)

// IsRunning reports whether the session has a serving pod with a live tmux,
// read from the pod.
func (v freshView) IsRunning(name string) bool { return v.raw.runningFor(v.class, name, true) }

// IsAttached reports whether exactly one client is attached, read from the pod.
func (v freshView) IsAttached(name string) bool { return v.raw.attachedFor(v.class, name, true) }

// IsAttachedWithError is IsAttached, with the nil error the provider has
// always answered.
func (v freshView) IsAttachedWithError(name string) (bool, error) {
	return v.raw.attachedFor(v.class, name, true), nil
}

// GetLastActivity reads the window activity from the pod, less gc's own
// keystroke echo.
func (v freshView) GetLastActivity(name string) (time.Time, error) {
	return v.raw.activityFor(v.class, name, true)
}

// ProcessAlive keeps the meaning of the provider it wraps: without names the
// seam-backed provider asks whether the session runs, the bare one answers true
// without reading the pod; with names, tmux alive and one name found.
func (v freshView) ProcessAlive(name string, processNames []string) bool {
	if len(processNames) == 0 {
		if v.seamed {
			return v.raw.runningFor(v.class, name, true)
		}
		return true
	}
	return v.raw.processAliveFor(v.class, name, processNames, true)
}

// ObserveLivenessWithError is the three-valued liveness read, taken from the pod.
func (v freshView) ObserveLivenessWithError(name string, processNames []string) (runtime.Liveness, error) {
	return v.raw.observeLiveness(v.class, name, processNames, true)
}

// FreshReads implements [runtime.FreshReader].
func (p *Provider) FreshReads() runtime.Provider {
	return freshView{Provider: p, raw: p}
}

// The warm-up of a page (see [Provider.WarmSessionProbes]) is bounded twice:
// at most probeWarmConcurrency probes are in flight at once, and each waits at
// most probeWarmTimeout for its answer.
//
// What the bounds say, and what they do not. The warm-up phase ends within
// ceil(N / probeWarmConcurrency) * probeWarmTimeout for a page of N sessions,
// even when every exec blocks: a probe that is still running when its wait
// expires is left to finish (it is bounded by [livenessObservationTimeout]) and
// publishes into the memory if it answers. That is not a bound on the request:
// an error is never kept, so a session whose warm-up probe failed is probed
// again, by the reader of its row, one row after another. The worst case of a
// page with several blocked execs is therefore not shown to be shorter than it
// is without the warm-up; only the cold, answering case is.
const (
	probeWarmConcurrency = 8
	probeWarmTimeout     = 4 * time.Second
)

// WarmSessionProbes implements [runtime.ProbeWarmer]: it fills the probe memory
// of the sessions of a page with the one probe their rows ask, in parallel,
// counted under the default class.
func (p *Provider) WarmSessionProbes(names []string) {
	p.warmProbes(runtime.CallerClassDefault, names, probeWarmConcurrency, probeWarmTimeout)
}

// warmProbes probes each distinct session of names once, at most concurrency at
// a time, each under its own deadline of timeout, and returns when all have
// answered or timed out. The probe is the one a row's IsRunning asks (no
// process names), read through the memory like any non-deciding reader: a
// session whose answer is already remembered costs no exec, a probe already in
// flight is joined, and an answer in which tmux was alive is kept for the rows
// to read. Nothing else is kept or reported. The execs are counted under class.
func (p *Provider) warmProbes(class string, names []string, concurrency int, timeout time.Duration) {
	var todo []string
	seen := make(map[string]bool, len(names))
	for _, name := range names {
		if name != "" && !seen[name] {
			seen[name] = true
			todo = append(todo, name)
		}
	}
	if len(todo) == 0 {
		return
	}
	if concurrency < 1 {
		concurrency = 1
	}
	if concurrency > len(todo) {
		concurrency = len(todo)
	}
	jobs := make(chan string)
	var wg sync.WaitGroup
	for i := 0; i < concurrency; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for name := range jobs {
				p.warmOne(class, name, timeout)
			}
		}()
	}
	for _, name := range todo {
		jobs <- name
	}
	close(jobs)
	wg.Wait()
}

// warmOne probes one session under its own deadline. Only a session the pod's
// status says is serving, and whose pod and container identity are known, is
// probed: the others are answered by the status without an exec, or are never
// kept (a pod whose status is not filled in yet), so a probe for them would
// only be asked again.
func (p *Provider) warmOne(class, name string, timeout time.Duration) {
	ctx, cancel := context.WithTimeout(execContext(class, execQuestionLiveness), timeout)
	defer cancel()
	pod, verdict, err := p.servingPod(ctx, name)
	if err != nil || verdict != podServing || !podProbeKey(pod).valid() {
		return
	}
	_, _ = p.probeServing(ctx, name, pod, nil, false)
}
