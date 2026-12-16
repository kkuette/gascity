package k8s

import (
	"context"
	"time"

	"github.com/gastownhall/gascity/internal/runtime"
)

// seamBackedProvider serves the legacy [runtime.Provider] through the
// de-conflated seams (via [runtime.NewProviderFromSeams]), passing SleepCapability
// through to the underlying *Provider. The early cut-over for the k8s provider.
//
// ExecProvider is not passed through: k8s's Exec (execInPod) is the connection
// the carrier drives over internally; no production caller type-asserts it.
type seamBackedProvider struct {
	runtime.Provider
	raw *Provider
	// class is the class of caller this view of the provider serves (see
	// [runtime.CallerView]); the pod execs its calls cost are counted under it.
	// Empty is the default class.
	class string
}

var (
	_ runtime.Provider                    = (*seamBackedProvider)(nil)
	_ runtime.LivenessObserverWithError   = (*seamBackedProvider)(nil)
	_ runtime.AttachmentObserverWithError = (*seamBackedProvider)(nil)
	_ runtime.FreshReader                 = (*seamBackedProvider)(nil)
	_ runtime.CallerClassViewer           = (*seamBackedProvider)(nil)
	_ runtime.ExecCountReporter           = (*seamBackedProvider)(nil)
	_ runtime.ProbeWarmer                 = (*seamBackedProvider)(nil)
	_ runtime.SleepCapabilityProvider     = (*seamBackedProvider)(nil)
	_ runtime.RelaunchProvider            = (*seamBackedProvider)(nil)
	_ runtime.ListingAttestation          = (*seamBackedProvider)(nil)
	_ runtime.SharedListing               = (*seamBackedProvider)(nil)
)

// NewSeamBacked constructs a k8s provider served through the seams.
func NewSeamBacked(opts ...Option) (runtime.Provider, error) {
	return NewSeamBackedWithConfig(PodSecurityConfig{}, nil, nil, nil, opts...)
}

// NewSeamBackedWithConfig constructs a seam-backed K8s provider with optional
// pod-level UID, GID, and fsGroup values and the city's configured Secret
// projections from the city session config.
func NewSeamBackedWithConfig(config PodSecurityConfig, secretEnv []runtime.K8sSecretEnv, secretMounts []runtime.K8sSecretMount, volumeMounts []runtime.K8sVolumeMount, opts ...Option) (runtime.Provider, error) {
	raw, err := NewProviderWithConfig(config, secretEnv, secretMounts, volumeMounts)
	if err != nil {
		return nil, err
	}
	for _, opt := range opts {
		opt(raw)
	}
	// Options cannot fail, so the configured address is judged once they have
	// all run: GC_K8S_API_URL over [session.k8s] api_url, a bad value refused.
	if raw.supervisorAPIURL, err = resolveSupervisorAPIURL(raw.configuredAPIURL); err != nil {
		return nil, err
	}
	return newSeamBacked(raw), nil
}

// newSeamBacked wraps raw in the production seam-backed provider. It is the one
// construction path: NewSeamBackedWithConfig and the tests both go through it.
func newSeamBacked(raw *Provider) *seamBackedProvider {
	rt, tp := raw.Seams()
	return &seamBackedProvider{Provider: runtime.NewProviderFromSeams(rt, tp), raw: raw}
}

// ObserveLivenessWithError preserves Kubernetes probe uncertainty across the
// production seam wrapper. The generic seam adapter only has boolean
// IsRunning/ProcessAlive methods, which would turn a transient exec failure
// into a false zombie observation.
func (s *seamBackedProvider) ObserveLivenessWithError(name string, processNames []string) (runtime.Liveness, error) {
	return s.raw.observeLiveness(s.class, name, processNames, false)
}

// The methods below answer each question straight from raw. The generic seam
// adapter re-resolves the session on every call (Runtime.Open then Transport.Open,
// each a has-session exec in a pod) and Attachment.Observe always reads activity,
// process and attachment together, so one question cost up to four pod execs.
// Every override returns the value the adapter path returned, for one exec (the
// question's own) or, for a driving verb, one fresh has-session gate.

// IsRunning reports whether the session has a running pod with a live tmux
// session: one has-session exec.
func (s *seamBackedProvider) IsRunning(name string) bool {
	return s.raw.runningFor(s.class, name, false)
}

// IsAttached reports whether a client is attached to the session's tmux. It is
// false for a session that is not running, because display-message fails when
// tmux is gone, as the adapter's IsRunning gate did.
func (s *seamBackedProvider) IsAttached(name string) bool {
	return s.raw.attachedFor(s.class, name, false)
}

// GetLastActivity reads the session's window activity less the keystroke echo of
// gc's own pokes (see [Provider.poke]), which raw.GetLastActivity discounts.
func (s *seamBackedProvider) GetLastActivity(name string) (time.Time, error) {
	return s.raw.activityFor(s.class, name, false)
}

// IsAttachedWithError is IsAttached read from the pod, never from the probe
// memory: the callers of this capability hold a destructive action on it. The
// adapter path answered (IsAttached, nil), and so does this.
func (s *seamBackedProvider) IsAttachedWithError(name string) (bool, error) {
	return s.raw.attachedFor(s.class, name, true), nil
}

// FreshReads implements [runtime.FreshReader]: the provider with the reads a
// decision rests on taken from the pod, never from the probe memory.
func (s *seamBackedProvider) FreshReads() runtime.Provider {
	return freshView{Provider: s, raw: s.raw, class: s.class, seamed: true}
}

