package main

import (
	"fmt"
	"io"

	"github.com/gastownhall/gascity/internal/api"
	"github.com/gastownhall/gascity/internal/session"
)

// podSessionList is `gc session list` in a session pod that was given the
// city supervisor's address: the supervisor is the only reader of the sessions'
// live state, so its answer is the list. The shared registry the pod mounts
// records states the supervisor wrote some time ago, and a failed request is
// reported as one, not answered from the registry.
func podSessionList(sup podSupervisor, stateFilter, templateFilter string, jsonOutput bool, stdout, stderr io.Writer) int {
	c, err := sup.client()
	if err != nil {
		return writeSessionListReadFailure(fmt.Sprintf("gc session list: %v", err), jsonOutput, stdout, stderr)
	}
	// Only the table renders wake reasons; they cost the server runtime
	// probes per session, so --json does not ask for them.
	cr, err := c.ListSessions(api.ListSessionsOpts{State: stateFilter, Template: templateFilter, WakeReasons: !jsonOutput})
	if err != nil {
		return writeSessionListReadFailure(podSupervisorError("session list", "GET /sessions", sup, err), jsonOutput, stdout, stderr)
	}
	if cr.Body.Partial {
		return writeSessionListReadFailure(sessionListPartialMessage(cr.Body.PartialErrors), jsonOutput, stdout, stderr)
	}
	if cr.Body.AgentNameMissing {
		fmt.Fprintln(stderr, sessionListPredatesAgentNameNotice) //nolint:errcheck // best-effort stderr
	}
	return renderSessionListFromAPI(api.CachedRead[[]api.SessionListView]{Body: cr.Body.Sessions, AgeSeconds: cr.AgeSeconds, Refresh: cr.Refresh}, stateFilter, templateFilter, jsonOutput, stdout, stderr)
}

// podSessionNudgeIntent is the submit intent a pod's nudge asks the supervisor
// for: wait-idle is a follow-up, delivered at the session's next boundary, and
// immediate is the default intent. Neither is interrupt_now, which replaces
// the session's running turn, and queue never reaches the supervisor. follow_up
// is refused by a session that has no deferred queue or is driven over ACP, so
// the nudge asks the session first (the capability the API reports) and sends
// the default intent when it says no; fellBack reports that choice.
func podSessionNudgeIntent(c *api.Client, sup podSupervisor, id string, mode nudgeDeliveryMode) (intent session.SubmitIntent, fellBack bool, err error) {
	if mode != nudgeDeliveryWaitIdle {
		return session.SubmitIntentDefault, false, nil
	}
	view, err := c.GetSession(id, false, 0)
	if err != nil {
		return "", false, fmt.Errorf("%s", podSupervisorError("session nudge", "GET /session/{id}", sup, err))
	}
	if caps := view.Body.SupportsFollowUp; caps != nil && !*caps {
		return session.SubmitIntentDefault, true, nil
	}
	return session.SubmitIntentFollowUp, false, nil
}

// podSessionNudge is `gc session nudge` (wait-idle or immediate) in a session
// pod that was given the city supervisor's address. The pod cannot type into
// the target's terminal, which lives in another pod, so the supervisor
// delivers the message and records it: the exit code is 0 only once the
// supervisor accepted the request and reported what it did with the message.
// key, when set, is the request's Idempotency-Key. A message to a session that
// is not running is queued and the controller asked to start it, unless an
// operator holds the session; the output says which.
func podSessionNudge(sup podSupervisor, target nudgeTarget, message string, mode nudgeDeliveryMode, key string, jsonOutput bool, stdout, stderr io.Writer) int {
	id := target.sessionID
	if id == "" {
		id = target.sessionName
	}
	if id == "" {
		fmt.Fprintf(stderr, "gc session nudge: %s has no session in the city's registry to send to\n", target.agentKey()) //nolint:errcheck // best-effort stderr
		return 1
	}
	c, err := sup.client()
	if err != nil {
		fmt.Fprintf(stderr, "gc session nudge: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}
	intent, fellBack, err := podSessionNudgeIntent(c, sup, id, mode)
	if err != nil {
		fmt.Fprintln(stderr, err) //nolint:errcheck // best-effort stderr
		return 1
	}
	if fellBack {
		fmt.Fprintf(stderr, "gc session nudge: %s does not take follow-up messages; sending the nudge with the default intent\n", target.agentKey()) //nolint:errcheck // best-effort stderr
	}
	resp, err := c.SubmitSessionQueued(id, message, intent, key)
	if err != nil {
		fmt.Fprintln(stderr, podSupervisorError("session nudge", "POST /session/{id}/submit", sup, err)) //nolint:errcheck // best-effort stderr
		return 1
	}
	if jsonOutput {
		result := sessionNudgeJSON{
			SchemaVersion: "1",
			OK:            true,
			Target:        target.agentKey(),
			SessionID:     target.sessionID,
			SessionName:   target.sessionName,
			Delivery:      string(mode),
			Queued:        resp.Queued,
			Outcome:       "delivered",
			OpID:          resp.OpID,
			Key:           key,
			Replayed:      resp.Replayed,
		}
		if resp.Queued {
			result.Outcome = "queued"
		}
		return writeCLIJSONLineOrExit(stdout, stderr, "gc session nudge", result)
	}
	if !resp.Queued {
		fmt.Fprintf(stdout, "Nudged %s\n", target.agentKey()) //nolint:errcheck // best-effort stdout
		return 0
	}
	fmt.Fprintf(stdout, "Queued nudge for %s through the city's supervisor%s\n", target.agentKey(), podNudgeStartNote(resp)) //nolint:errcheck // best-effort stdout
	return 0
}

// podNudgeStartNote says what the supervisor reported about starting the
// session a nudge was queued for: whether the controller will start it, and
// why not when it will not.
func podNudgeStartNote(resp api.SessionSubmitResponse) string {
	switch {
	case resp.WillStart == nil:
		return " (the session cannot take it now; it is delivered when the session next runs)"
	case *resp.WillStart:
		return " (the session is not running; the controller will start it to deliver the nudge)"
	case resp.WillNotStartReason != "":
		return "; the controller will not start the session: " + resp.WillNotStartReason
	default:
		return "; the controller will not start the session"
	}
}
