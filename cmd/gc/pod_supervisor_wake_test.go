package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/mail"
	"github.com/gastownhall/gascity/internal/reconcilekey"
	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/session"
)

// podWakeCity is a city with one asleep named session, as the shared volume
// holds it, and the pod's environment pointing at addr. The session row is
// made before the pod's variables are set: the fixture's own commands run on
// a host.
func podWakeCity(t *testing.T, addr func() string) (cityDir, id string) {
	t.Helper()
	cityDir = newSupervisorDownSessionCity(t)
	registerCityWithSupervisorForTest(t, cityDir)
	id = asleepNamedSessionForTest(t, cityDir)
	setPodSupervisorEnv(t, addr())
	return cityDir, id
}

// closedSupervisorURL is the address of a supervisor that is gone: a server
// that answered once and was shut down, so its port refuses connections.
func closedSupervisorURL(t *testing.T) string {
	t.Helper()
	fake := newFakeSupervisor(t, nil)
	url := fake.server.URL
	fake.server.Close()
	return url
}

// answerSubmit is the supervisor's answer to a submit: the 202 and, on the
// event stream, the request's result with the given will_start verdict.
func answerSubmit(t *testing.T, queued bool, willStart *bool, why string) func(w http.ResponseWriter, r *http.Request) {
	t.Helper()
	return func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/submit"):
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusAccepted)
			_ = json.NewEncoder(w).Encode(map[string]string{"request_id": "req-1", "event_cursor": "1"})
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/events/stream"):
			raw, err := json.Marshal(map[string]any{
				"seq":  2,
				"type": events.RequestResultSessionSubmit,
				"payload": map[string]any{
					"request_id": "req-1", "session_id": "sess-a", "queued": queued,
					"intent": string(session.SubmitIntentFollowUp), "will_start": willStart,
					"will_not_start_reason": why,
				},
			})
			if err != nil {
				t.Errorf("marshal event: %v", err)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write(append(append([]byte("data: "), raw...), '\n', '\n'))
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}
}

// TestPodSessionWakeAsksTheSupervisor: from a session pod, gc session wake is
// a POST of the supervisor's wake route under the op key, and the pod writes
// nothing to the shared registry itself.
func TestPodSessionWakeAsksTheSupervisor(t *testing.T) {
	fake := newFakeSupervisor(t, nil)
	cityDir, id := podWakeCity(t, func() string { return fake.server.URL })

	var stdout, stderr bytes.Buffer
	if code := cmdSessionWake([]string{"mayor"}, "wake-k", &stdout, &stderr, false); code != 0 {
		t.Fatalf("cmdSessionWake = %d, want 0; stderr=%s", code, stderr.String())
	}
	reqs := fake.requests()
	if len(reqs) != 1 {
		t.Fatalf("the supervisor saw %d requests, want 1", len(reqs))
	}
	r := reqs[0]
	if r.Method != http.MethodPost || r.URL.Path != "/v0/city/"+podTestCity+"/session/"+id+"/wake" {
		t.Fatalf("request = %s %s, want POST on the wake route of %s", r.Method, r.URL.Path, id)
	}
	if got := r.Header.Get("Idempotency-Key"); got != "wake-k" {
		t.Fatalf("Idempotency-Key = %q, want wake-k", got)
	}
	if got := r.Header.Get("X-GC-Request"); got != "true" {
		t.Fatalf("X-GC-Request = %q, want true", got)
	}
	if want := "Session " + id + ": wake requested."; !strings.Contains(stdout.String(), want) {
		t.Fatalf("stdout = %q, want %q", stdout.String(), want)
	}
	if got := onlySessionBead(t, cityDir).Metadata["wake_request"]; got != "" {
		t.Fatalf("wake_request = %q: the pod wrote the wake itself, the supervisor records it", got)
	}
}

func TestPodSessionWakeJSONAnswersLikeAHost(t *testing.T) {
	fake := newFakeSupervisor(t, nil)
	_, id := podWakeCity(t, func() string { return fake.server.URL })

	var stdout, stderr bytes.Buffer
	if code := cmdSessionWake([]string{id}, "", &stdout, &stderr, true); code != 0 {
		t.Fatalf("cmdSessionWake --json = %d, want 0; stderr=%s", code, stderr.String())
	}
	var got map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
		t.Fatalf("decoding %q: %v", stdout.String(), err)
	}
	if got["action"] != "wake" || got["session_id"] != id || got["state"] != "wake_requested" {
		t.Fatalf("json = %v, want the wake_requested result of session %s", got, id)
	}
	if n := len(fake.requests()); n != 1 {
		t.Fatalf("the supervisor saw %d requests, want 1", n)
	}
}

