package api

import (
	"context"
	"fmt"
	"strings"

	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/session"
	"github.com/gastownhall/gascity/internal/worker"
)

func observeProviderSession(sp runtime.Provider, sessionName string, processNames []string) worker.LiveObservation {
	sessionName = strings.TrimSpace(sessionName)
	obs := worker.LiveObservation{SessionName: sessionName}
	if sp == nil || sessionName == "" {
		return obs
	}
	liveness := runtime.ObserveLiveness(sp, sessionName, processNames)
	obs.Running = liveness.Running
	obs.Alive = liveness.Alive
	// Like GET /agents, only a running session's metadata is read: on tmux a
	// stopped session has no environment, and each read forks
	// `tmux show-environment`, while the rig list observes every configured
	// agent row, most of them stopped.
	if !obs.Running {
		return obs
	}
	if suspended, err := sp.GetMeta(sessionName, "suspended"); err == nil && strings.TrimSpace(suspended) == "true" {
		obs.Suspended = true
	}
	obs.Attached = sp.IsAttached(sessionName)
	if lastActive, err := sp.GetLastActivity(sessionName); err == nil && !lastActive.IsZero() {
		last := lastActive
		obs.LastActivity = &last
	}
	return obs
}

type providerSessionResponseHandle struct {
	provider     runtime.Provider
	sessionName  string
	providerName string
}

func newProviderSessionResponseHandle(sp runtime.Provider, sessionName, providerName string) sessionResponseHandle {
	sessionName = strings.TrimSpace(sessionName)
	if sp == nil || sessionName == "" {
		return nil
	}
	return providerSessionResponseHandle{
		provider:     sp,
		sessionName:  sessionName,
		providerName: strings.TrimSpace(providerName),
	}
}

func (h providerSessionResponseHandle) State(context.Context) (worker.State, error) {
	state := worker.State{
		SessionName: h.sessionName,
		Provider:    h.providerName,
	}
	if !sessionRuntimeRunning(h.provider, h.sessionName) {
		state.Phase = worker.PhaseStopped
		return state, nil
	}
	state.Program = worker.ProgramStatusOf(h.provider, h.sessionName)
	state.Phase = worker.PhaseReady
	if phase, decided := worker.ProgramPhase(state.Program); decided {
		state.Phase = phase
	}
	return state, nil
}

// sessionRuntimeRunning is the runtime probe behind a session response's
// running field: whether the provider holds a live runtime for sessionName.
// Every session response reads running through it, so GET /session/{id} and
// GET /sessions cannot disagree by construction; on tmux it is served from the
// provider's shared fleet snapshot, not a per-session fork.
func sessionRuntimeRunning(sp runtime.Provider, sessionName string) bool {
	sessionName = strings.TrimSpace(sessionName)
	return sp != nil && sessionName != "" && sp.IsRunning(sessionName)
}

func (h providerSessionResponseHandle) Peek(_ context.Context, lines int) (string, error) {
	if h.provider == nil || !h.provider.IsRunning(h.sessionName) {
		return "", fmt.Errorf("%w: %s", session.ErrSessionInactive, h.sessionName)
	}
	return h.provider.Peek(h.sessionName, lines)
}

// warmSessionListProbes asks the runtime, once, for the probes the runtime
// overlay of a session list is about to ask one after another, so a provider
// that can run them in parallel and bounded does (see [runtime.ProbeWarmer]).
// The overlay (Manager.EnrichInfos, inside [filterEnrichReadModel]) reads the
// runtime of every listed session that is persisted active, before the page is
// cut, and the rows of the page read it again after: both are then answered by
// the provider's memory. It is called before the overlay, with the sessions the
// overlay will probe and no others: a closed session, a session the state or
// template filter drops, and a session that is not persisted active are left
// out. A provider without the capability gets no call, so no probe is added.
//
// It reads nothing for a request that is not made and keeps no route of its
// own: each request warms what it is about to read.
func warmSessionListProbes(sp runtime.Provider, listings []session.ListedSession, stateFilter, templateFilter string) {
	if sp == nil || len(listings) == 0 || !stateFilterAdmitsActive(stateFilter) {
		return
	}
	names := make([]string, 0, len(listings))
	for _, listing := range listings {
		info := listing.Info
		if info.Closed || info.State != session.StateActive {
			continue
		}
		if templateFilter != "" && info.Template != templateFilter {
			continue
		}
		if name := strings.TrimSpace(info.SessionName); name != "" {
			names = append(names, name)
		}
	}
	runtime.WarmSessionProbes(sp, names)
}

// stateFilterAdmitsActive reports whether a list's state filter lets an active
// session through: no filter (the open sessions), "all", or a list naming
// "active" or "open".
func stateFilterAdmitsActive(stateFilter string) bool {
	if stateFilter == "" || stateFilter == "all" {
		return true
	}
	for _, f := range strings.Split(stateFilter, ",") {
		if f == "active" || f == "open" {
			return true
		}
	}
	return false
}
