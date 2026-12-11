package k8s

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	execerr "k8s.io/client-go/util/exec"

	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/shellquote"
)

// podVerdict is what the pod's own status says about a session before any exec.
// The first three verdicts are definitive negatives that need no exec; the last
// two leave the question to one probe.
type podVerdict int

const (
	// podAbsent: no pod carries the session's label.
	podAbsent podVerdict = iota
	// podNotServing: pods exist but none is Running and not being deleted.
	podNotServing
	// containerStopped: the serving pod's agent container is known not running.
	containerStopped
	// podServing: the agent container is known running; the pod's identity (UID
	// and container ID) is available to anything that keeps an answer.
	podServing
	// podUnknownContainer: the status has no agent container entry yet. That is
	// evidence of nothing: the question is probed and nothing is kept.
	podUnknownContainer
)

// canExec reports whether the verdict leaves a question for an exec to answer.
func (v podVerdict) canExec() bool {
	return v == podServing || v == podUnknownContainer
}

// servingPod reads the session's pod once and says what its status settles. A
// negative served by the informer is confirmed by one direct list before it is
// returned (a lagging watch must not report a live session stopped); a failed
// list is an error, never absence. The pod is nil unless the verdict can exec.
func (p *Provider) servingPod(ctx context.Context, name string) (*corev1.Pod, podVerdict, error) {
	label := SanitizeLabel(name)
	pods, err := p.servePods(ctx, "gc-session="+label, "", func(pods []corev1.Pod) bool {
		pod := firstRunningPod(pods)
		if pod == nil {
			return false
		}
		if running, known := agentContainerRunning(pod); known && !running {
			return false
		}
		return true
	})
	if err != nil {
		return nil, podAbsent, err
	}
	if len(pods) == 0 {
		return nil, podAbsent, nil
	}
	pod := firstRunningPod(pods)
	if pod == nil {
		return nil, podNotServing, nil
	}
	running, known := agentContainerRunning(pod)
	switch {
	case known && !running:
		return nil, containerStopped, nil
	case known:
		return pod, podServing, nil
	default:
		return pod, podUnknownContainer, nil
	}
}

// probeMarker prefixes every line the probe script writes about itself, so its
// answers cannot be mistaken for the output of the commands it runs.
const probeMarker = "@gcprobe "

// probeScriptBody is the fixed part of the probe script. It runs under `sh -s`:
// the script and the process names arrive on standard input, so no process
// command line contains a name pgrep looks for, and the shell's own PID ($$) is
// left out of pgrep's answer for the same reason. Every command writes its exit
// code after its output and the script itself always exits 0, so a non-zero
// exit of the exec means the shell did not run it. The marker `end` is the
// last line: without it the output was cut.
const probeScriptBody = `tmux has-session -t %[1]s </dev/null >/dev/null 2>&1
printf '@gcprobe has %%s\n' "$?"
printf '@gcprobe win-begin\n'
tmux list-windows -t %[1]s -F '#{window_activity}' </dev/null 2>/dev/null
printf '@gcprobe win %%s\n' "$?"
printf '@gcprobe att-begin\n'
tmux display-message -t %[1]s -p '#{session_attached}' </dev/null 2>/dev/null
printf '@gcprobe att %%s\n' "$?"
i=0
for n in "$@"; do
  i=$((i+1))
  found=1
  for pid in $(pgrep -f -- "$n" </dev/null 2>/dev/null); do
    if [ "$pid" != "$$" ]; then found=0; break; fi
  done
  printf '@gcprobe proc %%s %%s\n' "$i" "$found"
done
printf '@gcprobe end\n'
exit 0
`

// probeScript renders the script for names: a `set --` line that quotes each
// name, then the fixed body.
func probeScript(names []string) string {
	var b strings.Builder
	b.WriteString("set --")
	for _, n := range names {
		b.WriteByte(' ')
		b.WriteString(shellquote.Quote(n))
	}
	b.WriteByte('\n')
	fmt.Fprintf(&b, probeScriptBody, shellquote.Quote(tmuxSession))
	return b.String()
}

// podProbe is a complete, parsed answer of the probe script: the exit code of
// each command, the output of the two that have any, and one exit code per
// process name asked about (0: found).
type podProbe struct {
	hasOK  bool // the has section parsed (set even when a later section did not)
	has    int  // exit code of tmux has-session
	win    int  // exit code of tmux list-windows
	winOut string
	att    int // exit code of tmux display-message
	attOut string
	procs  []int
}

// found reports whether one of the asked process names was found.
func (r podProbe) found() bool {
	for _, rc := range r.procs {
		if rc == 0 {
			return true
		}
	}
	return false
}

