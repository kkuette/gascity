package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/gastownhall/gascity/internal/beads"
)

// podSessionAnswer is the session the fake supervisor reports for GET
// /session/{id}: running, as the registry row says awake.
func podSessionAnswer(w http.ResponseWriter, id string, running bool) {
	state := "asleep"
	if running {
		state = "active"
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"id": id, "template": "worker", "state": state, "title": "t", "session_name": "s-" + id,
		"created_at": "2026-01-01T00:00:00Z", "attached": false, "running": running,
	})
}

// podLifecycleSupervisor answers the session routes a reset or a handoff uses:
// GET /session/{id}, POST …/reset and POST …/kill (killStatus, with detail
// when it is a refusal).
func podLifecycleSupervisor(t *testing.T, id string, running bool, killStatus int, killDetail string) *fakeSupervisor {
	t.Helper()
	return newFakeSupervisor(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/session/"+id):
			podSessionAnswer(w, id, running)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/reset"):
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok", "id": id})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/kill"):
			if killStatus >= 400 {
				problem(w, killStatus, killDetail)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok", "id": id})
		default:
			problem(w, http.StatusNotFound, "not_found: no such route in the fake")
		}
	})
}

// onlyRequest returns the one request the fake saw whose method and path
// suffix match, failing when there is not exactly one.
func onlyRequest(t *testing.T, f *fakeSupervisor, method, suffix string) *http.Request {
	t.Helper()
	var found []*http.Request
	for _, r := range f.requests() {
		if r.Method == method && strings.HasSuffix(r.URL.Path, suffix) {
			found = append(found, r)
		}
	}
	if len(found) != 1 {
		t.Fatalf("fake supervisor saw %d %s …%s requests, want 1; all: %s", len(found), method, suffix, requestLines(f))
	}
	return found[0]
}

func requestLines(f *fakeSupervisor) string {
	var lines []string
	for _, r := range f.requests() {
		lines = append(lines, r.Method+" "+r.URL.String())
	}
	return strings.Join(lines, "; ")
}

