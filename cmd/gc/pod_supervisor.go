package main

import (
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/gastownhall/gascity/internal/api"
	"github.com/gastownhall/gascity/internal/api/genclient"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/session"
	"github.com/gastownhall/gascity/internal/worker"
)

// podSupervisor is the city supervisor as a session pod reaches it: the API
// address the operator published to the pod (GC_REMOTE_STAGE_API_URL) and the
// name the supervisor knows the city by (GC_REMOTE_STAGE_CITY). It carries no
// credential: a pod proves nothing to the supervisor beyond the X-GC-Request
// header every client sends, so the supervisor decides what a pod may do.
type podSupervisor struct {
	url  string
	city string
	// noAPI is set when GC_NO_API turned the supervisor off for this process.
	noAPI bool
}

// podSupervisorTarget is the one place that decides whether a command should
// reach the city through the supervisor the pod was told about. It is true when
// GC_REMOTE_STAGE_API_URL, GC_REMOTE_STAGE_CONTROLLER and GC_REMOTE_STAGE_CITY
// are all set and non-blank and nothing explicit names another target: no
// --city, --rig, --city-url or --context flag, no GC_CITY_URL or
// GC_CITY_CONTEXT. The controller's socket is not probed: the controller
// variable only says this process is a pod of a staged city.
//
// GC_NO_API turns it off: the result is false and sup.noAPI is set, so the
// caller can say so with podSupervisorNoAPINote. An address that is not
// http(s)://<host>[:<port>] is an error, checked before GC_NO_API so a bad
// value is never silently ignored; the error names the variable, never its
// value.
func podSupervisorTarget() (sup podSupervisor, ok bool, err error) {
	addr := strings.TrimSpace(os.Getenv(remoteStageAPIURLEnv))
	city := strings.TrimSpace(os.Getenv(remoteStageCityEnv))
	controller := strings.TrimSpace(os.Getenv(remoteStageControllerEnv))
	if addr == "" || city == "" || controller == "" {
		return podSupervisor{}, false, nil
	}
	sel := readRemoteSelection()
	if sel.hasExplicitRemote() || sel.cityFlag != "" || sel.rigFlag != "" {
		return podSupervisor{}, false, nil
	}
	if err := config.ValidateK8sAPIURL(addr, remoteStageAPIURLEnv); err != nil {
		return podSupervisor{}, false, err
	}
	sup = podSupervisor{url: strings.TrimRight(addr, "/"), city: city}
	if sel.noAPI {
		sup.noAPI = true
		return sup, false, nil
	}
	return sup, true, nil
}

// podSupervisorNoAPINote is the line a command writes to stderr when GC_NO_API
// kept it from using the supervisor the pod knows about; empty otherwise.
func podSupervisorNoAPINote(cmd string, sup podSupervisor) string {
	if !sup.noAPI {
		return ""
	}
	return fmt.Sprintf("gc %s: GC_NO_API is set: not using the city's supervisor at %s", cmd, sup.url)
}

// client builds the REST client for the pod's city. It sends no bearer and no
// write grant, uses the default REST timeout, and reads no supervisor.toml,
// supervisor registry, contexts.toml or GC_CONTROLLER_TOKEN.
func (s podSupervisor) client() (*api.Client, error) {
	return api.NewRemoteCityScopedClient(s.url, s.city, api.RemoteOptions{})
}

// eventsClient builds the event-stream client for the same supervisor.
func (s podSupervisor) eventsClient() (*genclient.ClientWithResponses, error) {
	return api.NewRemoteEventsClient(s.url, api.RemoteOptions{})
}

// podSupervisorError is the one message a command gives when the supervisor did
// not do what a session pod asked: cmd is the gc command ("session wake"),
// route what it asked for ("POST /session/{id}/wake"), err what the client
// returned. The message says what happened and what to do about it. It never
// repeats a header, a token or the server's text for an authorization refusal.
func podSupervisorError(cmd, route string, sup podSupervisor, err error) string {
	status, detail, answered := api.ErrorStatus(err)
	return podSupervisorMessage(cmd, route, sup, podSupervisorFailure{
		status: status, detail: detail, answered: answered, transport: api.IsConnError(err), err: err,
	})
}

// podSupervisorFailure is what a command learned of a request that did not
// succeed, whichever client carried it: the status and Problem Details detail
// of an answer, or a transport failure, and the error as the client gave it.
type podSupervisorFailure struct {
	status    int
	detail    string
	answered  bool
	transport bool
	err       error
}