// attached reports whether exactly one client is attached, the comparison
// IsAttached has always made ("2" reads as not attached).
func (r podProbe) attached() bool {
	return r.has == 0 && r.att == 0 && strings.TrimSpace(r.attOut) == "1"
}

// activity is the newest window activity, zero when tmux or the output did not
// give one.
func (r podProbe) activity() time.Time {
	if r.has != 0 || r.win != 0 {
		return time.Time{}
	}
	secs, err := runtime.LatestTmuxWindowActivity(r.winOut)
	if err != nil {
		return time.Time{}
	}
	return time.Unix(secs, 0)
}

// probeParseError says which section of the probe output was missing or malformed.
type probeParseError struct {
	stage  string
	reason string
}

func (e *probeParseError) Error() string {
	return fmt.Sprintf("probe output: %s section: %s", e.stage, e.reason)
}

// probeParser walks the output line by line.
type probeParser struct {
	lines []string
	pos   int
}

// next returns the next non-blank line, or false at the end.
func (s *probeParser) next() (string, bool) {
	for s.pos < len(s.lines) {
		line := strings.TrimRight(s.lines[s.pos], "\r")
		s.pos++
		if strings.TrimSpace(line) != "" {
			return line, true
		}
	}
	return "", false
}

// marker reads the next line as a marker with the given leading word and
// returns the fields after it.
func (s *probeParser) marker(stage, word string) ([]string, error) {
	line, ok := s.next()
	if !ok {
		return nil, &probeParseError{stage, "missing " + word}
	}
	rest, ok := strings.CutPrefix(line, probeMarker)
	if !ok {
		return nil, &probeParseError{stage, fmt.Sprintf("unexpected line %q, want %s", line, word)}
	}
	fields := strings.Fields(rest)
	if len(fields) == 0 || fields[0] != word {
		return nil, &probeParseError{stage, fmt.Sprintf("unexpected marker %q, want %s", line, word)}
	}
	return fields[1:], nil
}

// body collects the command output up to the next marker line, which it leaves
// unread.
func (s *probeParser) body() string {
	var b strings.Builder
	for s.pos < len(s.lines) {
		line := strings.TrimRight(s.lines[s.pos], "\r")
		if strings.HasPrefix(line, probeMarker) {
			break
		}
		b.WriteString(line)
		b.WriteByte('\n')
		s.pos++
	}
	return b.String()
}

// exitCode parses an exit code field.
func exitCode(stage string, fields []string, want int) (int, error) {
	if len(fields) != want {
		return 0, &probeParseError{stage, fmt.Sprintf("want %d fields, got %d", want, len(fields))}
	}
	rc, err := strconv.Atoi(fields[want-1])
	if err != nil || rc < 0 || rc > 255 {
		return 0, &probeParseError{stage, fmt.Sprintf("bad exit code %q", fields[want-1])}
	}
	return rc, nil
}

// parseProbe reads the probe output strictly: a missing or malformed section, a
// missing `end` marker or any line after it is an error, never an answer. When
// the error is in a later section, the sections before it are still returned
// (hasOK says whether the has section is one of them).
func parseProbe(out string, nproc int) (podProbe, error) {
	var r podProbe
	s := &probeParser{lines: strings.Split(out, "\n")}

	f, err := s.marker("has", "has")
	if err != nil {
		return r, err
	}
	if r.has, err = exitCode("has", f, 1); err != nil {
		return r, err
	}
	r.hasOK = true

	if _, err = s.marker("win", "win-begin"); err != nil {
		return podProbe{hasOK: true, has: r.has}, err
	}
	r.winOut = s.body()
	if f, err = s.marker("win", "win"); err != nil {
		return podProbe{hasOK: true, has: r.has}, err
	}
	if r.win, err = exitCode("win", f, 1); err != nil {
		return podProbe{hasOK: true, has: r.has}, err
	}

	if _, err = s.marker("att", "att-begin"); err != nil {
		return podProbe{hasOK: true, has: r.has}, err
	}
	r.attOut = s.body()
	if f, err = s.marker("att", "att"); err != nil {
		return podProbe{hasOK: true, has: r.has}, err
	}
	if r.att, err = exitCode("att", f, 1); err != nil {
		return podProbe{hasOK: true, has: r.has}, err
	}

	partial := podProbe{hasOK: true, has: r.has, win: r.win, winOut: r.winOut, att: r.att, attOut: r.attOut}
	for i := 1; i <= nproc; i++ {
		f, err = s.marker("proc", "proc")
		if err != nil {
			return partial, err
		}
		if len(f) != 2 || f[0] != strconv.Itoa(i) {
			return partial, &probeParseError{"proc", fmt.Sprintf("want proc %d, got %q", i, strings.Join(f, " "))}
		}
		rc, perr := exitCode("proc", f[1:], 1)
		if perr != nil {
			return partial, perr
		}
		r.procs = append(r.procs, rc)
	}

	if _, err = s.marker("end", "end"); err != nil {
		return partial, err
	}
	if line, ok := s.next(); ok {
		return partial, &probeParseError{"end", fmt.Sprintf("unexpected line %q after end", line)}
	}
	return r, nil
}