func TestPodSessionResetGoesThroughTheSupervisor(t *testing.T) {
	h := newCLIOpHarness(t, map[string]string{"GC_OPS_LIFECYCLE": "auto"})
	c := newCLIOpCity(t, h, nil)
	fake := podLifecycleSupervisor(t, c.bead.ID, true, 0, "")
	setPodSupervisorEnv(t, fake.server.URL)

	var stdout, stderr bytes.Buffer
	code := cmdSessionReset([]string{c.bead.ID}, "k-reset", &stdout, &stderr, false)
	if code != 0 {
		t.Fatalf("cmdSessionReset = %d, want 0; stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	req := onlyRequest(t, fake, http.MethodPost, "/session/"+c.bead.ID+"/reset")
	if got := req.URL.Path; got != "/v0/city/"+podTestCity+"/session/"+c.bead.ID+"/reset" {
		t.Errorf("path = %q, want the city-scoped reset route", got)
	}
	if got := req.Header.Get("Idempotency-Key"); got != "k-reset" {
		t.Errorf("Idempotency-Key = %q, want the --key value", got)
	}
	if got := req.Header.Get("X-GC-Request"); got != "true" {
		t.Errorf("X-GC-Request = %q, want true", got)
	}
	if got := req.Header.Get("Authorization"); got != "" {
		t.Errorf("Authorization = %q, want none", got)
	}
	if want := "Session " + c.bead.ID + " reset requested. Controller will restart it fresh.\n"; stdout.String() != want {
		t.Errorf("stdout = %q, want %q", stdout.String(), want)
	}
	if ops := cliOpRows(t, h.opStore); len(ops) != 0 {
		t.Errorf("op rows = %+v, want none: the supervisor records its own op under the key", ops)
	}
}

func TestPodSessionResetJSONKeepsTheShapeOfAHost(t *testing.T) {
	h := newCLIOpHarness(t, map[string]string{"GC_OPS_LIFECYCLE": "auto"})
	c := newCLIOpCity(t, h, nil)
	fake := podLifecycleSupervisor(t, c.bead.ID, true, 0, "")
	setPodSupervisorEnv(t, fake.server.URL)

	var stdout, stderr bytes.Buffer
	if code := cmdSessionReset([]string{c.bead.ID}, "", &stdout, &stderr, true); code != 0 {
		t.Fatalf("cmdSessionReset --json = %d; stderr=%s", code, stderr.String())
	}
	var got map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
		t.Fatalf("stdout is not one JSON object: %v\n%s", err, stdout.String())
	}
	if got["command"] != "session reset" || got["action"] != "reset" || got["mode"] != "restart" || got["session_id"] != c.bead.ID || got["ok"] != true {
		t.Errorf("json = %v, want command/action/mode/session_id/ok of a restart", got)
	}
	if got := onlyRequest(t, fake, http.MethodPost, "/reset").Header.Get("Idempotency-Key"); got != "" {
		t.Errorf("Idempotency-Key = %q, want none when --key is empty", got)
	}
}

func TestPodSessionResetSupervisorFailures(t *testing.T) {
	tests := []struct {
		name   string
		status int
		detail string
		closed bool
		want   string
	}{
		{name: "401 is the grant message", status: http.StatusUnauthorized, detail: "missing X-GC-City-Write grant", want: "requires a signed grant"},
		{name: "403 read-only", status: http.StatusForbidden, detail: "read_only: mutations are disabled", want: "serves this city read-only"},
		{name: "supervisor down", closed: true, want: "did not answer"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newCLIOpHarness(t, map[string]string{"GC_OPS_LIFECYCLE": "auto"})
			c := newCLIOpCity(t, h, nil)
			fake := newFakeSupervisor(t, func(w http.ResponseWriter, _ *http.Request) { problem(w, tt.status, tt.detail) })
			setPodSupervisorEnv(t, fake.server.URL)
			if tt.closed {
				fake.server.Close()
			}
			var stdout, stderr bytes.Buffer
			code := cmdSessionReset([]string{c.bead.ID}, "", &stdout, &stderr, false)
			if code != 1 {
				t.Fatalf("cmdSessionReset = %d, want 1; stderr=%s", code, stderr.String())
			}
			if !strings.Contains(stderr.String(), "gc session reset: ") || !strings.Contains(stderr.String(), tt.want) {
				t.Errorf("stderr = %q, want a gc session reset message containing %q", stderr.String(), tt.want)
			}
			if strings.Contains(stderr.String(), "managed controller must be running") {
				t.Errorf("stderr = %q: the pod path fell through to the local controller check", stderr.String())
			}
			if stdout.Len() != 0 {
				t.Errorf("stdout = %q, want nothing", stdout.String())
			}
		})
	}
}

// podHandoffCity is a city whose registry holds the calling session and the
// target, as a pod sees the shared volume: no runtime for either.
func podHandoffCity(t *testing.T) (target beads.Bead, cityPath string) {
	t.Helper()
	h := newCLIOpHarness(t, map[string]string{"GC_OPS_LIFECYCLE": "auto"})
	// The target is a session the controller restarts, not a named one that
	// only an operator restarts.
	c := newCLIOpCity(t, h, map[string]string{namedSessionMetadataKey: "", namedSessionIdentityMetadata: ""})
	// The fake provider of the city has a runtime for the target; a pod has
	// none, so the test removes it: the supervisor alone knows it runs.
	if err := c.sp.Stop(c.name); err != nil {
		t.Fatalf("stopping the fake runtime: %v", err)
	}
	t.Setenv("GC_ALIAS", "pod-sender")
	t.Setenv("GC_SESSION_ID", "")
	t.Setenv("GC_AGENT", "")
	if _, err := c.sessions.Create(beads.Bead{
		Type: "session", Labels: []string{"gc:session"},
		Metadata: map[string]string{"alias": "pod-sender", "session_name": "s-pod-sender", "state": "awake", "template": "worker"},
	}); err != nil {
		t.Fatalf("creating the sender row: %v", err)
	}
	return c.bead, c.dir
}

