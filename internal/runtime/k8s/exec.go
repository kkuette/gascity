package k8s

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"
	execerr "k8s.io/client-go/util/exec"

	"github.com/gastownhall/gascity/internal/shellquote"
)

// k8sOps abstracts Kubernetes API calls for testability.
// Same pattern as tmux provider's startOps: separates API calls from
// provider logic so unit tests use a fake implementation.
type k8sOps interface {
	createPod(ctx context.Context, pod *corev1.Pod) (*corev1.Pod, error)
	getPod(ctx context.Context, name string) (*corev1.Pod, error)
	deletePod(ctx context.Context, name string, grace int64) error
	listPods(ctx context.Context, selector string, fieldSelector string) ([]corev1.Pod, error)
	execInPod(ctx context.Context, pod, container string, cmd []string, stdin io.Reader) (string, error)
}

// realK8sOps wraps a Kubernetes clientset and REST config for real API calls.
type realK8sOps struct {
	clientset  kubernetes.Interface
	restConfig *rest.Config
	namespace  string
}

func (r *realK8sOps) createPod(ctx context.Context, pod *corev1.Pod) (*corev1.Pod, error) {
	return r.clientset.CoreV1().Pods(r.namespace).Create(ctx, pod, metav1.CreateOptions{})
}

func (r *realK8sOps) getPod(ctx context.Context, name string) (*corev1.Pod, error) {
	return r.clientset.CoreV1().Pods(r.namespace).Get(ctx, name, metav1.GetOptions{})
}

func (r *realK8sOps) deletePod(ctx context.Context, name string, grace int64) error {
	return r.clientset.CoreV1().Pods(r.namespace).Delete(ctx, name, metav1.DeleteOptions{
		GracePeriodSeconds: &grace,
	})
}

func (r *realK8sOps) listPods(ctx context.Context, selector string, fieldSelector string) ([]corev1.Pod, error) {
	opts := metav1.ListOptions{LabelSelector: selector}
	if fieldSelector != "" {
		opts.FieldSelector = fieldSelector
	}
	list, err := r.clientset.CoreV1().Pods(r.namespace).List(ctx, opts)
	if err != nil {
		return nil, err
	}
	return list.Items, nil
}

func (r *realK8sOps) execInPod(ctx context.Context, pod, container string, cmd []string, stdin io.Reader) (string, error) {
	req := r.clientset.CoreV1().RESTClient().
		Post().
		Resource("pods").
		Name(pod).
		Namespace(r.namespace).
		SubResource("exec").
		VersionedParams(&corev1.PodExecOptions{
			Container: container,
			Command:   cmd,
			Stdin:     stdin != nil,
			Stdout:    true,
			Stderr:    true,
		}, scheme.ParameterCodec)

	exec, err := remotecommand.NewSPDYExecutor(r.restConfig, "POST", req.URL())
	if err != nil {
		return "", fmt.Errorf("creating SPDY executor: %w", err)
	}

	var stdout, stderr bytes.Buffer
	streamOpts := remotecommand.StreamOptions{
		Stdout: &stdout,
		Stderr: &stderr,
	}
	if stdin != nil {
		streamOpts.Stdin = stdin
	}

	if err := exec.StreamWithContext(ctx, streamOpts); err != nil {
		errMsg := strings.TrimSpace(stderr.String())
		if errMsg != "" {
			return stdout.String(), fmt.Errorf("exec in pod %s: %s: %w", pod, errMsg, err)
		}
		return stdout.String(), fmt.Errorf("exec in pod %s: %w", pod, err)
	}
	return stdout.String(), nil
}

// fakeK8sOps is an in-memory test double with spy capabilities.
// Records all calls for assertions and returns configurable results.
//
// The mutex guards calls, pods, execOutput and execErr so tests can drive the
// provider from several goroutines under -race. Tests that read or write those
// fields directly do so from a single goroutine, before or after the calls
// under test. The mutex is never held while execFunc runs.
type fakeK8sOps struct {
	mu    sync.Mutex
	pods  map[string]*corev1.Pod
	calls []fakeCall

	// Configurable behaviors.
	execOutput map[string]string                              // pod+cmd key → stdout
	execErr    map[string]error                               // pod+cmd key → error
	execFunc   func(pod string, cmd []string) (string, error) // dynamic override, checked first
	createErr  error
	deleteErr  error
	getErr     error
	listErr    error

	// stdinLimit caps what execInPod reads from stdin; zero means
	// fakeExecStdinLimit. A test sets it before driving the fake.
	stdinLimit int64
}

