package k8s

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/runtime"
)

// testClock is the provider's injected clock: the memory's ages move only when
// a test says so.
type testClock struct {
	mu sync.Mutex
	t  time.Time
}

func newTestClock() *testClock { return &testClock{t: time.Unix(probeActivity+3600, 0)} }

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *testClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// newMemoryProvider is a provider over a fake whose sessions answer every
// question, with the injected clock. alive is read by the fake's probes and
// written by the test between calls, never while a probe runs.
func newMemoryProvider(names ...string) (*Provider, *fakeK8sOps, map[string]bool, *testClock) {
	fake, alive := newProbeFake(names...)
	p := newProviderWithOps(fake)
	clock := newTestClock()
	p.now = clock.Now
	return p, fake, alive, clock
}

func probes(f *fakeK8sOps) int { return f.execCountBy("sh", "-s") }

// TestProbeSeesDeadTmuxInRunningPod (c): a tmux that dies inside a pod that
// stays Running is seen dead at once by a fresh reader and, from the memory, at
// the first read after probeMemoryTTL.
func TestProbeSeesDeadTmuxInRunningPod(t *testing.T) {
	p, fake, alive, clock := newMemoryProvider("sess-1")
	if !p.IsRunning("sess-1") {
		t.Fatal("IsRunning = false for a live session")
	}
	alive["sess-1"] = false

	clock.Advance(probeMemoryTTL - time.Second)
	if !p.IsRunning("sess-1") {
		t.Error("IsRunning = false inside the memory window: the dead tmux is seen at probeMemoryTTL, not before")
	}
	if n := probes(fake); n != 1 {
		t.Fatalf("probes = %d inside the window, want 1 (%s)", n, execSummary(fake))
	}

	// A fresh reader does not wait for the window.
	if p.isRunningFresh("sess-1") {
		t.Error("isRunningFresh = true with tmux dead: a reader that acts on the answer must see it at once")
	}
	// A negative read does not erase a snapshot that is still valid.
	if !p.IsRunning("sess-1") {
		t.Error("the fresh negative erased the snapshot: a no is never published and never clears")
	}

	clock.Advance(time.Second)
	if p.IsRunning("sess-1") {
		t.Error("IsRunning = true after probeMemoryTTL with tmux dead")
	}
	live, err := p.ObserveLivenessWithError("sess-1", []string{"worker"})
	if err != nil || live != (runtime.Liveness{}) {
		t.Errorf("ObserveLivenessWithError = %+v, %v; want the zero observation, no error", live, err)
	}
}

// TestProbeMemoryServesEveryQuestionFromOneProbe: a probe answers the questions
// it was asked for probeMemoryTTL, then the round is asked again.
func TestProbeMemoryServesEveryQuestionFromOneProbe(t *testing.T) {
	p, fake, _, clock := newMemoryProvider("sess-1")
	ask := func() {
		t.Helper()
		got := askAll(p, "sess-1")
		if !got.running || !got.attached || !got.alive || !got.activity.Equal(time.Unix(probeActivity, 0)) || got.livenessErr != nil || !got.liveness.Alive {
			t.Fatalf("answers = %+v", got)
		}
	}
	ask()
	// The first question asks without names; ProcessAlive then needs a name
	// found, which that probe did not look for, so it makes the second. Peek has
	// its own capture-pane and is not a probe.
	if n := probes(fake); n != 2 {
		t.Fatalf("probes for the first round = %d, want 2 (%s)", n, execSummary(fake))
	}
	clock.Advance(probeMemoryTTL - time.Millisecond)
	ask()
	if n := probes(fake); n != 2 {
		t.Errorf("probes inside the window = %d, want 2 (%s)", n, execSummary(fake))
	}
	clock.Advance(time.Millisecond)
	ask()
	if n := probes(fake); n != 4 {
		t.Errorf("probes after the window = %d, want 4 (%s)", n, execSummary(fake))
	}
}