// TestPodSessionWakeRefusedByTheController: a wake the supervisor recorded but
// the controller will not act on is code 1 with the sentence a host prints.
func TestPodSessionWakeRefusedByTheController(t *testing.T) {
	fake := newFakeSupervisor(t, func(w http.ResponseWriter, _ *http.Request) {
		problem(w, http.StatusConflict, "wake recorded for session sess-a, but it will not start: its agent is suspended")
	})
	podWakeCity(t, func() string { return fake.server.URL })

	var stdout, stderr bytes.Buffer
	if code := cmdSessionWake([]string{"mayor"}, "", &stdout, &stderr, false); code != 1 {
		t.Fatalf("cmdSessionWake = %d, want 1; stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	want := "gc session wake: wake recorded for session sess-a, but it will not start: its agent is suspended"
	if !strings.Contains(stderr.String(), want) {
		t.Fatalf("stderr = %q, want %q", stderr.String(), want)
	}
	if stdout.Len() != 0 {
		t.Fatalf("stdout = %q, want nothing on a refused wake", stdout.String())
	}
}

// TestPodSessionWakeSupervisorGone: no supervisor, no wake: code 1, a message
// that says nothing was sent, and nothing recorded on the row.
func TestPodSessionWakeSupervisorGone(t *testing.T) {
	cityDir, _ := podWakeCity(t, func() string { return closedSupervisorURL(t) })

	var stdout, stderr bytes.Buffer
	if code := cmdSessionWake([]string{"mayor"}, "", &stdout, &stderr, false); code != 1 {
		t.Fatalf("cmdSessionWake = %d, want 1; stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	if !strings.Contains(stderr.String(), "the city's supervisor at") || !strings.Contains(stderr.String(), "did not answer") {
		t.Fatalf("stderr = %q, want the supervisor-did-not-answer message", stderr.String())
	}
	if got := onlySessionBead(t, cityDir).Metadata["wake_request"]; got != "" {
		t.Fatalf("wake_request = %q, want none recorded", got)
	}
}

// TestPodSessionWakeRefusalsUseThePodMessage: a refusal of the supervisor that
// is not a will-not-start gets the one pod message, without the server's text.
func TestPodSessionWakeRefusalsUseThePodMessage(t *testing.T) {
	fake := newFakeSupervisor(t, func(w http.ResponseWriter, _ *http.Request) {
		problem(w, http.StatusForbidden, "write grant rejected: Bearer sentinel-token")
	})
	podWakeCity(t, func() string { return fake.server.URL })

	var stdout, stderr bytes.Buffer
	if code := cmdSessionWake([]string{"mayor"}, "", &stdout, &stderr, false); code != 1 {
		t.Fatalf("cmdSessionWake = %d, want 1", code)
	}
	if !strings.Contains(stderr.String(), "requires a signed grant") || strings.Contains(stderr.String(), "sentinel-token") {
		t.Fatalf("stderr = %q, want the signed-grant message without the server's text", stderr.String())
	}
}

// TestPodSessionWakeNoAPIKeepsTheHostPath: GC_NO_API turns the supervisor off;
// the wake is the host's, recorded on the row, with one note saying so.
func TestPodSessionWakeNoAPIKeepsTheHostPath(t *testing.T) {
	fake := newFakeSupervisor(t, nil)
	cityDir, _ := podWakeCity(t, func() string { return fake.server.URL })
	t.Setenv("GC_NO_API", "1")

	var stdout, stderr bytes.Buffer
	if code := cmdSessionWake([]string{"mayor"}, "", &stdout, &stderr, false); code != 0 {
		t.Fatalf("cmdSessionWake = %d, want 0; stderr=%s", code, stderr.String())
	}
	if n := len(fake.requests()); n != 0 {
		t.Fatalf("the supervisor saw %d requests with GC_NO_API set, want 0", n)
	}
	if want := "gc session wake: GC_NO_API is set: not using the city's supervisor at " + fake.server.URL; !strings.Contains(stderr.String(), want) {
		t.Fatalf("stderr = %q, want %q", stderr.String(), want)
	}
	if got := onlySessionBead(t, cityDir).Metadata["wake_request"]; got != string(session.WakeCauseExplicit) {
		t.Fatalf("wake_request = %q, want the host's wake on the row", got)
	}
}

// podNotifyTarget resolves the notice's recipient the way gc mail send does.
func podNotifyTarget(t *testing.T, cityDir string) (nudgeTarget, beads.Store) {
	t.Helper()
	cfg, err := loadCityConfig(cityDir, io.Discard)
	if err != nil {
		t.Fatalf("loadCityConfig: %v", err)
	}
	nudges := openNudgeBeadStore(cityDir)
	target, err := resolveNudgeTargetInStore(cityDir, cfg, nudges, "mayor", false, false, nil)
	if err != nil {
		t.Fatalf("resolveNudgeTargetInStore: %v", err)
	}
	return target, nudges.Store
}

// notifyWarnings captures what the notice says on its warning line.
func notifyWarnings(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := nudgeWarningWriter
	nudgeWarningWriter = &buf
	t.Cleanup(func() { nudgeWarningWriter = prev })
	return &buf
}

func queuedForVolume(t *testing.T, cityDir string, target nudgeTarget) int {
	t.Helper()
	pending, inFlight, dead, err := listQueuedNudges(cityDir, target.agentKey(), time.Now())
	if err != nil {
		t.Fatalf("listQueuedNudges: %v", err)
	}
	return len(pending) + len(inFlight) + len(dead)
}

func setSessionMetadata(t *testing.T, cityDir, id string, meta map[string]string) {
	t.Helper()
	if err := openCitySessionStoreForTest(t, cityDir).Update(id, beads.UpdateOpts{Metadata: meta}); err != nil {
		t.Fatalf("Update(%s): %v", id, err)
	}
}

// TestPodMailNotifyToADormantRecipientAsksTheSupervisor (AC-5): the notice goes
// to the supervisor as a follow-up message with no resume, under the mail
// message's key; nothing is queued on the volume and no "no managed wake"
// line is written.
func TestPodMailNotifyToADormantRecipientAsksTheSupervisor(t *testing.T) {
	fake := newFakeSupervisor(t, answerSubmit(t, true, boolPtr(true), ""))
	cityDir, id := podWakeCity(t, func() string { return fake.server.URL })
	target, store := podNotifyTarget(t, cityDir)
	warnings := notifyWarnings(t)

	queued, err := deliverMailNotifyLegacy(target, store, runtime.NewFake(), mailNotifyText("human"), "msg-1")
	if err != nil || !queued {
		t.Fatalf("deliverMailNotifyLegacy = (%v, %v), want (true, nil): the supervisor queued it", queued, err)
	}
	var submit *http.Request
	for _, r := range fake.requests() {
		if r.Method == http.MethodPost {
			submit = r
		}
	}
	if submit == nil || submit.URL.Path != "/v0/city/"+podTestCity+"/session/"+id+"/submit" {
		t.Fatalf("no POST on the submit route of %s: %v", id, fake.requests())
	}
	if got := submit.Header.Get("Idempotency-Key"); got != "mail:msg-1" {
		t.Fatalf("Idempotency-Key = %q, want mail:msg-1", got)
	}
	if !strings.Contains(warnings.String(), "wake requested for") || !strings.Contains(warnings.String(), "the controller was notified") {
		t.Fatalf("warnings = %q, want the wake-requested line", warnings.String())
	}
	if strings.Contains(warnings.String(), "no managed wake") {
		t.Fatalf("warnings = %q, want no 'no managed wake' line", warnings.String())
	}
	if n := queuedForVolume(t, cityDir, target); n != 0 {
		t.Fatalf("%d items on the volume's queue, want none: the supervisor holds the notice", n)
	}
}

// TestPodMailNotifySendsNoResumeAndNoReference: the request body carries the
// follow_up intent and no resume (a resume would consume an operator's hold).
func TestPodMailNotifySendsNoResumeAndNoReference(t *testing.T) {
	var body map[string]any
	answer := answerSubmit(t, true, boolPtr(true), "")
	fake := newFakeSupervisor(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode submit body: %v", err)
			}
		}
		answer(w, r)
	})
	cityDir, _ := podWakeCity(t, func() string { return fake.server.URL })
	target, store := podNotifyTarget(t, cityDir)
	notifyWarnings(t)

	if _, err := deliverMailNotifyLegacy(target, store, runtime.NewFake(), mailNotifyText("human"), "msg-1"); err != nil {
		t.Fatalf("deliverMailNotifyLegacy: %v", err)
	}
	if _, present := body["resume"]; present {
		t.Fatalf("submit body = %v, want no resume", body)
	}
	if body["intent"] != string(session.SubmitIntentFollowUp) || body["message"] != mailNotifyText("human") {
		t.Fatalf("submit body = %v, want the follow_up notice", body)
	}
}