// fakeExecStdinLimit is the most standard input a single fakeK8sOps.execInPod
// call reads before it fails (8 MiB, the floor of the rule below). The fake
// keeps every stream in memory, so a test that hands the provider a directory
// it did not create (a host path such as /workspace) would otherwise fill the
// memory of the test process. The value is the smallest power of two that is
// at least 16 times the largest stream a test of this package sends, floored
// at 8 MiB. The largest stream measured over the whole package was 5632 bytes,
// so the floor applies.
const fakeExecStdinLimit = 8 << 20

type fakeCall struct {
	method    string
	pod       string
	container string
	cmd       []string
	selector  string
	stdin     string
}

func newFakeK8sOps() *fakeK8sOps {
	return &fakeK8sOps{
		pods:       make(map[string]*corev1.Pod),
		execOutput: make(map[string]string),
		execErr:    make(map[string]error),
	}
}

func (f *fakeK8sOps) record(method, pod string, cmd []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, fakeCall{method: method, pod: pod, cmd: cmd})
}

// execCount returns how many execInPod calls the fake has recorded.
func (f *fakeK8sOps) execCount() int {
	return f.execCountBy()
}

// execCountBy returns how many recorded execInPod calls run a command whose
// leading arguments equal prefix. With no prefix it counts every execInPod call.
func (f *fakeK8sOps) execCountBy(prefix ...string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if c.method != "execInPod" || len(c.cmd) < len(prefix) {
			continue
		}
		match := true
		for i, want := range prefix {
			if c.cmd[i] != want {
				match = false
				break
			}
		}
		if match {
			n++
		}
	}
	return n
}

func (f *fakeK8sOps) createPod(_ context.Context, pod *corev1.Pod) (*corev1.Pod, error) {
	f.record("createPod", pod.Name, nil)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.createErr != nil {
		return nil, f.createErr
	}
	p := pod.DeepCopy()
	p.Status.Phase = corev1.PodRunning
	f.pods[pod.Name] = p
	return p, nil
}

func (f *fakeK8sOps) getPod(_ context.Context, name string) (*corev1.Pod, error) {
	f.record("getPod", name, nil)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.getErr != nil {
		return nil, f.getErr
	}
	p, ok := f.pods[name]
	if !ok {
		return nil, fmt.Errorf("pod %q not found", name)
	}
	return p.DeepCopy(), nil
}

func (f *fakeK8sOps) deletePod(_ context.Context, name string, _ int64) error {
	f.record("deletePod", name, nil)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.deleteErr != nil {
		return f.deleteErr
	}
	delete(f.pods, name)
	return nil
}

func (f *fakeK8sOps) listPods(_ context.Context, selector string, fieldSelector string) ([]corev1.Pod, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, fakeCall{method: "listPods", selector: selector})
	if f.listErr != nil {
		return nil, f.listErr
	}

	// Parse label selector to filter pods.
	var result []corev1.Pod
	for _, p := range f.pods {
		if matchesSelector(p, selector) && matchesFieldSelector(p, fieldSelector) {
			result = append(result, *p.DeepCopy())
		}
	}
	return result, nil
}

func (f *fakeK8sOps) execInPod(_ context.Context, pod, container string, cmd []string, stdin io.Reader) (string, error) {
	call := fakeCall{method: "execInPod", pod: pod, container: container, cmd: cmd}
	if stdin != nil {
		limit := f.stdinLimit
		if limit <= 0 {
			limit = fakeExecStdinLimit
		}
		// Read one byte past the limit: that byte is the proof of overflow,
		// and an endless reader still stops here.
		data, err := io.ReadAll(io.LimitReader(stdin, limit+1))
		if int64(len(data)) > limit {
			call.stdin = string(data[:limit])
			f.mu.Lock()
			f.calls = append(f.calls, call)
			f.mu.Unlock()
			return "", fmt.Errorf("fake exec stdin exceeded %d bytes: the test is streaming a directory it did not create (a host path such as /workspace?); give Start a t.TempDir() or a path under one that does not exist", limit)
		}
		if err == nil {
			call.stdin = string(data)
		}
	}
	f.mu.Lock()
	f.calls = append(f.calls, call)
	key := execKey(pod, cmd)
	err, errOK := f.execErr[key]
	out, outOK := f.execOutput[key]
	f.mu.Unlock()
	if isProbeCmd(cmd) {
		// A test that configured the probe's own answer gets exactly that,
		// ahead of the dynamic override; otherwise the script is played.
		switch {
		case errOK:
			return "", err
		case outOK:
			return out, nil
		}
		return f.emulateProbe(pod, call.stdin)
	}
	return f.answerExec(pod, cmd)
}

// answerExec is the configured answer for one command: the dynamic override
// first, then the per-command error or output, then success with no output.
func (f *fakeK8sOps) answerExec(pod string, cmd []string) (string, error) {
	f.mu.Lock()
	execFunc := f.execFunc
	key := execKey(pod, cmd)
	err, errOK := f.execErr[key]
	out, outOK := f.execOutput[key]
	f.mu.Unlock()
	if execFunc != nil {
		return execFunc(pod, cmd)
	}
	if errOK {
		return "", err
	}
	if outOK {
		return out, nil
	}
	return "", nil
}