// TestProbeMemoryInvalidatedByStop: after Stop nothing of the session is served,
// even when a pod of the same identity comes back.
func TestProbeMemoryInvalidatedByStop(t *testing.T) {
	p, fake, _, _ := newMemoryProvider("sess-1")
	p.IsRunning("sess-1")
	if err := p.Stop("sess-1"); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	addProbePod(fake, "sess-1") // same UID and container ID
	if !p.IsRunning("sess-1") {
		t.Fatal("IsRunning = false for the returned pod")
	}
	if n := probes(fake); n != 2 {
		t.Errorf("probes = %d, want 2: Stop must drop the snapshot (%s)", n, execSummary(fake))
	}
	p.probes.mu.Lock()
	defer p.probes.mu.Unlock()
	if e := p.probes.sessions["sess-1"]; e == nil || e.snap == nil {
		t.Error("the probe after Stop did not publish its own answer")
	}
}

// TestProbeMemoryStopDeletesTheEntry: Stop leaves nothing behind for the session.
func TestProbeMemoryStopDeletesTheEntry(t *testing.T) {
	p, _, _, _ := newMemoryProvider("sess-1")
	p.IsRunning("sess-1")
	if err := p.Stop("sess-1"); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	p.probes.mu.Lock()
	defer p.probes.mu.Unlock()
	if _, ok := p.probes.sessions["sess-1"]; ok {
		t.Error("Stop left an entry for the session")
	}
}

// TestProbeMemoryInvalidatedByStart: Start drops the snapshot on the way in (a
// start refused before it reads anything still counts: the session is being
// changed by this process).
func TestProbeMemoryInvalidatedByStart(t *testing.T) {
	p, fake, _, _ := newMemoryProvider("sess-1")
	p.IsRunning("sess-1")
	p.image = "" // refused at once, after the invalidation
	if err := p.Start(t.Context(), "sess-1", runtime.Config{}); err == nil {
		t.Fatal("Start without an image succeeded")
	}
	p.IsRunning("sess-1")
	if n := probes(fake); n != 2 {
		t.Errorf("probes = %d, want 2: Start must drop the snapshot (%s)", n, execSummary(fake))
	}
}

// TestProbeMemoryInvalidatedByRelaunch: Relaunch drops the snapshot, whether it
// succeeds or not.
func TestProbeMemoryInvalidatedByRelaunch(t *testing.T) {
	p, fake, _, _ := newMemoryProvider("sess-1")
	p.IsRunning("sess-1")
	_ = p.Relaunch(t.Context(), "sess-1", runtime.Config{})
	p.IsRunning("sess-1")
	if n := probes(fake); n != 2 {
		t.Errorf("probes = %d, want 2: Relaunch must drop the snapshot (%s)", n, execSummary(fake))
	}
}

// TestProbeMemoryInvalidatedByInterrupt: an interrupt changes what the session
// is doing.
func TestProbeMemoryInvalidatedByInterrupt(t *testing.T) {
	p, fake, _, _ := newMemoryProvider("sess-1")
	p.IsRunning("sess-1")
	if err := p.Interrupt("sess-1"); err != nil {
		t.Fatalf("Interrupt: %v", err)
	}
	p.IsRunning("sess-1")
	if n := probes(fake); n != 2 {
		t.Errorf("probes = %d, want 2: Interrupt must drop the snapshot (%s)", n, execSummary(fake))
	}
}

// TestNudgeInvalidatesProbeMemory (i): keystrokes move the activity, so what was
// read before them is not served after them.
func TestNudgeInvalidatesProbeMemory(t *testing.T) {
	verbs := map[string]func(*Provider) error{
		"Nudge":           func(p *Provider) error { return p.Nudge("sess-1", runtime.TextContent("wake up")) },
		"SendKeys":        func(p *Provider) error { return p.SendKeys("sess-1", "Enter") },
		"ClearScrollback": func(p *Provider) error { return p.ClearScrollback("sess-1") },
	}
	for name, verb := range verbs {
		t.Run(name, func(t *testing.T) {
			p, fake, _, _ := newMemoryProvider("sess-1")
			if _, err := p.GetLastActivity("sess-1"); err != nil {
				t.Fatal(err)
			}
			if err := verb(p); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			before := probes(fake)
			if _, err := p.GetLastActivity("sess-1"); err != nil {
				t.Fatal(err)
			}
			if n := probes(fake) - before; n != 1 {
				t.Errorf("GetLastActivity after %s made %d probes, want 1: the snapshot must be dropped", name, n)
			}
		})
	}
}

