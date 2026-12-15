package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/api"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/session"
)

// newPodSessionCity is the city volume a session pod sees: the shared registry
// holds one session, "sess-a", that the registry says is asleep. The process is
// left with no pod variable set; a test that plays the pod calls
// setPodSupervisorEnv after it.
func newPodSessionCity(t *testing.T) (cityDir, sessionID string) {
	t.Helper()
	clearGCEnv(t)
	clearInheritedCityRoutingEnv(t)
	t.Setenv("GC_BEADS", "file")
	t.Setenv("GC_SESSION", "fake")
	cityDir = t.TempDir()
	if err := os.MkdirAll(filepath.Join(cityDir, ".gc"), 0o755); err != nil {
		t.Fatalf("MkdirAll(.gc): %v", err)
	}
	cityToml := "[workspace]\nname = \"pod-city\"\n\n[[agent]]\nname = \"worker\"\nprovider = \"codex\"\nstart_command = \"echo\"\n"
	if err := os.WriteFile(filepath.Join(cityDir, "city.toml"), []byte(cityToml), 0o644); err != nil {
		t.Fatalf("WriteFile(city.toml): %v", err)
	}
	t.Chdir(cityDir)
	t.Setenv("GC_CITY", cityDir)
	t.Setenv("GC_CITY_PATH", cityDir)
	store, err := openCityStoreAt(cityDir)
	if err != nil {
		t.Fatalf("openCityStoreAt: %v", err)
	}
	b, err := store.Create(beads.Bead{
		Title:  "sess-a",
		Type:   session.BeadType,
		Labels: []string{session.LabelSession},
		Metadata: map[string]string{
			"session_name": "sess-a",
			"agent_name":   "worker",
			"template":     "worker",
			"provider":     "codex",
			"state":        "asleep",
			"work_dir":     cityDir,
		},
	})
	if err != nil {
		t.Fatalf("create session bead: %v", err)
	}
	return cityDir, b.ID
}

// podSessionBody is one session as the supervisor's API serves it.
func podSessionBody(id, state string, supportsFollowUp *bool) map[string]any {
	body := map[string]any{
		"id": id, "template": "worker", "state": state, "title": "", "session_name": "sess-a",
		"provider": "codex", "created_at": "2026-04-23T10:00:00Z", "attached": false, "running": state == "active",
	}
	if supportsFollowUp != nil {
		body["submission_capabilities"] = map[string]any{
			"supports_follow_up": *supportsFollowUp, "supports_interrupt_now": true, "supports_steer": false,
		}
	}
	return body
}

// podSessionsAnswer is a supervisor that serves one session in the state it
// names, takes submits for it, and reports the result the test asks for.
type podSessionsAnswer struct {
	id string
	// state is the session's state in the supervisor's answers.
	state string
	// followUp is the session's follow_up capability; nil leaves it unreported.
	followUp *bool
	// result is the submit's terminal event; zero is delivered.
	result api.SessionSubmitSucceededPayload
	// submitStatus, when set, refuses the submit POST with it.
	submitStatus int
	submitDetail string
}

func (a podSessionsAnswer) serve(t *testing.T) func(w http.ResponseWriter, r *http.Request) {
	t.Helper()
	prefix := "/v0/city/" + podTestCity
	return func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == prefix+"/sessions":
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"items": []any{podSessionBody(a.id, a.state, a.followUp)}, "total": 1}) //nolint:errcheck
		case r.Method == http.MethodGet && r.URL.Path == prefix+"/session/"+a.id:
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(podSessionBody(a.id, a.state, a.followUp)) //nolint:errcheck
		case r.Method == http.MethodPost && r.URL.Path == prefix+"/session/"+a.id+"/submit":
			if a.submitStatus != 0 {
				problem(w, a.submitStatus, a.submitDetail)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusAccepted)
			json.NewEncoder(w).Encode(map[string]string{"request_id": "req-1", "event_cursor": "5"}) //nolint:errcheck
		case r.Method == http.MethodGet && r.URL.Path == prefix+"/events/stream":
			payload := a.result
			payload.RequestID, payload.SessionID = "req-1", a.id
			raw, err := json.Marshal(map[string]any{"type": events.RequestResultSessionSubmit, "payload": payload})
			if err != nil {
				t.Errorf("marshal submit result: %v", err)
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: " + string(raw) + "\n\n"))
		default:
			problem(w, http.StatusNotFound, "not_found: "+r.URL.Path)
		}
	}
}