// podSupervisorMessage is podSupervisorError for a failure already read into
// its parts, so the events client, whose errors are its own types, speaks with
// the same words as the REST client.
func podSupervisorMessage(cmd, route string, sup podSupervisor, f podSupervisorFailure) string {
	prefix := "gc " + cmd + ": "
	status, detail, err := f.status, f.detail, f.err
	if !f.answered {
		if f.transport {
			return prefix + transportMessage(sup, err)
		}
		return prefix + route + ": " + err.Error()
	}
	switch {
	case status == 403 && strings.HasPrefix(detail, "read_only"):
		return prefix + "the city's supervisor at " + sup.url + " serves this city read-only " +
			"(a non-loopback bind without allow_mutations); a session pod cannot change sessions through it"
	case status == 401 || status == 403:
		return prefix + "the city's supervisor requires a signed grant for " + route +
			", which a session pod cannot mint; the supervisor refused the request and nothing was changed"
	case status == 421 && strings.HasPrefix(detail, "host_not_allowed"):
		return prefix + "the city's supervisor at " + sup.url + " does not accept the host of " +
			remoteStageAPIURLEnv + "; add it to [supervisor] allowed_hosts"
	case status == 404 && strings.HasPrefix(detail, "not_found: city not found or not running"):
		return prefix + "the city's supervisor at " + sup.url + " serves no running city named " +
			sup.city + " (" + remoteStageCityEnv + ")"
	case status == 409 && strings.HasPrefix(detail, "live_subagents"):
		return prefix + route + " refused: the session has live background subagents (" +
			strings.TrimSpace(strings.TrimPrefix(detail, "live_subagents:")) + "); pass --force to override"
	case status == 409 && strings.HasPrefix(detail, "session_starting"):
		return prefix + route + ": the session is still starting, another holder has its runtime lease; retry shortly"
	}
	return prefix + route + ": " + err.Error()
}

// transportMessage says the supervisor could not be reached, and whether the
// request can have got there: only a failure to connect proves it did not.
func transportMessage(sup podSupervisor, err error) string {
	cause := err.Error()
	var uerr *url.Error
	if errors.As(err, &uerr) && uerr.Err != nil {
		cause = uerr.Err.Error()
	}
	var oerr *net.OpError
	if errors.As(err, &oerr) && oerr.Op == "dial" {
		return "the city's supervisor at " + sup.url + " did not answer (" + cause + "); nothing was sent"
	}
	return "the city's supervisor at " + sup.url + " did not answer in time or dropped the connection (" +
		cause + "); the request may have reached it"
}