// probeSession asks the pod every question about the session in one exec: tmux
// alive, window activity, attachment and, for each name, whether a process
// matches. The answer is unknown (an error) when the exec did not run, the
// shell exited non-zero or the output does not parse; none of those is ever
// read as an absence.
func (p *Provider) probeSession(ctx context.Context, pod *corev1.Pod, names []string) (podProbe, error) {
	out, err := p.ops.execInPod(ctx, pod.Name, "agent", []string{"sh", "-s"}, strings.NewReader(probeScript(names)))
	if err != nil {
		return podProbe{}, fmt.Errorf("probing pod %s: %w", pod.Name, err)
	}
	r, err := parseProbe(out, len(names))
	if err != nil {
		return r, fmt.Errorf("probing pod %s: %w", pod.Name, err)
	}
	return r, nil
}

// askSession reads the session's pod and, when its status leaves the question
// open, answers it from the probe memory or one probe (see [Provider.probeServing];
// fresh skips the memory). answered is false when the pod read or the probe failed
// (unknown) and for a definitive negative from the pod's status; the boolean
// questions (IsRunning, IsAttached, ProcessAlive, GetLastActivity) answer false
// or zero in both cases, as they always have.
func (p *Provider) askSession(ctx context.Context, name string, names []string, fresh bool) (r podProbe, answered bool) {
	pod, verdict, err := p.servingPod(ctx, name)
	if err != nil || !verdict.canExec() {
		return podProbe{}, false
	}
	r, err = p.probeServing(ctx, name, pod, names, fresh)
	if err != nil {
		return podProbe{}, false
	}
	return r, true
}

// observeSession is the three-valued form ObserveLivenessWithError needs: the
// pod's status first, then up to livenessProbeAttempts probes (an unanswered
// exec is not evidence about tmux; two in a row are a pattern). names are the
// non-blank process names to look for; wantProc says the caller asked about
// processes at all, so that a list of blank names is "none found", not "none
// asked". fresh skips the
// probe memory and never joins an earlier probe.
func (p *Provider) observeSession(ctx context.Context, name string, names []string, wantProc, fresh bool) (runtime.Liveness, error) {
	pod, verdict, err := p.servingPod(ctx, name)
	if err != nil {
		return runtime.Liveness{}, fmt.Errorf("observing k8s session %q: listing pods: %w: %w", name, runtime.ErrRuntimeUnavailable, err)
	}
	if !verdict.canExec() {
		// No pod, no serving pod, or an agent container known stopped: the
		// pod's own status is the definitive negative.
		return runtime.Liveness{}, nil
	}

	var (
		r        podProbe
		probeErr error
	)
	for attempt := 0; attempt < livenessProbeAttempts; attempt++ {
		r, probeErr = p.probeServing(ctx, name, pod, names, fresh)
		if probeErr == nil || ctx.Err() != nil {
			break
		}
		// A shell that ran and exited non-zero will not answer better twice.
		var exitErr execerr.ExitError
		if errors.As(probeErr, &exitErr) && exitErr.Exited() {
			break
		}
	}
	if probeErr != nil {
		var parseErr *probeParseError
		if errors.As(probeErr, &parseErr) && parseErr.stage == "proc" && r.hasOK && r.has == 0 {
			// tmux answered and only the process section is missing: the
			// session is running, whether its agent is alive is not known.
			return runtime.Liveness{Running: true}, fmt.Errorf("observing k8s session %q process probe: %w: %w", name, runtime.ErrRuntimeUnavailable, probeErr)
		}
		return runtime.Liveness{}, fmt.Errorf("observing k8s session %q: tmux probe: %w: %w", name, runtime.ErrRuntimeUnavailable, probeErr)
	}
	if r.has != 0 {
		return runtime.Liveness{}, nil
	}
	if !wantProc || r.found() {
		return runtime.Liveness{Running: true, Alive: true}, nil
	}
	return runtime.Liveness{Running: true}, nil
}