// isProbeCmd reports whether cmd is the session probe's shell.
func isProbeCmd(cmd []string) bool {
	return len(cmd) == 2 && cmd[0] == "sh" && cmd[1] == "-s"
}

// emulateProbe plays the probe script (see probeScript) the way the pod's shell
// would, by asking the fake about each tmux and pgrep command the script runs
// and writing the lines the script writes. A test that configured the answer of
// `sh -s` itself skips this and gets exactly what it configured. A command that
// fails to run (an error that is not an exit status) fails the whole exec, as a
// transport failure does; a command that exits non-zero is that command's exit
// code. As in a real pod, with tmux dead the tmux commands after has-session
// fail too.
func (f *fakeK8sOps) emulateProbe(pod, script string) (string, error) {
	names, ok := probeScriptNames(script)
	if !ok {
		return "", fmt.Errorf("fake probe: cannot read process names from the script")
	}
	run := func(cmd ...string) (out string, rc int, err error) {
		out, err = f.answerExec(pod, cmd)
		if err == nil {
			return out, 0, nil
		}
		var exitErr execerr.ExitError
		if errors.As(err, &exitErr) && exitErr.Exited() {
			return out, exitErr.ExitStatus(), nil
		}
		return "", 0, err
	}

	var b strings.Builder
	_, hasRC, err := run("tmux", "has-session", "-t", tmuxSession)
	if err != nil {
		return "", err
	}
	fmt.Fprintf(&b, "%shas %d\n", probeMarker, hasRC)

	b.WriteString(probeMarker + "win-begin\n")
	winOut, winRC := "", 1
	if hasRC == 0 {
		if winOut, winRC, err = run("tmux", "list-windows", "-t", tmuxSession, "-F", "#{window_activity}"); err != nil {
			return "", err
		}
	}
	b.WriteString(winOut)
	fmt.Fprintf(&b, "%swin %d\n", probeMarker, winRC)

	b.WriteString(probeMarker + "att-begin\n")
	attOut, attRC := "", 1
	if hasRC == 0 {
		if attOut, attRC, err = run("tmux", "display-message", "-t", tmuxSession, "-p", "#{session_attached}"); err != nil {
			return "", err
		}
	}
	b.WriteString(attOut)
	fmt.Fprintf(&b, "%satt %d\n", probeMarker, attRC)

	for i, n := range names {
		_, rc, err := run("pgrep", "-f", n)
		if err != nil {
			return "", err
		}
		fmt.Fprintf(&b, "%sproc %d %d\n", probeMarker, i+1, rc)
	}
	b.WriteString(probeMarker + "end\n")
	return b.String(), nil
}

// probeScriptNames reads the process names from the script's first line.
func probeScriptNames(script string) ([]string, bool) {
	first, _, _ := strings.Cut(script, "\n")
	rest, ok := strings.CutPrefix(first, "set --")
	if !ok {
		return nil, false
	}
	return shellquote.Split(rest), true
}

// setExecResult configures the fake to return specific output for a pod+cmd combo.
// Clears any conflicting entry in the other map.
func (f *fakeK8sOps) setExecResult(pod string, cmd []string, output string, err error) { //nolint:unparam // pod varies by caller context
	f.mu.Lock()
	defer f.mu.Unlock()
	key := execKey(pod, cmd)
	if err != nil {
		f.execErr[key] = err
		delete(f.execOutput, key)
	} else {
		f.execOutput[key] = output
		delete(f.execErr, key)
	}
}

func execKey(pod string, cmd []string) string {
	return pod + ":" + strings.Join(cmd, " ")
}

// matchesSelector does simple label matching for the fake.
func matchesSelector(p *corev1.Pod, selector string) bool {
	if selector == "" {
		return true
	}
	for _, part := range strings.Split(selector, ",") {
		kv := strings.SplitN(strings.TrimSpace(part), "=", 2)
		if len(kv) != 2 {
			continue
		}
		if p.Labels[kv[0]] != kv[1] {
			return false
		}
	}
	return true
}

// matchesFieldSelector does simple field matching for the fake.
func matchesFieldSelector(p *corev1.Pod, fieldSelector string) bool {
	if fieldSelector == "" {
		return true
	}
	for _, part := range strings.Split(fieldSelector, ",") {
		kv := strings.SplitN(strings.TrimSpace(part), "=", 2)
		if len(kv) != 2 {
			continue
		}
		if kv[0] == "status.phase" {
			if string(p.Status.Phase) != kv[1] {
				return false
			}
		}
	}
	return true
}