// TestProbeMemoryInvalidatedByPodUIDChange: a replaced pod is not the pod the
// answer was about, and finding that out costs no exec of its own.
func TestProbeMemoryInvalidatedByPodUIDChange(t *testing.T) {
	p, fake, _, _ := newMemoryProvider("sess-1")
	p.IsRunning("sess-1")
	fake.mu.Lock()
	fake.pods["sess-1"].UID = "uid-replacement"
	fake.mu.Unlock()
	p.IsRunning("sess-1")
	if n := probes(fake); n != 2 {
		t.Errorf("probes = %d, want 2: a new pod UID must not be served the old answer (%s)", n, execSummary(fake))
	}
	p.IsRunning("sess-1")
	if n := probes(fake); n != 2 {
		t.Errorf("probes = %d after the new pod was probed, want 2 (%s)", n, execSummary(fake))
	}
}

// TestProbeMemoryInvalidatedByContainerRestart: a restarted agent container has
// another ID, and a new tmux.
func TestProbeMemoryInvalidatedByContainerRestart(t *testing.T) {
	p, fake, _, _ := newMemoryProvider("sess-1")
	p.IsRunning("sess-1")
	fake.mu.Lock()
	fake.pods["sess-1"].Status.ContainerStatuses[0].ContainerID = "containerd://restarted"
	fake.mu.Unlock()
	p.IsRunning("sess-1")
	if n := probes(fake); n != 2 {
		t.Errorf("probes = %d, want 2: a restarted container must not be served the old answer (%s)", n, execSummary(fake))
	}
}

// TestProbeMemoryStatusBeatsMemory: the pod's status is read before the memory,
// so a stopped container is a no even while a yes is remembered.
func TestProbeMemoryStatusBeatsMemory(t *testing.T) {
	p, fake, _, _ := newMemoryProvider("sess-1")
	p.IsRunning("sess-1")
	fake.mu.Lock()
	stoppedContainer(fake.pods["sess-1"])
	fake.mu.Unlock()
	before := fake.execCount()
	if p.IsRunning("sess-1") {
		t.Error("IsRunning = true for a stopped container: the memory outranked the status")
	}
	if n := fake.execCount() - before; n != 0 {
		t.Errorf("a status negative cost %d execs, want 0", n)
	}
}

// gate makes each probe wait inside the pod: the first has-session of a probe
// reports itself on entered, then blocks until either its own channel or the
// shared release is closed.
type gate struct {
	entered chan chan struct{}
	release chan struct{}
}

func newGate() *gate {
	return &gate{entered: make(chan chan struct{}, 16), release: make(chan struct{})}
}

func (g *gate) install(fake *fakeK8sOps) {
	fake.mu.Lock()
	inner := fake.execFunc
	fake.execFunc = func(pod string, cmd []string) (string, error) {
		if len(cmd) > 1 && cmd[0] == "tmux" && cmd[1] == "has-session" {
			own := make(chan struct{})
			g.entered <- own
			select {
			case <-own:
			case <-g.release:
			}
		}
		return inner(pod, cmd)
	}
	fake.mu.Unlock()
}

// waitEntered waits for n probes to be inside the pod and returns their own
// release channels, in the order they entered.
func (g *gate) waitEntered(t *testing.T, n int) []chan struct{} {
	t.Helper()
	var owns []chan struct{}
	for i := 0; i < n; i++ {
		select {
		case own := <-g.entered:
			owns = append(owns, own)
		case <-time.After(10 * time.Second):
			t.Fatalf("probe %d never started", i+1)
		}
	}
	return owns
}

// TestProbeMemoryGenerationBlocksStalePublish (e): a probe that left before an
// invalidation does not publish over it, whatever it found.
func TestProbeMemoryGenerationBlocksStalePublish(t *testing.T) {
	p, fake, _, _ := newMemoryProvider("sess-1")
	g := newGate()
	g.install(fake)

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		p.IsRunning("sess-1")
	}()
	g.waitEntered(t, 1)
	if err := p.Nudge("sess-1", runtime.TextContent("wake up")); err != nil { // invalidates while the probe is out
		t.Fatalf("Nudge: %v", err)
	}
	close(g.release)
	wg.Wait()

	p.probes.mu.Lock()
	e := p.probes.sessions["sess-1"] // swept when it holds nothing
	published := e != nil && e.snap != nil
	p.probes.mu.Unlock()
	if published {
		t.Error("a probe that left before the invalidation published its answer after it")
	}
	before := probes(fake)
	p.IsRunning("sess-1")
	if n := probes(fake) - before; n != 1 {
		t.Errorf("the read after the invalidation made %d probes, want 1", n)
	}
}

