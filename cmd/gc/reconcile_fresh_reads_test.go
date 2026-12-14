package main

import (
	"context"
	"io"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/runtime"
	sessionpkg "github.com/gastownhall/gascity/internal/session"
)

// memoryReadingProvider models a backend that answers its plain reads from a
// short memory ("running", "active just now") and offers a fresh view whose
// reads are the truth ("stopped", "quiet for an hour"). A decision that reads
// the plain methods sees the memory; one that goes through
// runtime.FreshReadsFor sees the truth. Only the Provider methods are promoted
// from the wrapped fake, so no other capability leaks into the assertions the
// code under test makes.
type memoryReadingProvider struct {
	runtime.Provider
	now        time.Time
	plainReads atomic.Int32
	freshReads atomic.Int32
}

func newMemoryReadingProvider(now time.Time) *memoryReadingProvider {
	return &memoryReadingProvider{Provider: runtime.NewFake(), now: now}
}

func (p *memoryReadingProvider) Capabilities() runtime.ProviderCapabilities {
	return runtime.ProviderCapabilities{CanReportActivity: true}
}

func (p *memoryReadingProvider) SleepCapability(string) runtime.SessionSleepCapability {
	return runtime.SessionSleepCapabilityTimedOnly
}

func (p *memoryReadingProvider) GetLastActivity(string) (time.Time, error) {
	p.plainReads.Add(1)
	return p.now, nil
}

func (p *memoryReadingProvider) ObserveLivenessWithError(string, []string) (runtime.Liveness, error) {
	p.plainReads.Add(1)
	return runtime.Liveness{Running: true, Alive: true}, nil
}

// FreshReads implements runtime.FreshReader.
func (p *memoryReadingProvider) FreshReads() runtime.Provider {
	return memoryReadingView{Provider: p.Provider, p: p}
}

type memoryReadingView struct {
	runtime.Provider
	p *memoryReadingProvider
}

// Both doubles answer liveness through the optional interface; production
// reaches them by a dynamic assertion, so the compiler is told here.
var (
	_ runtime.LivenessObserverWithError = (*memoryReadingProvider)(nil)
	_ runtime.LivenessObserverWithError = memoryReadingView{}
)

func (v memoryReadingView) GetLastActivity(string) (time.Time, error) {
	v.p.freshReads.Add(1)
	return v.p.now.Add(-time.Hour), nil
}

func (v memoryReadingView) ObserveLivenessWithError(string, []string) (runtime.Liveness, error) {
	v.p.freshReads.Add(1)
	return runtime.Liveness{}, nil
}

// Capabilities are the provider's, as the real view's are.
func (v memoryReadingView) Capabilities() runtime.ProviderCapabilities { return v.p.Capabilities() }

func (p *memoryReadingProvider) requireOnlyFresh(t *testing.T, what string) {
	t.Helper()
	if got := p.plainReads.Load(); got != 0 {
		t.Errorf("%s: %d decisional reads went to the plain (remembered) methods, want 0", what, got)
	}
	if got := p.freshReads.Load(); got == 0 {
		t.Errorf("%s: no read went through the fresh view", what)
	}
}

// TestDecisionSitesReadFresh (h): each site that stops, closes or confirms on
// a liveness or activity read takes it from runtime.FreshReadsFor.
func TestDecisionSitesReadFresh(t *testing.T) {
	now := time.Now()

	t.Run("confirmRuntimeStopped", func(t *testing.T) {
		sp := newMemoryReadingProvider(now)
		if err := confirmRuntimeStopped("sess-1", sp); err != nil {
			t.Fatalf("confirmRuntimeStopped = %v, want nil: the fresh read says stopped", err)
		}
		sp.requireOnlyFresh(t, "confirmRuntimeStopped")
	})

	t.Run("stopProbeRunning", func(t *testing.T) {
		sp := newMemoryReadingProvider(now)
		running, err := stopProbeRunning(sp, "sess-1")
		if err != nil || running {
			t.Fatalf("stopProbeRunning = %v, %v; want false, nil", running, err)
		}
		sp.requireOnlyFresh(t, "stopProbeRunning")
	})

	t.Run("pendingCreateRuntimeAbsenceConfirmed", func(t *testing.T) {
		sp := newMemoryReadingProvider(now)
		if !pendingCreateRuntimeAbsenceConfirmed("sess-1", sp, io.Discard) {
			t.Fatal("absence not confirmed: the fresh read says stopped and nothing is listed")
		}
		sp.requireOnlyFresh(t, "pendingCreateRuntimeAbsenceConfirmed")
	})

	t.Run("confirmDrainAckRuntimeDead", func(t *testing.T) {
		sp := newMemoryReadingProvider(now)
		if !confirmDrainAckRuntimeDead(context.Background(), sessionpkg.Actor{}, "", nil, sp, nil, "id-1", "sess-1", "", nil, io.Discard, time.Second, time.Millisecond) {
			t.Fatal("confirm-dead = false: the fresh read says stopped")
		}
		sp.requireOnlyFresh(t, "confirmDrainAckRuntimeDead")
	})

	t.Run("attachLeg quiet window", func(t *testing.T) {
		sp := newMemoryReadingProvider(now)
		reason, _ := attachLeg(context.Background(), sp, "sess-1", false, now)
		if reason != "" {
			t.Fatalf("attachLeg held (%q): the fresh activity is an hour old, the remembered one was just now", reason)
		}
		sp.requireOnlyFresh(t, "attachLeg")
	})

	t.Run("sessionQuietHold", func(t *testing.T) {
		sp := newMemoryReadingProvider(now)
		noScreen := func(runtime.Provider, string) string { return "" }
		if hold := sessionQuietHold(sp, beads.Bead{}, "sess-1", now, noScreen); hold != "" {
			t.Fatalf("sessionQuietHold = %q: the fresh activity is an hour old, the remembered one was just now", hold)
		}
		sp.requireOnlyFresh(t, "sessionQuietHold")
	})

	t.Run("drainAckEscalationQuietHold", func(t *testing.T) {
		sp := newMemoryReadingProvider(now)
		if reason, held := drainAckEscalationQuietHold(sp, "sess-1", now.Add(24*time.Hour)); held {
			t.Fatalf("drainAckEscalationQuietHold held (%q), want the fresh activity to read quiet", reason)
		}
		sp.requireOnlyFresh(t, "drainAckEscalationQuietHold")
	})

	t.Run("readLegs activity", func(t *testing.T) {
		sp := newMemoryReadingProvider(now)
		f := readLegs(context.Background(), sp, "sess-1", needs{Activity: true}, now, now, nil)
		if f.Activity == nil || !f.Activity.Reportable || f.Activity.Err != nil {
			t.Fatalf("activity leg = %+v", f.Activity)
		}
		if !f.Activity.Last.Equal(now.Add(-time.Hour)) {
			t.Errorf("activity leg read %v, want the fresh %v", f.Activity.Last, now.Add(-time.Hour))
		}
		sp.requireOnlyFresh(t, "readLegs")
	})
}

// TestDecisionSitesKeepTheReadOfAProviderWithoutAFreshView: a provider that
// offers no fresh view is read exactly as before.
func TestDecisionSitesKeepTheReadOfAProviderWithoutAFreshView(t *testing.T) {
	sp := runtime.NewFake()
	if err := confirmRuntimeStopped("sess-1", sp); err != nil {
		t.Fatalf("confirmRuntimeStopped on a provider without a session = %v, want nil", err)
	}
	if running, err := stopProbeRunning(sp, "sess-1"); running || err != nil {
		t.Fatalf("stopProbeRunning = %v, %v; want false, nil", running, err)
	}
}
