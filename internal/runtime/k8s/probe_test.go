package k8s

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	execerr "k8s.io/client-go/util/exec"

	"github.com/gastownhall/gascity/internal/runtime"
)

// probeKey is the fake's key for the probe's own exec.
func probeCmd() []string { return []string{"sh", "-s"} }

// probeAnswer renders the lines a healthy probe prints for names found (rc 0)
// or not found (rc 1), with the given window and attach output.
func probeAnswer(hasRC int, win, att string, procRCs ...int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%shas %d\n%swin-begin\n%s%swin 0\n%satt-begin\n%s%satt 0\n", probeMarker, hasRC, probeMarker, win, probeMarker, probeMarker, att, probeMarker)
	for i, rc := range procRCs {
		fmt.Fprintf(&b, "%sproc %d %d\n", probeMarker, i+1, rc)
	}
	b.WriteString(probeMarker + "end\n")
	return b.String()
}

// stoppedContainer makes the pod's agent container known and not running.
func stoppedContainer(pod *corev1.Pod) {
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{
		Name:  "agent",
		State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 1}},
	}}
}

// askAll puts the five questions to the provider and returns what each says.
type fiveAnswers struct {
	running, attached, alive bool
	activity                 time.Time
	peek                     string
	liveness                 runtime.Liveness
	livenessErr              error
}

func askAll(p *Provider, name string) fiveAnswers {
	var a fiveAnswers
	a.running = p.IsRunning(name)
	a.attached = p.IsAttached(name)
	a.alive = p.ProcessAlive(name, []string{"worker"})
	a.activity, _ = p.GetLastActivity(name)
	a.peek, _ = p.Peek(name, 20)
	a.liveness, a.livenessErr = p.ObserveLivenessWithError(name, []string{"worker"})
	return a
}

// TestStatusNegativesAnswerWithoutExec: a pod's own status settles a session
// that is absent, not Running, being deleted, or whose agent container has
// stopped: every question answers its negative with no exec at all.
func TestStatusNegativesAnswerWithoutExec(t *testing.T) {
	now := metav1.NewTime(time.Unix(probeActivity, 0))
	cases := map[string]func(*fakeK8sOps){
		"no pod": func(*fakeK8sOps) {},
		"pod not running": func(f *fakeK8sOps) {
			addFailedPod(f, "sess-1", "sess-1")
		},
		"pod being deleted": func(f *fakeK8sOps) {
			addProbePod(f, "sess-1")
			f.pods["sess-1"].DeletionTimestamp = &now
		},
		"agent container stopped": func(f *fakeK8sOps) {
			addProbePod(f, "sess-1")
			stoppedContainer(f.pods["sess-1"])
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			fake, _ := newProbeFake()
			setup(fake)
			p := newProviderWithOps(fake)
			got := askAll(p, "sess-1")
			if got.running || got.attached || got.alive || !got.activity.IsZero() || got.peek != "" {
				t.Errorf("answers = %+v, want every negative", got)
			}
			if got.liveness != (runtime.Liveness{}) || got.livenessErr != nil {
				t.Errorf("ObserveLivenessWithError = %+v, %v; want the zero observation and no error", got.liveness, got.livenessErr)
			}
			if n := fake.execCount(); n != 0 {
				t.Errorf("%d execs for a status negative (%s), want 0", n, execSummary(fake))
			}
		})
	}
}

// TestUnknownContainerStatusStillExecs: a pod that is Running but whose status
// has no entry for the agent container yet proves nothing; the probe asks.
func TestUnknownContainerStatusStillExecs(t *testing.T) {
	fake, _ := newProbeFake()
	addRunningPod(fake, "sess-1", "sess-1") // no container statuses
	fake.setExecResult("sess-1", probeCmd(), probeAnswer(0, "1709300000\n", "1\n"), nil)
	p := newProviderWithOps(fake)
	if !p.IsRunning("sess-1") {
		t.Fatal("IsRunning = false for a Running pod whose tmux answers")
	}
	if n := fake.execCountBy("sh", "-s"); n != 1 {
		t.Errorf("probes = %d, want 1 (%s)", n, execSummary(fake))
	}
	pod, verdict, err := p.servingPod(t.Context(), "sess-1")
	if err != nil || pod == nil || verdict != podUnknownContainer {
		t.Errorf("servingPod = %v, %v, %v; want the pod and podUnknownContainer", pod, verdict, err)
	}
}