// TestPodMailNotifyToAHeldRecipientWakesNothing: an operator's hold stands; the
// notice is sent, the supervisor says it will not start the session, and the
// output says the recipient is held. The row's hold is untouched.
func TestPodMailNotifyToAHeldRecipientWakesNothing(t *testing.T) {
	fake := newFakeSupervisor(t, answerSubmit(t, true, boolPtr(false), "an operator holds the session"))
	cityDir, id := podWakeCity(t, func() string { return fake.server.URL })
	setSessionMetadata(t, cityDir, id, map[string]string{"sleep_intent": string(session.SleepReasonUserHold)})
	target, store := podNotifyTarget(t, cityDir)
	warnings := notifyWarnings(t)

	if _, err := deliverMailNotifyLegacy(target, store, runtime.NewFake(), mailNotifyText("human"), "msg-1"); err != nil {
		t.Fatalf("deliverMailNotifyLegacy: %v", err)
	}
	if !strings.Contains(warnings.String(), "held by an operator; no wake") {
		t.Fatalf("warnings = %q, want the held-by-an-operator line", warnings.String())
	}
	b := onlySessionBead(t, cityDir)
	if got := b.Metadata["sleep_intent"]; got != string(session.SleepReasonUserHold) {
		t.Fatalf("sleep_intent = %q, want the operator's hold intact", got)
	}
	if got := b.Metadata["wake_request"]; got != "" {
		t.Fatalf("wake_request = %q, want none: a held session is not woken", got)
	}
}