// TestProbeMemoryNeverServesNegative (g): a dead tmux, a process that is not
// found, an exec that failed and a cut output are asked again every time, and
// none of them clears or replaces a snapshot it does not contradict.
func TestProbeMemoryNeverServesNegative(t *testing.T) {
	t.Run("tmux dead", func(t *testing.T) {
		p, fake, alive, _ := newMemoryProvider("sess-1")
		alive["sess-1"] = false
		for i := 1; i <= 3; i++ {
			if p.IsRunning("sess-1") {
				t.Fatal("IsRunning = true with tmux dead")
			}
			if n := probes(fake); n != i {
				t.Fatalf("after %d reads the probes are %d, want %d: a no must not be served", i, n, i)
			}
		}
	})
	t.Run("process not found", func(t *testing.T) {
		p, fake, _, _ := newMemoryProvider("sess-1")
		fake.setExecResult("sess-1", probeCmd(), probeAnswer("1\n", 1), nil)
		for i := 1; i <= 3; i++ {
			if p.ProcessAlive("sess-1", []string{"worker"}) {
				t.Fatal("ProcessAlive = true with no process found")
			}
			if n := probes(fake); n != i {
				t.Fatalf("after %d reads the probes are %d, want %d: a process not found must not be served", i, n, i)
			}
		}
		// The probe itself was complete and tmux alive: that much is kept, so
		// the questions that need no process are served.
		before := probes(fake)
		if !p.IsRunning("sess-1") {
			t.Error("IsRunning = false")
		}
		if n := probes(fake) - before; n != 0 {
			t.Errorf("IsRunning made %d probes after a complete probe, want 0", n)
		}
	})
	t.Run("error", func(t *testing.T) {
		p, fake, _, _ := newMemoryProvider("sess-1")
		fake.setExecResult("sess-1", probeCmd(), "", errors.New("exec transport failed"))
		for i := 1; i <= 3; i++ {
			if p.IsRunning("sess-1") {
				t.Fatal("IsRunning = true after a transport error")
			}
			if n := probes(fake); n != i {
				t.Fatalf("after %d reads the probes are %d, want %d: an error must not be kept", i, n, i)
			}
		}
		p.probes.mu.Lock()
		defer p.probes.mu.Unlock()
		if e := p.probes.sessions["sess-1"]; e != nil && e.snap != nil {
			t.Error("an error was published")
		}
	})
	t.Run("partial output", func(t *testing.T) {
		p, fake, _, _ := newMemoryProvider("sess-1")
		fake.setExecResult("sess-1", probeCmd(), probeMarker+"has 0\n"+probeMarker+"win-begin\n", nil)
		for i := 1; i <= 2; i++ {
			p.IsRunning("sess-1")
			if n := probes(fake); n != i {
				t.Fatalf("after %d reads the probes are %d, want %d: a cut output must not be kept", i, n, i)
			}
		}
	})
	t.Run("an error keeps the snapshot it does not contradict", func(t *testing.T) {
		p, fake, _, clock := newMemoryProvider("sess-1")
		p.IsRunning("sess-1")
		clock.Advance(time.Second)
		fake.setExecResult("sess-1", probeCmd(), "", errors.New("exec transport failed"))
		if p.isRunningFresh("sess-1") {
			t.Error("a fresh read that failed answered yes")
		}
		before := probes(fake)
		if !p.IsRunning("sess-1") {
			t.Error("the failed read erased the valid snapshot")
		}
		if n := probes(fake) - before; n != 0 {
			t.Errorf("the valid snapshot was not served: %d probes", n)
		}
	})
}

