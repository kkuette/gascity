package main

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"strings"

	"github.com/gastownhall/gascity/internal/api"
	"github.com/gastownhall/gascity/internal/api/genclient"
	"github.com/gastownhall/gascity/internal/config"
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
	prefix := "gc " + cmd + ": "
	status, detail, answered := api.ErrorStatus(err)
	if !answered {
		if api.IsConnError(err) {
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