func TestPodHandoffTargetKillsThroughTheSupervisorAfterTheMail(t *testing.T) {
	target, cityPath := podHandoffCity(t)
	fake := podLifecycleSupervisor(t, target.ID, true, 0, "")
	setPodSupervisorEnv(t, fake.server.URL)

	var stdout, stderr bytes.Buffer
	code := cmdHandoffRemoteWithForce([]string{"Context refresh", "Check beads"}, target.ID, false, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("cmdHandoffRemoteWithForce = %d, want 0; stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	reqs := fake.requests()
	if len(reqs) != 2 || reqs[0].Method != http.MethodGet || reqs[1].Method != http.MethodPost || !strings.HasSuffix(reqs[1].URL.Path, "/session/"+target.ID+"/kill") {
		t.Fatalf("requests = %s, want GET session then POST kill", requestLines(fake))
	}
	if got := reqs[1].URL.Query().Get("force"); got != "" {
		t.Errorf("force = %q, want none without --force", got)
	}
	if got := reqs[1].Header.Get("X-GC-Request"); got != "true" {
		t.Errorf("X-GC-Request = %q, want true", got)
	}
	if want := "Handoff: sent mail "; !strings.HasPrefix(stdout.String(), want) || !strings.Contains(stdout.String(), "killed session (reconciler will restart)") {
		t.Errorf("stdout = %q, want the base's output line", stdout.String())
	}
	mail := openCityMailStoreForTest(t, cityPath)
	if got := len(listOpenMessagesBothTiers(t, mail)); got != 1 {
		t.Errorf("handoff mails = %d, want 1", got)
	}
}

func TestPodHandoffTargetForwardsForceAndReturnsTheRefusalAsIs(t *testing.T) {
	target, cityPath := podHandoffCity(t)
	fake := podLifecycleSupervisor(t, target.ID, true, http.StatusConflict, "live_subagents: 2 background subagents")
	setPodSupervisorEnv(t, fake.server.URL)

	var stdout, stderr bytes.Buffer
	code := cmdHandoffRemoteWithForce([]string{"Context refresh"}, target.ID, true, &stdout, &stderr)
	if code != 1 {
		t.Fatalf("cmdHandoffRemoteWithForce = %d, want 1 on the server's 409", code)
	}
	if got := onlyRequest(t, fake, http.MethodPost, "/kill").URL.Query().Get("force"); got != "true" {
		t.Errorf("force = %q, want true: --force is forwarded", got)
	}
	for _, want := range []string{"live background subagents", "--force", "handoff mail"} {
		if !strings.Contains(stderr.String(), want) {
			t.Errorf("stderr = %q, want it to contain %q", stderr.String(), want)
		}
	}
	if got := len(listOpenMessagesBothTiers(t, openCityMailStoreForTest(t, cityPath))); got != 1 {
		t.Errorf("handoff mails = %d, want 1: the mail went before the kill and the message says so", got)
	}
}

func TestPodHandoffTargetWithoutASupervisorAnswerSendsNoMail(t *testing.T) {
	tests := []struct {
		name   string
		status int
		closed bool
		want   string
	}{
		{name: "supervisor down", closed: true, want: "did not answer"},
		{name: "401", status: http.StatusUnauthorized, want: "requires a signed grant"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			target, cityPath := podHandoffCity(t)
			fake := newFakeSupervisor(t, func(w http.ResponseWriter, _ *http.Request) { problem(w, tt.status, "missing X-GC-City-Write grant") })
			setPodSupervisorEnv(t, fake.server.URL)
			if tt.closed {
				fake.server.Close()
			}
			var stdout, stderr bytes.Buffer
			code := cmdHandoffRemoteWithForce([]string{"Context refresh"}, target.ID, false, &stdout, &stderr)
			if code != 1 {
				t.Fatalf("cmdHandoffRemoteWithForce = %d, want 1; stderr=%s", code, stderr.String())
			}
			if !strings.Contains(stderr.String(), "gc handoff: ") || !strings.Contains(stderr.String(), tt.want) {
				t.Errorf("stderr = %q, want a gc handoff message containing %q", stderr.String(), tt.want)
			}
			if got := len(listOpenMessagesBothTiers(t, openCityMailStoreForTest(t, cityPath))); got != 0 {
				t.Errorf("handoff mails = %d, want none: nothing may be sent before the supervisor answers", got)
			}
		})
	}
}

func TestPodHandoffTargetNotRunningSendsTheMailAndNoKill(t *testing.T) {
	target, cityPath := podHandoffCity(t)
	fake := podLifecycleSupervisor(t, target.ID, false, 0, "")
	setPodSupervisorEnv(t, fake.server.URL)

	var stdout, stderr bytes.Buffer
	if code := cmdHandoffRemoteWithForce([]string{"Context refresh"}, target.ID, false, &stdout, &stderr); code != 0 {
		t.Fatalf("cmdHandoffRemoteWithForce = %d; stderr=%s", code, stderr.String())
	}
	for _, r := range fake.requests() {
		if r.Method == http.MethodPost {
			t.Errorf("unexpected %s %s for a session that is not running", r.Method, r.URL.Path)
		}
	}
	if !strings.Contains(stdout.String(), "session not running; will be delivered on next start") {
		t.Errorf("stdout = %q, want the base's not-running line", stdout.String())
	}
	if got := len(listOpenMessagesBothTiers(t, openCityMailStoreForTest(t, cityPath))); got != 1 {
		t.Errorf("handoff mails = %d, want 1", got)
	}
}

// podEventsSupervisor answers the events list route, with a head index.
func podEventsSupervisor(t *testing.T) *fakeSupervisor {
	t.Helper()
	return newFakeSupervisor(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/events") {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("X-GC-Index", "42")
			_, _ = w.Write([]byte(`{"items":[],"total":0}`))
			return
		}
		problem(w, http.StatusNotFound, "not_found: no such route in the fake")
	})
}