// TestPodMailNotifyWontStartSaysWhy: a dormant recipient the controller will not
// start for a reason that is not a hold gets that reason in the output.
func TestPodMailNotifyWontStartSaysWhy(t *testing.T) {
	fake := newFakeSupervisor(t, answerSubmit(t, true, boolPtr(false), "its agent is suspended"))
	cityDir, _ := podWakeCity(t, func() string { return fake.server.URL })
	target, store := podNotifyTarget(t, cityDir)
	warnings := notifyWarnings(t)

	if _, err := deliverMailNotifyLegacy(target, store, runtime.NewFake(), mailNotifyText("human"), "msg-1"); err != nil {
		t.Fatalf("deliverMailNotifyLegacy: %v", err)
	}
	if !strings.Contains(warnings.String(), "the controller will not start it: its agent is suspended") {
		t.Fatalf("warnings = %q, want the supervisor's reason", warnings.String())
	}
}

// TestPodMailNotifyToAnAwakeRecipientKeepsTheVolumeQueue (REQ-15): an awake
// recipient's notice takes the host's path, line for line: queued on the
// volume, and the supervisor is not asked.
func TestPodMailNotifyToAnAwakeRecipientKeepsTheVolumeQueue(t *testing.T) {
	for _, key := range []string{"", "msg-1"} {
		t.Run("message id "+key, func(t *testing.T) {
			fake := newFakeSupervisor(t, answerSubmit(t, true, boolPtr(true), ""))
			cityDir, id := podWakeCity(t, func() string { return fake.server.URL })
			setSessionMetadata(t, cityDir, id, map[string]string{"state": string(session.StateActive)})
			target, store := podNotifyTarget(t, cityDir)
			notifyWarnings(t)

			queued, err := deliverMailNotifyLegacy(target, store, runtime.NewFake(), mailNotifyText("human"), key)
			if err != nil || !queued {
				t.Fatalf("deliverMailNotifyLegacy = (%v, %v), want (true, nil)", queued, err)
			}
			if n := len(fake.requests()); n != 0 {
				t.Fatalf("the supervisor saw %d requests for an awake recipient, want 0", n)
			}
			if n := queuedForVolume(t, cityDir, target); n != 1 {
				t.Fatalf("%d items on the volume's queue, want 1", n)
			}
		})
	}
}