func TestServingPodVerdicts(t *testing.T) {
	now := metav1.NewTime(time.Unix(probeActivity, 0))
	tests := []struct {
		name  string
		setup func(*fakeK8sOps)
		want  podVerdict
	}{
		{"absent", func(*fakeK8sOps) {}, podAbsent},
		{"not serving", func(f *fakeK8sOps) { addFailedPod(f, "sess-1", "sess-1") }, podNotServing},
		{"deleting", func(f *fakeK8sOps) { addProbePod(f, "sess-1"); f.pods["sess-1"].DeletionTimestamp = &now }, podNotServing},
		{"container stopped", func(f *fakeK8sOps) { addProbePod(f, "sess-1"); stoppedContainer(f.pods["sess-1"]) }, containerStopped},
		{"serving", func(f *fakeK8sOps) { addProbePod(f, "sess-1") }, podServing},
		{"unknown container", func(f *fakeK8sOps) { addRunningPod(f, "sess-1", "sess-1") }, podUnknownContainer},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fake := newFakeK8sOps()
			tc.setup(fake)
			pod, got, err := newProviderWithOps(fake).servingPod(t.Context(), "sess-1")
			if err != nil || got != tc.want {
				t.Fatalf("verdict = %v (err %v), want %v", got, err, tc.want)
			}
			if (pod != nil) != tc.want.canExec() {
				t.Errorf("pod = %v for verdict %v", pod, got)
			}
		})
	}
}

// TestServingPodListFailureIsNotAbsence: a failed pod read is an error, never
// "no pod", so no question turns a flaky API server into a stopped session.
func TestServingPodListFailureIsNotAbsence(t *testing.T) {
	fake, _ := newProbeFake("sess-1")
	fake.listErr = errors.New("apiserver unavailable")
	p := newProviderWithOps(fake)
	if _, _, err := p.servingPod(t.Context(), "sess-1"); err == nil {
		t.Fatal("servingPod swallowed a list failure")
	}
	if _, err := p.ObserveLivenessWithError("sess-1", nil); !errors.Is(err, runtime.ErrRuntimeUnavailable) {
		t.Errorf("ObserveLivenessWithError error = %v, want ErrRuntimeUnavailable", err)
	}
}

// TestDeletingPodIsNotRunning is the one deliberate change of value: a pod
// being deleted whose tmux still answers used to be "running" for IsRunning. It
// no longer is, as it never was for ProcessAlive and firstRunningPod.
func TestDeletingPodIsNotRunning(t *testing.T) {
	fake, _ := newProbeFake("sess-1")
	p := newProviderWithOps(fake)
	if !p.IsRunning("sess-1") {
		t.Fatal("precondition: the pod is serving and tmux answers")
	}
	now := metav1.NewTime(time.Unix(probeActivity, 0))
	fake.pods["sess-1"].DeletionTimestamp = &now
	if p.IsRunning("sess-1") {
		t.Error("IsRunning = true for a pod being deleted")
	}
}

// TestProbeSeesDeadTmuxInServingPod: the container is up and tmux is gone; the
// probe reads that on the first question.
func TestProbeSeesDeadTmuxInServingPod(t *testing.T) {
	fake, alive := newProbeFake("sess-1")
	alive["sess-1"] = false
	p := newProviderWithOps(fake)
	got := askAll(p, "sess-1")
	if got.running || got.attached || got.alive || !got.activity.IsZero() {
		t.Errorf("answers = %+v, want every negative with tmux dead", got)
	}
	if got.liveness != (runtime.Liveness{}) || got.livenessErr != nil {
		t.Errorf("ObserveLivenessWithError = %+v, %v; want the definitive zero observation", got.liveness, got.livenessErr)
	}
}

