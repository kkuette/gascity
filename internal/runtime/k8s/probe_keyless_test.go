package k8s

import (
	"context"
	"io"
	"sync"
	"testing"
	"time"
)

// deadlineOps wraps the pod fake and records, for each exec, whether its
// context carried a deadline and how far away it was when the exec started.
// The fake is wrapped, not edited, so its answers are exactly the ones every
// other probe test gets.
type deadlineOps struct {
	*fakeK8sOps
	mu       sync.Mutex
	execs    int
	bounded  int
	furthest time.Duration
}

func (o *deadlineOps) execInPod(ctx context.Context, pod, container string, cmd []string, stdin io.Reader) (string, error) {
	o.mu.Lock()
	o.execs++
	if deadline, ok := ctx.Deadline(); ok {
		o.bounded++
		if d := time.Until(deadline); d > o.furthest {
			o.furthest = d
		}
	}
	o.mu.Unlock()
	return o.fakeK8sOps.execInPod(ctx, pod, container, cmd, stdin)
}

// TestKeylessProbeExecIsBounded: a pod whose status gives no container ID has
// no key, so its probe runs in the caller's own goroutine, with no memory and
// no detached probe to bound it. The four boolean readers that take this path
// build their context without a deadline; the exec must still not outlive
// livenessObservationTimeout, or a blocked exec would hold the reconciler's
// pass or an API request for as long as the connection stays open. The test
// reads the deadline the exec was given; it does not wait for it.
func TestKeylessProbeExecIsBounded(t *testing.T) {
	reads := []struct {
		name string
		read func(p *Provider)
	}{
		{"IsRunning", func(p *Provider) { p.IsRunning("sess-1") }},
		{"IsAttached", func(p *Provider) { p.IsAttached("sess-1") }},
		{"ProcessAlive", func(p *Provider) { p.ProcessAlive("sess-1", []string{"worker"}) }},
		{"GetLastActivity", func(p *Provider) { _, _ = p.GetLastActivity("sess-1") }},
	}
	for _, tc := range reads {
		t.Run(tc.name, func(t *testing.T) {
			fake, _ := newProbeFake("sess-1")
			fake.mu.Lock()
			fake.pods["sess-1"].Status.ContainerStatuses[0].ContainerID = ""
			fake.mu.Unlock()
			ops := &deadlineOps{fakeK8sOps: fake}
			p := newProviderWithOps(ops)

			tc.read(p)

			ops.mu.Lock()
			defer ops.mu.Unlock()
			if ops.execs == 0 {
				t.Fatal("the read made no exec: the keyless path was not taken")
			}
			if ops.bounded != ops.execs {
				t.Errorf("%d of %d probe execs had no deadline on the keyless path", ops.execs-ops.bounded, ops.execs)
			}
			if ops.furthest <= 0 || ops.furthest > livenessObservationTimeout {
				t.Errorf("probe exec deadline is %v away, want within (0, %v]", ops.furthest, livenessObservationTimeout)
			}
		})
	}
}