// wakeSessionThroughSupervisor is "gc session wake" from a session pod: the
// wake is the supervisor's to record, so the pod writes nothing to the shared
// registry and starts nothing itself. The supervisor records the wake, clears
// the operator holds a wake clears and pushes the controller, as it does for
// the same command on its own host. The target is resolved on the shared
// registry, as the host's command resolves it: resolveID is that resolution
// of target, which the caller binds to the registry and which runs once the
// client is built; one the registry does not know (session.ErrSessionNotFound)
// is sent as given, for the supervisor to resolve (it also materializes a
// configured named session). A 200 prints what the host's command prints; a
// wake the supervisor recorded but the controller will not start is code 1
// with the host's own sentence; anything else is podSupervisorError.
func wakeSessionThroughSupervisor(sup podSupervisor, resolveID func() (string, error), target, key string, asJSON bool, stdout, stderr io.Writer) int {
	client, err := sup.client()
	if err != nil {
		fmt.Fprintf(stderr, "gc session wake: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}
	id, err := resolveID()
	switch {
	case errors.Is(err, session.ErrSessionNotFound):
		id = target
	case err != nil:
		fmt.Fprintf(stderr, "gc session wake: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}
	if err := client.WakeSessionWithKey(id, key); err != nil {
		if status, detail, answered := api.ErrorStatus(err); answered && status == 409 {
			if i := strings.Index(detail, "wake recorded for session"); i >= 0 && strings.Contains(detail, "will not start") {
				fmt.Fprintf(stderr, "gc session wake: %s\n", detail[i:]) //nolint:errcheck // best-effort stderr
				return 1
			}
		}
		fmt.Fprintln(stderr, podSupervisorError("session wake", "POST /session/{id}/wake", sup, err)) //nolint:errcheck // best-effort stderr
		return 1
	}
	if asJSON {
		if err := writeSessionActionJSON(stdout, sessionActionResult{Action: "wake", SessionID: id, State: "wake_requested"}); err != nil {
			fmt.Fprintf(stderr, "gc session wake: %v\n", err) //nolint:errcheck // best-effort stderr
			return 1
		}
		return 0
	}
	fmt.Fprintf(stdout, "Session %s: wake requested.\n", id) //nolint:errcheck // best-effort stdout
	return 0
}

// podNotifyError is a mail notice the city's supervisor refused: the mail is
// on the ledger, the recipient was not told, and the command says so with a
// non-zero code (the mail commands read it with errors.As).
type podNotifyError struct{ msg string }

func (e podNotifyError) Error() string { return e.msg }

// podNotifyRowDormant reads the notice recipient's row on the shared registry
// and reports whether it is dormant (asleep, drained or suspended, and open)
// and, if so, whether an operator's hold keeps it: the verdict
// RequestWakeUnlessHeld reaches on the same row, read here without writing.
// A row that is awake, starting, draining, closed or unreadable is not
// dormant, and its notice takes the path a host takes.
func podNotifyRowDormant(front *session.Store, id string, now time.Time) (held, dormant bool) {
	info, persisted, err := front.GetPersistedResponse(id)
	if err != nil {
		return false, false
	}
	switch session.State(strings.TrimSpace(persisted.Metadata["state"])) {
	case session.StateAsleep, session.StateDrained, session.StateSuspended:
	default:
		return false, false
	}
	outcome, err := session.WakeRequestVerdict(info, persisted, false, now)
	if err != nil {
		return false, false
	}
	switch outcome {
	case session.WakeHeld:
		return true, true
	case session.WakeRecorded:
		return false, true
	}
	return false, false
}

// notifyDormantThroughSupervisor is "gc mail send --notify" to a dormant
// recipient from a session pod: the notice goes to the city's supervisor as a
// follow-up message with no resume, which records the wake (never over an
// operator's hold) and asks the controller to start the session. handled is
// false when the pod has no supervisor to ask, or the recipient is not
// dormant: the caller then runs the path a host runs, line for line.
//
// The notice carries no nudgeReference, so it is not withdrawn when the mail
// is read before it is delivered. When the supervisor does not answer, the
// wake is recorded on the shared registry and the notice queued on the shared
// volume, as a host does with no controller to poke; the controller starts the
// session at its next patrol. That is a deliberate exit 0 where the plan's
// AC-4 asks for a non-zero code: the mail is on the ledger and the output
// says what happened. A refusal of the supervisor that is not silence (grant,
// read-only, unknown city) is a podNotifyError.
//
// front is the session front door over the recipient's registry, nil when the
// caller has no store (the notice then takes the path of a host). queueOnVolume
// records the wake and queues the notice on the shared volume; it runs only
// when the supervisor did not answer.
func notifyDormantThroughSupervisor(target nudgeTarget, front *session.Store, queueOnVolume func() (session.WakeRequestOutcome, error), msg, messageID string) (handled, queued bool, err error) {
	sup, ok, err := podSupervisorTarget()
	switch {
	case err != nil:
		warnMailNotify("%v; the notice takes the path of a host", err)
		return false, false, nil
	case !ok:
		if note := podSupervisorNoAPINote("mail notify", sup); note != "" && nudgeWarningWriter != nil {
			fmt.Fprintln(nudgeWarningWriter, note) //nolint:errcheck // best-effort warning
		}
		return false, false, nil
	case front == nil || target.sessionID == "":
		return false, false, nil
	}
	held, dormant := podNotifyRowDormant(front, target.sessionID, time.Now().UTC())
	if !dormant {
		return false, false, nil
	}
	client, err := sup.client()
	if err != nil {
		return true, false, podNotifyError{msg: err.Error()}
	}
	key := ""
	if messageID != "" {
		key = mailNotifyOpKey(messageID)
	}
	res, err := client.SubmitSessionQueued(target.sessionID, msg, session.SubmitIntentFollowUp, key)
	if err == nil {
		reportPodNotify(target, res, held)
		return true, res.Queued, nil
	}
	if _, _, answered := api.ErrorStatus(err); answered {
		text := strings.TrimPrefix(podSupervisorError("mail notify", "POST /session/{id}/submit", sup, err), "gc mail notify: ")
		return true, false, podNotifyError{msg: text}
	}
	why := "the city's supervisor at " + sup.url + " did not answer"
	if !api.IsConnError(err) {
		why = "the city's supervisor at " + sup.url + " could not take the notice (" + err.Error() + ")"
	}
	outcome, ferr := queueOnVolume()
	if ferr != nil {
		return true, false, podNotifyError{msg: fmt.Sprintf("%s, and queueing the notice on the volume failed: %v", why, ferr)}
	}
	if outcome == session.WakeHeld {
		warnMailNotify("%s; queued for %s%s", why, target.agentKey(), queuedNudgeDowngradeNote(target, worker.NudgeQueuedHeld))
	} else {
		warnMailNotify("%s; the wake is recorded and the controller starts %s at its next patrol", why, target.agentKey())
	}
	return true, true, nil
}

// reportPodNotify says on the notify's warning line what the supervisor did
// with an accepted notice: the wake it requested, the hold that kept it, the
// reason the controller will not start the session, or that it did not say.
// held is the registry row's hold, read before the notice was sent.
func reportPodNotify(target nudgeTarget, res api.SessionSubmitResponse, held bool) {
	name := target.agentKey()
	switch {
	case res.Replayed:
		warnMailNotify("the notice for %s was already sent", name)
	case res.WillStart != nil && *res.WillStart:
		warnMailNotify("wake requested for %s; the controller was notified", name)
	case res.WillStart != nil && held:
		warnMailNotify("%s is held by an operator; no wake was requested (the notice is delivered once the hold is lifted)", name)
	case res.WillStart != nil:
		warnMailNotify("notice queued for %s, but the controller will not start it: %s", name, res.WillNotStartReason)
	default:
		warnMailNotify("notice accepted for %s; the supervisor did not say whether the controller will start it", name)
	}
}