// TestProbeTransportErrorIsUnknownAndNotRemembered: an exec that never ran says
// nothing about the session. The boolean questions answer false, the observer
// answers ErrRuntimeUnavailable after two attempts, and the next question asks
// again rather than reusing the failure.
func TestProbeTransportErrorIsUnknownAndNotRemembered(t *testing.T) {
	fake, _ := newProbeFake("sess-1")
	p := newProviderWithOps(fake)
	fake.setExecResult("sess-1", probeCmd(), "", errors.New("exec transport failed"))

	if p.IsRunning("sess-1") || p.IsAttached("sess-1") {
		t.Error("a transport error read as a running or attached session")
	}
	before := fake.execCountBy("sh", "-s")
	live, err := p.ObserveLivenessWithError("sess-1", []string{"worker"})
	if !errors.Is(err, runtime.ErrRuntimeUnavailable) || live != (runtime.Liveness{}) {
		t.Fatalf("ObserveLivenessWithError = %+v, %v; want unknown with ErrRuntimeUnavailable", live, err)
	}
	if n := fake.execCountBy("sh", "-s") - before; n != livenessProbeAttempts {
		t.Errorf("observer made %d attempts, want %d", n, livenessProbeAttempts)
	}

	// The failure is not kept: once the exec answers, the answer is the pod's.
	fake.mu.Lock()
	delete(fake.execErr, execKey("sess-1", probeCmd()))
	fake.mu.Unlock()
	if !p.IsRunning("sess-1") {
		t.Error("IsRunning stayed false after the exec recovered")
	}
}

// TestProbeTruncatedOutputIsUnknown: output cut anywhere before `end` is not an
// answer. A cut inside the attach section must not read as "detached".
func TestProbeTruncatedOutputIsUnknown(t *testing.T) {
	full := probeAnswer(0, "1709300000\n", "1\n", 0)
	cuts := map[string]string{
		"empty":            "",
		"inside has":       probeMarker + "ha",
		"after has":        probeMarker + "has 0\n",
		"inside windows":   probeMarker + "has 0\n" + probeMarker + "win-begin\n17093",
		"before att close": probeMarker + "has 0\n" + probeMarker + "win-begin\n1\n" + probeMarker + "win 0\n" + probeMarker + "att-begin\n1\n",
		"before end":       strings.TrimSuffix(full, probeMarker+"end\n"),
	}
	for name, out := range cuts {
		t.Run(name, func(t *testing.T) {
			fake, _ := newProbeFake("sess-1")
			fake.setExecResult("sess-1", probeCmd(), out, nil)
			p := newProviderWithOps(fake)
			if p.IsRunning("sess-1") {
				t.Error("IsRunning = true on a truncated answer")
			}
			if p.IsAttached("sess-1") {
				t.Error("IsAttached = true on a truncated answer")
			}
			if got, _ := p.GetLastActivity("sess-1"); !got.IsZero() {
				t.Errorf("GetLastActivity = %v on a truncated answer, want zero", got)
			}
			live, err := p.ObserveLivenessWithError("sess-1", []string{"worker"})
			if !errors.Is(err, runtime.ErrRuntimeUnavailable) {
				t.Errorf("ObserveLivenessWithError error = %v, want ErrRuntimeUnavailable", err)
			}
			if live.Alive {
				t.Errorf("ObserveLivenessWithError = %+v, want not alive", live)
			}
		})
	}
	t.Run("process section missing keeps what tmux said", func(t *testing.T) {
		fake, _ := newProbeFake("sess-1")
		fake.setExecResult("sess-1", probeCmd(), strings.TrimSuffix(full, probeMarker+"proc 1 0\n"+probeMarker+"end\n"), nil)
		live, err := newProviderWithOps(fake).ObserveLivenessWithError("sess-1", []string{"worker"})
		if !errors.Is(err, runtime.ErrRuntimeUnavailable) || !live.Running || live.Alive {
			t.Errorf("ObserveLivenessWithError = %+v, %v; want running, not alive, ErrRuntimeUnavailable", live, err)
		}
	})
}