// TestProbeMemoryKeepsNothingWithoutIdentity: a pod whose status does not give
// a UID and a container ID cannot be told apart from its replacement, so
// nothing is kept for it.
func TestProbeMemoryKeepsNothingWithoutIdentity(t *testing.T) {
	p, fake, _, _ := newMemoryProvider("sess-1")
	fake.mu.Lock()
	fake.pods["sess-1"].Status.ContainerStatuses[0].ContainerID = ""
	fake.mu.Unlock()
	p.IsRunning("sess-1")
	p.IsRunning("sess-1")
	if n := probes(fake); n != 2 {
		t.Errorf("probes = %d, want 2: a pod without a container ID has nothing to key a memory on", n)
	}
}

// TestProbeMemoryCarriesFoundNames: a probe that asked about other names does
// not make a name found a moment ago unknown, and each name keeps its own age.
func TestProbeMemoryCarriesFoundNames(t *testing.T) {
	p, fake, _, clock := newMemoryProvider("sess-1")
	want := func(what string, probesWant int, ok bool) {
		t.Helper()
		if !ok {
			t.Fatalf("%s: ProcessAlive = false with the process found", what)
		}
		if n := probes(fake); n != probesWant {
			t.Fatalf("%s: probes = %d, want %d (%s)", what, n, probesWant, execSummary(fake))
		}
	}
	want("a at t0", 1, p.ProcessAlive("sess-1", []string{"a"}))
	clock.Advance(3 * time.Second)
	want("a at t0+3s, from the memory", 1, p.ProcessAlive("sess-1", []string{"a"}))
	want("b at t0+3s, not asked yet", 2, p.ProcessAlive("sess-1", []string{"b"}))
	want("a again, carried over by the probe for b", 2, p.ProcessAlive("sess-1", []string{"a", "b"}))
	clock.Advance(3 * time.Second)
	want("b at t0+6s, 3s old", 2, p.ProcessAlive("sess-1", []string{"b"}))
	want("a at t0+6s, 6s old", 3, p.ProcessAlive("sess-1", []string{"a"}))
}

// TestProbeCoalescesConcurrentCallers (j): callers that ask the same session at
// the same time share one exec, whether they joined the probe or arrived after
// it published. Run under -race.
func TestProbeCoalescesConcurrentCallers(t *testing.T) {
	p, fake, _, _ := newMemoryProvider("sess-1")
	g := newGate()
	g.install(fake)

	const callers = 12
	var wg sync.WaitGroup
	results := make(chan bool, callers)
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results <- p.IsRunning("sess-1")
		}()
	}
	g.waitEntered(t, 1)
	// The leader is in the pod, so its flight is registered: runFlight starts
	// only after the flight is appended under the lock, and it stays registered
	// until the gate is released. Every other caller joined it or is about to
	// find its answer. A second flight here is a coalescing failure, not
	// something to wait out.
	p.probes.mu.Lock()
	flights := 0
	if e := p.probes.sessions["sess-1"]; e != nil {
		flights = len(e.flights)
	}
	p.probes.mu.Unlock()
	if flights != 1 {
		t.Errorf("flights = %d with the leader inside the pod, want 1", flights)
	}
	close(g.release)
	wg.Wait()
	close(results)
	for ok := range results {
		if !ok {
			t.Error("a caller read a live session as stopped")
		}
	}
	if n := probes(fake); n != 1 {
		t.Errorf("probes = %d for %d concurrent callers, want 1 (%s)", n, callers, execSummary(fake))
	}
}