// ProcessAlive keeps the adapter's meaning: tmux is running AND, when names are
// given, one of them is found. Without names that is IsRunning, where the bare
// Provider.ProcessAlive answers true without reading the pod. With names the
// raw provider's one probe reads tmux and the processes together, so the tmux
// gate (a live process under a dead tmux is not a live session) costs no
// second exec.
func (s *seamBackedProvider) ProcessAlive(name string, processNames []string) bool {
	if len(processNames) == 0 {
		return s.raw.runningFor(s.class, name, false)
	}
	return s.raw.processAliveFor(s.class, name, processNames, false)
}

// Peek captures the last lines of pane output: empty, with no error, when the
// session is absent or the capture fails, as the adapter answered.
func (s *seamBackedProvider) Peek(name string, lines int) (string, error) {
	return s.raw.peekFor(s.class, name, lines)
}

// Stop deletes the session's pods. The adapter's Attachment.Close, which it
// opened two has-session execs to reach, is a no-op for k8s.
func (s *seamBackedProvider) Stop(name string) error {
	return s.raw.Stop(name)
}

// Nudge, SendKeys, Interrupt and ClearScrollback are no-ops (nil) for a session
// that is not running, so each is gated on one fresh has-session. The gate is
// read from the pod and never from a memory: served stale, it would make a
// verb aimed at a session that just died fail where the adapter returned nil.
// They read through [Provider.runningFor] with fresh set.

// Nudge delivers content as input to a running session.
func (s *seamBackedProvider) Nudge(name string, content []runtime.ContentBlock) error {
	if !s.raw.runningFor(s.class, name, true) {
		return nil
	}
	return s.raw.nudgeFor(s.class, name, content)
}

// SendKeys sends keystrokes to a running session.
func (s *seamBackedProvider) SendKeys(name string, keys ...string) error {
	if !s.raw.runningFor(s.class, name, true) {
		return nil
	}
	return s.raw.sendKeysFor(s.class, name, keys...)
}

// Interrupt sends Ctrl-C to a running session.
func (s *seamBackedProvider) Interrupt(name string) error {
	if !s.raw.runningFor(s.class, name, true) {
		return nil
	}
	return s.raw.interruptFor(s.class, name)
}

// ClearScrollback clears the scrollback of a running session.
func (s *seamBackedProvider) ClearScrollback(name string) error {
	if !s.raw.runningFor(s.class, name, true) {
		return nil
	}
	return s.raw.clearScrollbackFor(s.class, name)
}

// GetMeta reads a metadata value from the session, as the adapter's did (it
// delegated straight to the raw provider), with the exec counted under this
// view's class.
func (s *seamBackedProvider) GetMeta(name, key string) (string, error) {
	return s.raw.getMetaFor(s.class, name, key)
}

// CallerView implements [runtime.CallerClassViewer]: a copy of the provider
// that is the same concrete type, with the same raw provider and so the same
// probe memory and counters, whose calls are counted under class. Every
// capability assertion that holds on the provider holds on the copy. An empty
// or unknown class is the default one, for which the provider itself serves.
func (s *seamBackedProvider) CallerView(class string) runtime.Provider {
	if classIndex(class) == 0 {
		class = runtime.CallerClassDefault
	}
	if class == s.class || (class == runtime.CallerClassDefault && s.class == "") {
		return s
	}
	view := *s
	view.class = class
	return &view
}

// ExecCounts implements [runtime.ExecCountReporter] with the raw provider's
// totals, which every class view shares.
func (s *seamBackedProvider) ExecCounts() map[string]uint64 {
	return s.raw.ExecCounts()
}

// WarmSessionProbes implements [runtime.ProbeWarmer] for the page of a list:
// the probes its rows will ask, in parallel and bounded, kept in the shared
// memory and counted under this view's class.
func (s *seamBackedProvider) WarmSessionProbes(names []string) {
	s.raw.warmProbes(s.class, names, probeWarmConcurrency, probeWarmTimeout)
}

// SleepCapability passes through to the underlying provider (non-seam).
func (s *seamBackedProvider) SleepCapability(name string) runtime.SessionSleepCapability {
	return s.raw.SleepCapability(name)
}

// Relaunch passes through to the underlying provider's warm-pod relaunch
// (respawn-pane via execInPod; B2, RelaunchProvider).
func (s *seamBackedProvider) Relaunch(ctx context.Context, name string, cfg runtime.Config) error {
	return s.raw.Relaunch(ctx, name, cfg)
}

// ListRunningComplete passes the underlying provider's listing attestation
// through; the seams route ListRunning to the same raw listing.
func (s *seamBackedProvider) ListRunningComplete() bool {
	return s.raw.ListRunningComplete()
}

// ListRunningShared passes the underlying provider's shared listing through.
func (s *seamBackedProvider) ListRunningShared() bool {
	return s.raw.ListRunningShared()
}

// Option configures a provider NewSeamBacked builds.
type Option func(*Provider)

// WithCityName names the controller's city: the name goes into each pod's
// remote-stage record.
func WithCityName(cityName string) Option {
	return func(p *Provider) { p.cityName = cityName }
}

// WithSupervisorAPIURL carries [session.k8s] api_url: the base address of the
// city supervisor's API, set in every session pod as GC_REMOTE_STAGE_API_URL.
// GC_K8S_API_URL overrides it, and a value that is not an address (see
// config.ValidateK8sAPIURL) fails the construction. Empty sets nothing.
func WithSupervisorAPIURL(configured string) Option {
	return func(p *Provider) { p.configuredAPIURL = configured }
}