// TestProbeShellMissingIsUnknown: a pod without `sh` answers the exec with an
// exit status 126 or 127 and no marker. That is the probe failing, not tmux
// being absent.
func TestProbeShellMissingIsUnknown(t *testing.T) {
	for _, code := range []int{126, 127} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			fake, _ := newProbeFake("sess-1")
			fake.setExecResult("sess-1", probeCmd(), "", execerr.CodeExitError{Err: errors.New("sh: not found"), Code: code})
			p := newProviderWithOps(fake)
			if p.IsRunning("sess-1") {
				t.Error("IsRunning = true although the shell did not run")
			}
			before := fake.execCountBy("sh", "-s")
			live, err := p.ObserveLivenessWithError("sess-1", nil)
			if !errors.Is(err, runtime.ErrRuntimeUnavailable) || live != (runtime.Liveness{}) {
				t.Errorf("ObserveLivenessWithError = %+v, %v; want unknown with ErrRuntimeUnavailable, never absence", live, err)
			}
			if n := fake.execCountBy("sh", "-s") - before; n != 1 {
				t.Errorf("a shell that exited non-zero was asked %d times, want 1", n)
			}
		})
	}
}

// TestProbeNamesNotInShellCommandLine: the script and the names travel on
// standard input, so no process command line contains a name pgrep looks for.
func TestProbeNamesNotInShellCommandLine(t *testing.T) {
	fake, _ := newProbeFake("sess-1")
	p := newProviderWithOps(fake)
	names := []string{"agent-binary", "it's a name", "$(touch /tmp/x)"}
	if !p.ProcessAlive("sess-1", names) {
		t.Fatal("ProcessAlive = false with pgrep finding the names")
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	var probe *fakeCall
	for i := range fake.calls {
		if fake.calls[i].method == "execInPod" {
			probe = &fake.calls[i]
		}
	}
	if probe == nil {
		t.Fatal("no exec recorded")
	}
	if got := strings.Join(probe.cmd, " "); got != "sh -s" {
		t.Errorf("command line = %q, want %q", got, "sh -s")
	}
	for _, n := range names {
		if strings.Contains(strings.Join(probe.cmd, " "), n) {
			t.Errorf("name %q is in the command line", n)
		}
	}
	if !strings.Contains(probe.stdin, "set -- 'agent-binary' 'it'\\''s a name' '$(touch /tmp/x)'\n") {
		t.Errorf("names are not quoted on the first line of stdin:\n%s", probe.stdin)
	}
	if !strings.Contains(probe.stdin, `"$$"`) {
		t.Error("the script does not leave the shell's own PID out of pgrep's answer")
	}
	if strings.Contains(probe.stdin, "pgrep -f -- '") {
		t.Error("a name is inlined in a pgrep command instead of read from the positional parameters")
	}
}

// TestProbeAttachedKeepsExactOne: two attached clients read as not attached, the
// comparison IsAttached has always made.
func TestProbeAttachedKeepsExactOne(t *testing.T) {
	for att, want := range map[string]bool{"1\n": true, "0\n": false, "2\n": false, "\n": false} {
		fake, _ := newProbeFake("sess-1")
		fake.setExecResult("sess-1", probeCmd(), probeAnswer(0, "1709300000\n", att), nil)
		if got := newProviderWithOps(fake).IsAttached("sess-1"); got != want {
			t.Errorf("IsAttached with #{session_attached}=%q = %v, want %v", strings.TrimSpace(att), got, want)
		}
	}
}

// TestProbeProcessMatchesAnyName: ProcessAlive and the observer find the session
// alive when any one name is found, and a zombie when none is.
func TestProbeProcessMatchesAnyName(t *testing.T) {
	fake, _ := newProbeFake("sess-1")
	p := newProviderWithOps(fake)
	clock := newTestClock()
	p.now = clock.Now
	fake.setExecResult("sess-1", probeCmd(), probeAnswer(0, "1709300000\n", "1\n", 1, 0), nil)
	if !p.ProcessAlive("sess-1", []string{"a", "b"}) {
		t.Error("ProcessAlive = false with the second name found")
	}
	// A name that was found is kept for probeMemoryTTL: a process that dies is
	// seen at the first read after that (REQ-007), never from an answer that
	// found nothing.
	clock.Advance(probeMemoryTTL)
	fake.setExecResult("sess-1", probeCmd(), probeAnswer(0, "1709300000\n", "1\n", 1, 1), nil)
	if p.ProcessAlive("sess-1", []string{"a", "b"}) {
		t.Error("ProcessAlive = true with no name found")
	}
	live, err := p.ObserveLivenessWithError("sess-1", []string{"a", "b"})
	if err != nil || !live.Running || live.Alive {
		t.Errorf("ObserveLivenessWithError = %+v, %v; want a running zombie", live, err)
	}
	// Blank names are skipped by the observer, as before: none is asked.
	fake.setExecResult("sess-1", probeCmd(), probeAnswer(0, "1709300000\n", "1\n"), nil)
	if live, err = p.ObserveLivenessWithError("sess-1", []string{" "}); err != nil || !live.Running || live.Alive {
		t.Errorf("ObserveLivenessWithError(blank) = %+v, %v; want running, not alive", live, err)
	}
}

func TestParseProbeRejects(t *testing.T) {
	good := probeAnswer(0, "1709300000\n", "1\n", 0)
	if _, err := parseProbe(good, 1); err != nil {
		t.Fatalf("parseProbe(good) = %v", err)
	}
	bad := map[string]string{
		"extra line after end":    good + "noise\n",
		"unknown rc":              strings.Replace(good, "has 0", "has x", 1),
		"negative rc":             strings.Replace(good, "has 0", "has -1", 1),
		"rc too large":            strings.Replace(good, "has 0", "has 256", 1),
		"two fields":              strings.Replace(good, "has 0", "has 0 0", 1),
		"proc out of order":       strings.Replace(good, "proc 1 0", "proc 2 0", 1),
		"marker glued to output":  strings.Replace(good, "1709300000\n"+probeMarker+"win 0", "1709300000"+probeMarker+"win 0", 1),
		"noise before has":        "login banner\n" + good,
		"wrong marker order":      probeMarker + "win-begin\n" + good,
		"missing proc for a name": strings.Replace(good, probeMarker+"proc 1 0\n", "", 1),
	}
	for name, out := range bad {
		if _, err := parseProbe(out, 1); err == nil {
			t.Errorf("%s: parseProbe accepted %q", name, out)
		}
	}
	// Carriage returns (a pty) and blank lines are not defects.
	if _, err := parseProbe(strings.ReplaceAll(good, "\n", "\r\n")+"\n\n", 1); err != nil {
		t.Errorf("parseProbe with CRLF = %v", err)
	}
}

// TestProbeScriptRunsUnderSh runs the script itself under a real `sh -s`, with
// stub tmux and pgrep programs, and reads it back with parseProbe: the quoting,
// the exit-code lines and the always-zero exit are properties of the shell, not
// of the Go that wrote them.
func TestProbeScriptRunsUnderSh(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh")
	}
	dir := t.TempDir()
	argsFile := filepath.Join(dir, "pgrep-args")
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write("tmux", `case "$1" in
has-session) exit "${STUB_HAS:-0}" ;;
list-windows) echo 1709200000; echo 1709300000 ;;
display-message) echo 1 ;;
esac
`)
	// pgrep finds only the name "found"; it records its arguments.
	write("pgrep", fmt.Sprintf(`printf '%%s\n' "$*" >> %q
[ "$3" = found ] && echo 4242
exit 0
`, argsFile))

	run := func(t *testing.T, has string, names []string) (podProbe, string) {
		t.Helper()
		cmd := exec.Command("sh", "-s")
		cmd.Env = []string{"PATH=" + dir + ":/usr/bin:/bin", "STUB_HAS=" + has}
		cmd.Stdin = strings.NewReader(probeScript(names))
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("sh -s exited non-zero: %v\n%s", err, out)
		}
		r, err := parseProbe(string(out), len(names))
		if err != nil {
			t.Fatalf("parseProbe: %v\n%s", err, out)
		}
		return r, string(out)
	}

	t.Run("alive", func(t *testing.T) {
		names := []string{"found", "it's", "$(touch " + filepath.Join(dir, "pwned") + ")", ""}
		r, out := run(t, "0", names)
		if r.has != 0 || r.win != 0 || r.att != 0 || strings.TrimSpace(r.attOut) != "1" {
			t.Errorf("probe = %+v\n%s", r, out)
		}
		if got := r.activity(); !got.Equal(time.Unix(1709300000, 0)) {
			t.Errorf("activity = %v, want the newest window", got)
		}
		if want := []int{0, 1, 1, 1}; fmt.Sprint(r.procs) != fmt.Sprint(want) {
			t.Errorf("procs = %v, want %v", r.procs, want)
		}
		if _, err := os.Stat(filepath.Join(dir, "pwned")); err == nil {
			t.Error("a process name was executed by the shell")
		}
		args, _ := os.ReadFile(argsFile)
		for _, want := range []string{"-f -- found", "-f -- it's", "-f -- $(touch "} {
			if !strings.Contains(string(args), want) {
				t.Errorf("pgrep was not called with %q; calls:\n%s", want, args)
			}
		}
	})
	t.Run("tmux dead", func(t *testing.T) {
		r, out := run(t, "1", []string{"found"})
		if r.has != 1 {
			t.Errorf("has = %d, want 1\n%s", r.has, out)
		}
	})
	t.Run("tmux missing", func(t *testing.T) {
		cmd := exec.Command("sh", "-s")
		empty := t.TempDir()
		cmd.Env = []string{"PATH=" + empty}
		cmd.Stdin = strings.NewReader(probeScript(nil))
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("sh -s exited non-zero: %v", err)
		}
		r, err := parseProbe(string(out), 0)
		if err != nil || r.has == 0 {
			t.Errorf("probe = %+v, %v; want tmux's failure as a non-zero has", r, err)
		}
	})
}