// TestProbeWaiterKeepsOwnDeadline (j): a caller waiting behind a slow shared
// probe gives up at its own deadline, with "unknown", and neither stretches it
// nor cancels the probe the others wait on.
func TestProbeWaiterKeepsOwnDeadline(t *testing.T) {
	p, fake, _, _ := newMemoryProvider("sess-1")
	g := newGate()
	g.install(fake)

	leader := make(chan bool, 1)
	go func() { leader <- p.IsRunning("sess-1") }()
	g.waitEntered(t, 1)

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, answered := p.askSession(ctx, "sess-1", nil, false)
	if answered {
		t.Error("a caller whose deadline passed was answered")
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("the waiter took %v: its own deadline was stretched by the slow probe", d)
	}

	close(g.release)
	select {
	case ok := <-leader:
		if !ok {
			t.Error("the probe the waiter abandoned was canceled: the leader read a live session as stopped")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the leader never got its answer")
	}
	if n := probes(fake); n != 1 {
		t.Errorf("probes = %d, want 1: the abandoned waiter must not have started another", n)
	}
}

// TestFreshReaderNeverJoinsAnEarlierProbe: a reader that acts on the answer asks
// the pod after it asked, so it does not wait behind a probe that left before.
func TestFreshReaderNeverJoinsAnEarlierProbe(t *testing.T) {
	p, fake, _, _ := newMemoryProvider("sess-1")
	g := newGate()
	g.install(fake)

	first := make(chan bool, 1)
	go func() { first <- p.IsRunning("sess-1") }()
	g.waitEntered(t, 1)

	fresh := make(chan bool, 1)
	go func() { fresh <- p.isRunningFresh("sess-1") }()
	g.waitEntered(t, 1) // the fresh reader started a probe of its own
	close(g.release)
	for _, c := range []chan bool{first, fresh} {
		select {
		case ok := <-c:
			if !ok {
				t.Error("a reader saw a live session as stopped")
			}
		case <-time.After(10 * time.Second):
			t.Fatal("a reader never got its answer")
		}
	}
	if n := probes(fake); n != 2 {
		t.Errorf("probes = %d, want 2: the fresh reader must run its own", n)
	}
}

// TestProbeMemoryOlderAnswerDoesNotReplaceNewer: probes that finish out of
// order leave the answer of the one that started last.
func TestProbeMemoryOlderAnswerDoesNotReplaceNewer(t *testing.T) {
	p, fake, _, clock := newMemoryProvider("sess-1")
	g := newGate()
	g.install(fake)

	slow := make(chan bool, 1)
	go func() { slow <- p.IsRunning("sess-1") }() // starts first, finishes last
	slowOwn := g.waitEntered(t, 1)[0]
	clock.Advance(time.Second)
	started := clock.Now()
	fast := make(chan bool, 1)
	go func() { fast <- p.isRunningFresh("sess-1") }() // starts later, finishes first
	fastOwn := g.waitEntered(t, 1)[0]
	close(fastOwn)
	<-fast
	close(slowOwn)
	<-slow

	p.probes.mu.Lock()
	defer p.probes.mu.Unlock()
	snap := p.probes.sessions["sess-1"].snap
	if snap == nil || !snap.readAt.Equal(started) {
		t.Errorf("snapshot = %+v, want the one read at the later probe's start %v", snap, started)
	}
}

// TestProbeMemorySweepsExpiredEntries: an entry nothing waits on and whose
// answer has expired does not outlive the next published answer.
func TestProbeMemorySweepsExpiredEntries(t *testing.T) {
	p, _, _, clock := newMemoryProvider("sess-1", "sess-2")
	p.IsRunning("sess-1")
	clock.Advance(probeMemoryTTL)
	p.IsRunning("sess-2")
	p.probes.mu.Lock()
	defer p.probes.mu.Unlock()
	if _, ok := p.probes.sessions["sess-1"]; ok {
		t.Error("the expired entry of sess-1 was not pruned")
	}
	if _, ok := p.probes.sessions["sess-2"]; !ok {
		t.Error("the entry of sess-2 is missing")
	}
}

// TestSeamBackedDriveVerbsReadFreshGate: the verbs aimed at a session are gated
// on a fresh has-session, never on the memory: with a yes remembered and tmux
// gone, the verb is a no-op and sends nothing.
func TestSeamBackedDriveVerbsReadFreshGate(t *testing.T) {
	fake, alive := newProbeFake("sess-1")
	sp := newSeamBackedForTest(fake)
	if !sp.IsRunning("sess-1") {
		t.Fatal("IsRunning = false")
	}
	alive["sess-1"] = false
	before := fake.execCount()
	if err := sp.Nudge("sess-1", runtime.TextContent("wake up")); err != nil {
		t.Errorf("Nudge with tmux dead = %v, want nil", err)
	}
	if got := fake.execCountBy("tmux", "send-keys"); got != 0 {
		t.Errorf("Nudge sent keys %d times to a session whose tmux is gone", got)
	}
	if n := fake.execCount() - before; n != 1 {
		t.Errorf("the gate made %d execs, want 1 fresh probe (%s)", n, execSummary(fake))
	}
}