func TestPodEventsReadThroughTheSupervisor(t *testing.T) {
	// A pod has no city directory and no local supervisor.
	t.Chdir(t.TempDir())
	t.Setenv("GC_CITY", "")
	t.Setenv("GC_DIR", "")
	fake := podEventsSupervisor(t)
	setPodSupervisorEnv(t, fake.server.URL)

	var stdout, stderr bytes.Buffer
	if code := cmdEventsSeq("", &stdout, &stderr); code != 0 {
		t.Fatalf("cmdEventsSeq = %d, want 0; stderr=%s", code, stderr.String())
	}
	if stdout.String() != "42\n" {
		t.Errorf("--seq stdout = %q, want the head index of the supervisor's city", stdout.String())
	}
	req := onlyRequest(t, fake, http.MethodGet, "/events")
	if req.URL.Path != "/v0/city/"+podTestCity+"/events" {
		t.Errorf("path = %q, want the pod city's events route", req.URL.Path)
	}
	if req.Header.Get("X-GC-Request") != "true" || req.Header.Get("Authorization") != "" {
		t.Errorf("headers = %v, want X-GC-Request and no Authorization", req.Header)
	}

	stdout.Reset()
	stderr.Reset()
	if code := cmdEvents("", "", "", nil, &stdout, &stderr); code != 0 {
		t.Fatalf("cmdEvents = %d, want 0; stderr=%s", code, stderr.String())
	}
	if got := len(fake.requests()); got != 2 {
		t.Errorf("requests = %s, want the list as a second request", requestLines(fake))
	}
}