// TestPeekDoesNotReadThePodTwice: Peek reads the pod's status once and drives
// capture-pane in that pod.
func TestPeekDoesNotReadThePodTwice(t *testing.T) {
	fake, _ := newProbeFake("sess-1")
	p := newProviderWithOps(fake)
	got, err := p.Peek("sess-1", 20)
	if err != nil || got != "pane text\n" {
		t.Fatalf("Peek = %q, %v", got, err)
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	lists := 0
	for _, c := range fake.calls {
		if c.method == "listPods" {
			lists++
		}
	}
	if lists != 1 {
		t.Errorf("Peek listed pods %d times, want 1", lists)
	}
}

// TestCachedNegativeIsConfirmedByDirectList: the informer says the agent
// container stopped, a lagging watch; the direct list says it runs. The pod is
// serving, and one direct list decided it. A cached positive costs no list.
func TestCachedNegativeIsConfirmedByDirectList(t *testing.T) {
	stale := informerPod("pod-probe", corev1.PodRunning)
	stoppedContainer(&stale)
	p, fake, _, _ := informerProvider(t, stale)
	live := informerPod("pod-probe", corev1.PodRunning)
	live.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "agent", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}}
	fake.pods["pod-probe"] = &live

	if !p.IsRunning("probe") {
		t.Fatal("IsRunning = false: the cached negative was not confirmed by a direct list")
	}
	if n := countCalls(fake, "listPods"); n != 1 {
		t.Errorf("direct lists = %d, want 1", n)
	}

	p2, fake2, _, _ := informerProvider(t, live)
	fake2.pods["pod-probe"] = &live
	if !p2.IsRunning("probe") {
		t.Fatal("IsRunning = false for a cached serving pod")
	}
	if n := countCalls(fake2, "listPods"); n != 0 {
		t.Errorf("a cached positive made %d direct lists, want 0", n)
	}
}

func countCalls(f *fakeK8sOps, method string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if c.method == method {
			n++
		}
	}
	return n
}