// podSubmit returns the one submit the supervisor saw, decoded.
func podSubmit(t *testing.T, fake *fakeSupervisor, id string) (header http.Header, body map[string]any) {
	t.Helper()
	for _, r := range fake.requests() {
		if r.Method != http.MethodPost || r.URL.Path != "/v0/city/"+podTestCity+"/session/"+id+"/submit" {
			continue
		}
		if body != nil {
			t.Fatalf("the supervisor saw two submits, want one")
		}
		header = r.Header
		body = map[string]any{}
		if r.Body != nil {
			_ = json.NewDecoder(r.Body).Decode(&body)
		}
	}
	if body == nil {
		t.Fatalf("the supervisor saw no submit for %s; it saw %d other requests", id, len(fake.requests()))
	}
	return header, body
}

func TestPodSessionListShowsTheSupervisorsStates(t *testing.T) {
	_, id := newPodSessionCity(t)
	fake := newFakeSupervisor(t, podSessionsAnswer{id: id, state: "active"}.serve(t))
	setPodSupervisorEnv(t, fake.server.URL)

	var stdout, stderr bytes.Buffer
	if code := cmdSessionList("", "", false, &stdout, &stderr); code != 0 {
		t.Fatalf("cmdSessionList = %d, want 0; stderr=%s", code, stderr.String())
	}
	reqs := fake.requests()
	if len(reqs) == 0 || reqs[0].Method != http.MethodGet || reqs[0].URL.Path != "/v0/city/"+podTestCity+"/sessions" {
		t.Fatalf("the supervisor saw %d requests, want GET /v0/city/%s/sessions first", len(reqs), podTestCity)
	}
	if got := reqs[0].Header.Get("X-GC-Request"); got != "true" {
		t.Fatalf("X-GC-Request = %q, want true", got)
	}
	out := stdout.String()
	if !strings.Contains(out, id) || !strings.Contains(out, "active") {
		t.Fatalf("stdout = %q, want %s listed as the supervisor says: active", out, id)
	}
	if strings.Contains(out, "asleep") {
		t.Fatalf("stdout = %q shows the shared registry's state, not the supervisor's", out)
	}

	stdout.Reset()
	stderr.Reset()
	if code := cmdSessionList("", "", true, &stdout, &stderr); code != 0 {
		t.Fatalf("cmdSessionList --json = %d, want 0; stderr=%s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), `"state": "active"`) && !strings.Contains(stdout.String(), `"state":"active"`) {
		t.Fatalf("--json stdout = %q, want the supervisor's state", stdout.String())
	}
}

func TestPodSessionListWhenTheSupervisorIsDown(t *testing.T) {
	newPodSessionCity(t)
	fake := newFakeSupervisor(t, nil)
	setPodSupervisorEnv(t, fake.server.URL)
	fake.server.Close()

	var stdout, stderr bytes.Buffer
	if code := cmdSessionList("", "", false, &stdout, &stderr); code != 1 {
		t.Fatalf("cmdSessionList = %d, want 1; stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	if stdout.Len() != 0 {
		t.Fatalf("stdout = %q, want no list: the registry's states would be false", stdout.String())
	}
	for _, want := range []string{"gc session list: the city's supervisor at", "did not answer"} {
		if !strings.Contains(stderr.String(), want) {
			t.Fatalf("stderr = %q, want it to contain %q", stderr.String(), want)
		}
	}
}

func TestPodSessionNudgeGoesThroughTheSupervisor(t *testing.T) {
	tests := []struct {
		name       string
		delivery   nudgeDeliveryMode
		key        string
		wantIntent string
	}{
		{name: "default is a follow-up", delivery: nudgeDeliveryWaitIdle, wantIntent: "follow_up"},
		{name: "immediate is the default intent", delivery: nudgeDeliveryImmediate, wantIntent: "default"},
		{name: "the key travels", delivery: nudgeDeliveryWaitIdle, key: "k-1", wantIntent: "follow_up"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cityDir, id := newPodSessionCity(t)
			fake := newFakeSupervisor(t, podSessionsAnswer{id: id, state: "active", followUp: new(true)}.serve(t))
			setPodSupervisorEnv(t, fake.server.URL)

			var stdout, stderr bytes.Buffer
			if code := cmdSessionNudge([]string{"sess-a", "check", "mail"}, tt.delivery, tt.key, false, &stdout, &stderr); code != 0 {
				t.Fatalf("cmdSessionNudge = %d, want 0; stdout=%s stderr=%s", code, stdout.String(), stderr.String())
			}
			header, body := podSubmit(t, fake, id)
			if body["message"] != "check mail" || body["intent"] != tt.wantIntent {
				t.Fatalf("submit body = %v, want message %q and intent %q", body, "check mail", tt.wantIntent)
			}
			if _, resumes := body["resume"]; resumes {
				t.Fatalf("submit body = %v: a nudge does not override an operator's hold", body)
			}
			if got := header.Get("Idempotency-Key"); got != tt.key {
				t.Fatalf("Idempotency-Key = %q, want %q", got, tt.key)
			}
			if got := header.Get("X-GC-Request"); got != "true" {
				t.Fatalf("X-GC-Request = %q, want true", got)
			}
			if !strings.Contains(stdout.String(), "Nudged") {
				t.Fatalf("stdout = %q, want the delivery reported", stdout.String())
			}
			assertPodVolumeQueueEmpty(t, cityDir, id)
		})
	}
}

func TestPodSessionNudgeJSONReportsTheSupervisorsAnswer(t *testing.T) {
	_, id := newPodSessionCity(t)
	willStart := true
	fake := newFakeSupervisor(t, podSessionsAnswer{
		id: id, state: "asleep", followUp: new(true),
		result: api.SessionSubmitSucceededPayload{Queued: true, Intent: "follow_up", WillStart: &willStart},
	}.serve(t))
	setPodSupervisorEnv(t, fake.server.URL)

	var stdout, stderr bytes.Buffer
	if code := cmdSessionNudge([]string{"sess-a", "wake", "up"}, nudgeDeliveryWaitIdle, "", true, &stdout, &stderr); code != 0 {
		t.Fatalf("cmdSessionNudge = %d, want 0; stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	podSubmit(t, fake, id)
	var got sessionNudgeJSON
	if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
		t.Fatalf("stdout %q is not the nudge JSON: %v", stdout.String(), err)
	}
	if !got.OK || !got.Queued || got.Outcome != "queued" || got.SessionID != id || got.Delivery != "wait-idle" {
		t.Fatalf("nudge JSON = %+v, want ok, queued, session %s, delivery wait-idle", got, id)
	}
}

func TestPodSessionNudgeToAHeldSessionSaysItWillNotStart(t *testing.T) {
	_, id := newPodSessionCity(t)
	willStart := false
	fake := newFakeSupervisor(t, podSessionsAnswer{
		id: id, state: "asleep", followUp: new(true),
		result: api.SessionSubmitSucceededPayload{Queued: true, Intent: "follow_up", WillStart: &willStart, WillNotStartReason: "held by an operator; gc session wake clears the hold"},
	}.serve(t))
	setPodSupervisorEnv(t, fake.server.URL)

	var stdout, stderr bytes.Buffer
	if code := cmdSessionNudge([]string{"sess-a", "hello"}, nudgeDeliveryWaitIdle, "", false, &stdout, &stderr); code != 0 {
		t.Fatalf("cmdSessionNudge = %d, want 0: the nudge is queued; stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	for _, want := range []string{"Queued nudge", "will not start", "held by an operator"} {
		if !strings.Contains(stdout.String(), want) {
			t.Fatalf("stdout = %q, want it to contain %q", stdout.String(), want)
		}
	}
}

func TestPodSessionNudgeFallsBackToDefaultWhenFollowUpIsUnsupported(t *testing.T) {
	_, id := newPodSessionCity(t)
	fake := newFakeSupervisor(t, podSessionsAnswer{id: id, state: "active", followUp: new(false)}.serve(t))
	setPodSupervisorEnv(t, fake.server.URL)

	var stdout, stderr bytes.Buffer
	if code := cmdSessionNudge([]string{"sess-a", "hello"}, nudgeDeliveryWaitIdle, "", false, &stdout, &stderr); code != 0 {
		t.Fatalf("cmdSessionNudge = %d, want 0; stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	_, body := podSubmit(t, fake, id)
	if body["intent"] != "default" {
		t.Fatalf("intent = %v, want default: the session takes no follow_up", body["intent"])
	}
	if want := "does not take follow-up messages"; !strings.Contains(stderr.String(), want) {
		t.Fatalf("stderr = %q, want a note that says %q", stderr.String(), want)
	}
}

func TestPodSessionNudgeRefusals(t *testing.T) {
	tests := []struct {
		name   string
		answer func(id string) podSessionsAnswer
		down   bool
		want   []string
	}{
		{
			name:   "unknown session",
			answer: func(id string) podSessionsAnswer { return podSessionsAnswer{id: "no-such-session"} },
			want:   []string{"gc session nudge:", "not_found"},
		},
		{
			name: "submit refused for a grant",
			answer: func(id string) podSessionsAnswer {
				return podSessionsAnswer{id: id, state: "active", followUp: new(true), submitStatus: http.StatusUnauthorized, submitDetail: "missing X-GC-City-Write grant"}
			},
			want: []string{"gc session nudge: the city's supervisor requires a signed grant", "a session pod cannot mint"},
		},
		{
			name: "session still starting",
			answer: func(id string) podSessionsAnswer {
				return podSessionsAnswer{id: id, state: "active", followUp: new(true), submitStatus: http.StatusConflict, submitDetail: "session_starting: another holder has the runtime lease"}
			},
			want: []string{"still starting", "retry shortly"},
		},
		{
			name: "supervisor down",
			down: true,
			want: []string{"gc session nudge: the city's supervisor at", "did not answer", "nothing was sent"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cityDir, id := newPodSessionCity(t)
			answer := podSessionsAnswer{id: id, state: "active"}
			if tt.answer != nil {
				answer = tt.answer(id)
			}
			fake := newFakeSupervisor(t, answer.serve(t))
			setPodSupervisorEnv(t, fake.server.URL)
			if tt.down {
				fake.server.Close()
			}

			var stdout, stderr bytes.Buffer
			if code := cmdSessionNudge([]string{"sess-a", "hello"}, nudgeDeliveryWaitIdle, "", false, &stdout, &stderr); code != 1 {
				t.Fatalf("cmdSessionNudge = %d, want 1; stdout=%s stderr=%s", code, stdout.String(), stderr.String())
			}
			if strings.Contains(stdout.String(), "Nudged") || strings.Contains(stdout.String(), "Queued") {
				t.Fatalf("stdout = %q reports a nudge that did not happen", stdout.String())
			}
			for _, want := range tt.want {
				if !strings.Contains(stderr.String(), want) {
					t.Fatalf("stderr = %q, want it to contain %q", stderr.String(), want)
				}
			}
			assertPodVolumeQueueEmpty(t, cityDir, id)
		})
	}
}

func TestPodSessionNudgeQueueModeNeverCallsTheSupervisor(t *testing.T) {
	for _, withKey := range []bool{true, false} {
		name := "without the pod variables"
		if withKey {
			name = "with the pod variables"
		}
		t.Run(name, func(t *testing.T) {
			cityDir, id := newPodSessionCity(t)
			fake := newFakeSupervisor(t, podSessionsAnswer{id: id, state: "active", followUp: new(true)}.serve(t))
			if withKey {
				setPodSupervisorEnv(t, fake.server.URL)
			}

			var stdout, stderr bytes.Buffer
			if code := cmdSessionNudge([]string{"sess-a", "later"}, nudgeDeliveryQueue, "", false, &stdout, &stderr); code != 0 {
				t.Fatalf("cmdSessionNudge --delivery queue = %d, want 0; stdout=%s stderr=%s", code, stdout.String(), stderr.String())
			}
			if n := len(fake.requests()); n != 0 {
				t.Fatalf("the supervisor saw %d requests, want none: the queue is the volume's", n)
			}
			pending, _, _, err := listQueuedNudges(cityDir, id, time.Now())
			if err != nil {
				t.Fatalf("listQueuedNudges: %v", err)
			}
			if len(pending) != 1 {
				t.Fatalf("pending nudges = %d, want 1 on the volume's queue", len(pending))
			}
		})
	}
}

// setPodWithoutSupervisorAddress puts the process in the state of a session pod
// whose city never published the supervisor's address (no [session.k8s]
// api_url, or a pod created before the key): the pod's controller and city
// variables are set, GC_REMOTE_STAGE_API_URL is not, and GC_SESSION_ID names
// callerID, the session the pod belongs to.
func setPodWithoutSupervisorAddress(t *testing.T, callerID string) {
	t.Helper()
	setPodSupervisorEnv(t, "")
	t.Setenv("GC_SESSION_ID", callerID)
}

func TestPodSessionNudgeWithoutTheAddressRefusesALiveNudgeToAnotherSession(t *testing.T) {
	for _, mode := range []nudgeDeliveryMode{nudgeDeliveryImmediate, nudgeDeliveryWaitIdle} {
		t.Run(string(mode), func(t *testing.T) {
			cityDir, id := newPodSessionCity(t)
			setPodWithoutSupervisorAddress(t, "sess-b")

			var stdout, stderr bytes.Buffer
			if code := cmdSessionNudge([]string{"sess-a", "hello"}, mode, "", false, &stdout, &stderr); code != 1 {
				t.Fatalf("cmdSessionNudge --delivery %s = %d, want 1; stdout=%s stderr=%s", mode, code, stdout.String(), stderr.String())
			}
			for _, want := range []string{
				"gc session nudge: a session pod cannot reach another session's runtime",
				"nothing was sent",
				"--delivery queue",
				"gc mail send --notify",
			} {
				if !strings.Contains(stderr.String(), want) {
					t.Fatalf("stderr = %q, want it to contain %q", stderr.String(), want)
				}
			}
			if stdout.Len() != 0 {
				t.Fatalf("stdout = %q, want nothing: no nudge happened", stdout.String())
			}
			assertPodVolumeQueueEmpty(t, cityDir, id)
		})
	}
}

func TestPodSessionNudgeWithoutTheAddressRefusesWhenGCNoAPIKeepsTheSupervisorOut(t *testing.T) {
	cityDir, id := newPodSessionCity(t)
	fake := newFakeSupervisor(t, podSessionsAnswer{id: id, state: "active", followUp: new(true)}.serve(t))
	setPodSupervisorEnv(t, fake.server.URL)
	t.Setenv("GC_SESSION_ID", "sess-b")
	t.Setenv("GC_NO_API", "1")

	var stdout, stderr bytes.Buffer
	if code := cmdSessionNudge([]string{"sess-a", "hello"}, nudgeDeliveryWaitIdle, "", false, &stdout, &stderr); code != 1 {
		t.Fatalf("cmdSessionNudge = %d, want 1; stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	if want := "a session pod cannot reach another session's runtime"; !strings.Contains(stderr.String(), want) {
		t.Fatalf("stderr = %q, want it to contain %q", stderr.String(), want)
	}
	if n := len(fake.requests()); n != 0 {
		t.Fatalf("the supervisor saw %d requests, want none under GC_NO_API", n)
	}
	assertPodVolumeQueueEmpty(t, cityDir, id)
}

func TestPodSessionNudgeWithoutTheAddressStillReachesTheCallersOwnSession(t *testing.T) {
	cityDir, id := newPodSessionCity(t)
	setPodWithoutSupervisorAddress(t, id)

	var stdout, stderr bytes.Buffer
	if code := cmdSessionNudge([]string{"sess-a", "note to self"}, nudgeDeliveryWaitIdle, "", false, &stdout, &stderr); code != 0 {
		t.Fatalf("cmdSessionNudge to the caller's own session = %d, want 0 (the base's path); stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	if strings.Contains(stderr.String(), "cannot reach another session's runtime") {
		t.Fatalf("stderr = %q: a pod nudging its own session is not refused", stderr.String())
	}
	pending, _, _, err := listQueuedNudges(cityDir, id, time.Now())
	if err != nil {
		t.Fatalf("listQueuedNudges: %v", err)
	}
	if len(pending) != 1 {
		t.Fatalf("pending nudges = %d, want 1: the base queued it for the asleep session", len(pending))
	}
}

func TestPodSessionNudgeWithoutTheAddressQueueModeIsDeliveredByTheQueue(t *testing.T) {
	cityDir, id := newPodSessionCity(t)
	setPodWithoutSupervisorAddress(t, "sess-b")

	var stdout, stderr bytes.Buffer
	if code := cmdSessionNudge([]string{"sess-a", "later"}, nudgeDeliveryQueue, "", false, &stdout, &stderr); code != 0 {
		t.Fatalf("cmdSessionNudge --delivery queue = %d, want 0; stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	pending, _, _, err := listQueuedNudges(cityDir, id, time.Now())
	if err != nil {
		t.Fatalf("listQueuedNudges: %v", err)
	}
	if len(pending) != 1 {
		t.Fatalf("pending nudges = %d, want 1 on the volume's queue", len(pending))
	}
}

func TestSessionNudgeOutsideAPodIsNotRefusedForWantingTheSupervisor(t *testing.T) {
	cityDir, id := newPodSessionCity(t)
	t.Setenv("GC_SESSION_ID", "sess-b")

	var stdout, stderr bytes.Buffer
	if code := cmdSessionNudge([]string{"sess-a", "hello"}, nudgeDeliveryWaitIdle, "", false, &stdout, &stderr); code != 0 {
		t.Fatalf("cmdSessionNudge on a host with no pod variables = %d, want 0 (unchanged); stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	if strings.Contains(stderr.String(), "cannot reach another session's runtime") {
		t.Fatalf("stderr = %q: a host that is not a pod is never refused", stderr.String())
	}
	pending, _, _, err := listQueuedNudges(cityDir, id, time.Now())
	if err != nil {
		t.Fatalf("listQueuedNudges: %v", err)
	}
	if len(pending) != 1 {
		t.Fatalf("pending nudges = %d, want 1: the base queued it for the asleep session", len(pending))
	}
}

// assertPodVolumeQueueEmpty fails when a nudge reached the volume's queue: a
// nudge through the supervisor leaves nothing there for a dispatcher to
// deliver a second time.
func assertPodVolumeQueueEmpty(t *testing.T, cityDir, id string) {
	t.Helper()
	pending, inFlight, _, err := listQueuedNudges(cityDir, id, time.Now())
	if err != nil {
		t.Fatalf("listQueuedNudges: %v", err)
	}
	if len(pending)+len(inFlight) != 0 {
		t.Fatalf("the volume's queue holds %d nudges, want none", len(pending)+len(inFlight))
	}
}