func TestPodEventsExplicitAPIKeepsItsPriority(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("GC_CITY", "")
	t.Setenv("GC_DIR", "")
	pod := podEventsSupervisor(t)
	setPodSupervisorEnv(t, pod.server.URL)
	other := newFakeSupervisor(t, nil)
	scope, err := resolveEventsScope(other.server.URL)
	if err != nil {
		t.Fatalf("resolveEventsScope(--api): %v", err)
	}
	if scope.apiURL != other.server.URL || !scope.explicitAPI {
		t.Errorf("scope = %+v, want the explicit --api address", scope)
	}
	if got := len(pod.requests()); got != 0 {
		t.Errorf("the pod's supervisor saw %d requests, want none", got)
	}
}

func TestPodEventsSupervisorFailures(t *testing.T) {
	tests := []struct {
		name   string
		status int
		closed bool
		want   string
	}{
		{name: "supervisor down", closed: true, want: "did not answer"},
		{name: "401", status: http.StatusUnauthorized, want: "requires a signed grant"},
		{name: "421", status: http.StatusMisdirectedRequest, want: "allowed_hosts"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			t.Setenv("GC_CITY", "")
			t.Setenv("GC_DIR", "")
			fake := newFakeSupervisor(t, func(w http.ResponseWriter, _ *http.Request) {
				problem(w, tt.status, "host_not_allowed: the Host header is not allowed")
			})
			setPodSupervisorEnv(t, fake.server.URL)
			if tt.closed {
				fake.server.Close()
			}
			var stdout, stderr bytes.Buffer
			if code := cmdEventsSeq("", &stdout, &stderr); code != 1 {
				t.Fatalf("cmdEventsSeq = %d, want 1; stderr=%s", code, stderr.String())
			}
			if !strings.Contains(stderr.String(), "gc events: ") || !strings.Contains(stderr.String(), tt.want) {
				t.Errorf("stderr = %q, want a gc events message containing %q", stderr.String(), tt.want)
			}
			if strings.Contains(stderr.String(), "could not auto-discover") {
				t.Errorf("stderr = %q: the pod path fell through to discovery", stderr.String())
			}
		})
	}
}

func TestPodEventsFollowIsNotTheLocalDiscovery(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("GC_CITY", "")
	t.Setenv("GC_DIR", "")
	fake := newFakeSupervisor(t, func(w http.ResponseWriter, _ *http.Request) {
		problem(w, http.StatusUnauthorized, "missing X-GC-City-Write grant")
	})
	setPodSupervisorEnv(t, fake.server.URL)
	var stdout, stderr bytes.Buffer
	if code := cmdEventsFollow("", "", nil, 0, "", &stdout, &stderr); code != 1 {
		t.Fatalf("cmdEventsFollow = %d, want 1; stderr=%s", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "requires a signed grant") {
		t.Errorf("stderr = %q, want the pod's grant message", stderr.String())
	}
	if len(fake.requests()) == 0 {
		t.Error("the supervisor saw no request: --follow did not read from it")
	}
}

func TestPodEventsNoAPIKeepsTheBasePathWithANote(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("GC_CITY", "")
	t.Setenv("GC_DIR", "")
	fake := podEventsSupervisor(t)
	setPodSupervisorEnv(t, fake.server.URL)
	t.Setenv("GC_NO_API", "1")
	var stdout, stderr bytes.Buffer
	if code := cmdEventsSeq("", &stdout, &stderr); code != 1 {
		t.Fatalf("cmdEventsSeq = %d, want 1 (the base's discovery failure); stderr=%s", code, stderr.String())
	}
	if want := "gc events: GC_NO_API is set: not using the city's supervisor at " + fake.server.URL; !strings.Contains(stderr.String(), want) {
		t.Errorf("stderr = %q, want the note %q", stderr.String(), want)
	}
	if got := len(fake.requests()); got != 0 {
		t.Errorf("the supervisor saw %d requests, want none under GC_NO_API", got)
	}
}