// TestPodMailNotifySupervisorGoneFallsBackToTheRecordedWake: a supervisor that
// does not answer leaves the host's fallback: the wake is recorded on the
// row, the notice queued on the volume, code 0 (a deliberate exit 0 where
// AC-4 asks for a non-zero code: the mail is posted and the output says what
// happened), and no poke is sent.
func TestPodMailNotifySupervisorGoneFallsBackToTheRecordedWake(t *testing.T) {
	cityDir, _ := podWakeCity(t, func() string { return closedSupervisorURL(t) })
	target, store := podNotifyTarget(t, cityDir)
	warnings := notifyWarnings(t)
	prevPoke := nudgePokeController
	nudgePokeController = func(string, reconcilekey.Key) error {
		t.Error("the fallback poked the controller")
		return nil
	}
	t.Cleanup(func() { nudgePokeController = prevPoke })

	queued, err := deliverMailNotifyLegacy(target, store, runtime.NewFake(), mailNotifyText("human"), "msg-1")
	if err != nil || !queued {
		t.Fatalf("deliverMailNotifyLegacy = (%v, %v), want (true, nil)", queued, err)
	}
	if !strings.Contains(warnings.String(), "did not answer; the wake is recorded and the controller starts") {
		t.Fatalf("warnings = %q, want the did-not-answer fallback line", warnings.String())
	}
	if got := onlySessionBead(t, cityDir).Metadata["wake_request"]; got != string(session.WakeCauseExplicit) {
		t.Fatalf("wake_request = %q, want the wake recorded on the row", got)
	}
	if n := queuedForVolume(t, cityDir, target); n != 1 {
		t.Fatalf("%d items on the volume's queue, want 1", n)
	}
}

// TestPodMailNotifyRefusedIsAnErrorAndQueuesNothing: a supervisor that refuses
// the notice (it needs a signed grant) is an error with the pod message; the
// notice is not queued as if it had been taken.
func TestPodMailNotifyRefusedIsAnErrorAndQueuesNothing(t *testing.T) {
	fake := newFakeSupervisor(t, func(w http.ResponseWriter, _ *http.Request) {
		problem(w, http.StatusUnauthorized, "missing X-GC-City-Write grant")
	})
	cityDir, _ := podWakeCity(t, func() string { return fake.server.URL })
	target, store := podNotifyTarget(t, cityDir)
	notifyWarnings(t)

	_, err := deliverMailNotifyLegacy(target, store, runtime.NewFake(), mailNotifyText("human"), "msg-1")
	var refused podNotifyError
	if !errors.As(err, &refused) {
		t.Fatalf("deliverMailNotifyLegacy error = %v, want a podNotifyError", err)
	}
	if !strings.Contains(err.Error(), "requires a signed grant") || strings.Contains(err.Error(), "X-GC") {
		t.Fatalf("error = %q, want the signed-grant message without a header name", err.Error())
	}
	if n := queuedForVolume(t, cityDir, target); n != 0 {
		t.Fatalf("%d items on the volume's queue, want none", n)
	}
}

// TestMailSendNotifyRefusalExitsNonZeroWithTheMailPosted: the mail is on the
// ledger and said so; a notice the supervisor refused makes the command exit
// non-zero, while any other notice failure keeps the code of the send.
func TestMailSendNotifyRefusalExitsNonZeroWithTheMailPosted(t *testing.T) {
	recipients := map[string]bool{"human": true, "mayor": true}
	tests := []struct {
		name     string
		notifyFn nudgeFunc
		wantCode int
	}{
		{"refused by the supervisor", func(string, string) (string, error) { return "", podNotifyError{msg: "refused"} }, 1},
		{"any other failure", func(string, string) (string, error) { return "", errors.New("boom") }, 0},
		{"delivered", func(string, string) (string, error) { return "", nil }, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mp := mail.NewFake()
			var stdout, stderr bytes.Buffer
			code := doMailSend(mp, events.Discard, recipients, "human", []string{"mayor", "subject", "body"}, tt.notifyFn, &stdout, &stderr)
			if code != tt.wantCode {
				t.Fatalf("doMailSend = %d, want %d; stderr=%s", code, tt.wantCode, stderr.String())
			}
			if !strings.Contains(stdout.String(), "Sent message") || len(mp.Messages()) != 1 {
				t.Fatalf("stdout = %q, messages = %d, want the mail posted and said", stdout.String(), len(mp.Messages()))
			}
		})
	}
}
