package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// The pod's environment as the k8s provider writes it, with every selector that
// would make a command target something else cleared. One site for the three
// variables so each test that needs a pod says so in a line.
const (
	podTestCity       = "pod-city"
	podTestController = "/city/pod-city"
)

// setPodSupervisorEnv puts the process in the state of a session pod whose
// operator published addr: the three pod variables set, and no flag, no
// GC_CITY_URL, GC_CITY_CONTEXT or GC_NO_API that would override them.
func setPodSupervisorEnv(t *testing.T, addr string) {
	t.Helper()
	t.Setenv(remoteStageAPIURLEnv, addr)
	t.Setenv(remoteStageCityEnv, podTestCity)
	t.Setenv(remoteStageControllerEnv, podTestController)
	t.Setenv("GC_CITY_URL", "")
	t.Setenv("GC_CITY_CONTEXT", "")
	t.Setenv("GC_NO_API", "")
	for _, flag := range []*string{&cityURLFlag, &cityNameFlag, &contextFlag, &cityFlag, &rigFlag} {
		old := *flag
		*flag = ""
		t.Cleanup(func() { *flag = old })
	}
}

// fakeSupervisor is the supervisor a pod talks to: it records what it was
// asked and answers with whatever answer says.
type fakeSupervisor struct {
	server *httptest.Server
	mu     sync.Mutex
	seen   []*http.Request
}

// newFakeSupervisor starts the one fake supervisor of this test file's tests.
// answer writes the response to a request; nil answers 204.
func newFakeSupervisor(t *testing.T, answer func(w http.ResponseWriter, r *http.Request)) *fakeSupervisor {
	t.Helper()
	f := &fakeSupervisor{}
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Keep the body readable after the handler returns: the recorded request
		// carries a copy.
		raw, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(raw))
		seen := r.Clone(r.Context())
		seen.Body = io.NopCloser(bytes.NewReader(raw))
		f.mu.Lock()
		f.seen = append(f.seen, seen)
		f.mu.Unlock()
		if answer == nil {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		answer(w, r)
	}))
	t.Cleanup(f.server.Close)
	return f
}

// requests returns what the supervisor was asked so far.
func (f *fakeSupervisor) requests() []*http.Request {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]*http.Request(nil), f.seen...)
}

// problem answers with an RFC 9457 problem document, as the supervisor does.
func problem(w http.ResponseWriter, status int, detail string) {
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"status": status, "title": http.StatusText(status), "detail": detail})
}

func TestPodSupervisorTargetDetection(t *testing.T) {
	const addr = "http://supervisor.test:8372"
	tests := []struct {
		name    string
		setup   func(t *testing.T)
		wantOK  bool
		wantErr bool
		noAPI   bool
	}{
		{name: "the three variables, nothing explicit", wantOK: true},
		{name: "address absent", setup: func(t *testing.T) { t.Setenv(remoteStageAPIURLEnv, "") }},
		{name: "address blank", setup: func(t *testing.T) { t.Setenv(remoteStageAPIURLEnv, "  ") }},
		{name: "controller absent", setup: func(t *testing.T) { t.Setenv(remoteStageControllerEnv, "") }},
		{name: "city absent", setup: func(t *testing.T) { t.Setenv(remoteStageCityEnv, "") }},
		{name: "--city flag", setup: func(t *testing.T) { cityFlag = "sess-a" }},
		{name: "--rig flag", setup: func(t *testing.T) { rigFlag = "sess-a" }},
		{name: "--city-url flag", setup: func(t *testing.T) { cityURLFlag = "http://other.test" }},
		{name: "--context flag", setup: func(t *testing.T) { contextFlag = "other" }},
		{name: "GC_CITY_URL", setup: func(t *testing.T) { t.Setenv("GC_CITY_URL", "http://other.test") }},
		{name: "GC_CITY_CONTEXT", setup: func(t *testing.T) { t.Setenv("GC_CITY_CONTEXT", "other") }},
		{name: "GC_NO_API", setup: func(t *testing.T) { t.Setenv("GC_NO_API", "1") }, noAPI: true},
		{name: "GC_NO_API=0 is not set", setup: func(t *testing.T) { t.Setenv("GC_NO_API", "0") }, wantOK: true},
		{name: "address with a path", setup: func(t *testing.T) { t.Setenv(remoteStageAPIURLEnv, addr+"/v0") }, wantErr: true},
		{name: "address with credentials", setup: func(t *testing.T) { t.Setenv(remoteStageAPIURLEnv, "http://user:hunter2@supervisor.test") }, wantErr: true},
		{name: "address without a scheme", setup: func(t *testing.T) { t.Setenv(remoteStageAPIURLEnv, "supervisor.test:8372") }, wantErr: true},
		{name: "address with a trailing slash", setup: func(t *testing.T) { t.Setenv(remoteStageAPIURLEnv, addr+"/") }, wantOK: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			setPodSupervisorEnv(t, addr)
			if tt.setup != nil {
				tt.setup(t)
			}
			sup, ok, err := podSupervisorTarget()
			if (err != nil) != tt.wantErr {
				t.Fatalf("podSupervisorTarget error = %v, want error %v", err, tt.wantErr)
			}
			if err != nil && (strings.Contains(err.Error(), "hunter2") || strings.Contains(err.Error(), "supervisor.test")) {
				t.Fatalf("the error repeats the address: %v", err)
			}
			if err != nil && !strings.Contains(err.Error(), remoteStageAPIURLEnv) {
				t.Fatalf("the error does not name %s: %v", remoteStageAPIURLEnv, err)
			}
			if ok != tt.wantOK {
				t.Fatalf("podSupervisorTarget ok = %v, want %v", ok, tt.wantOK)
			}
			if ok && (sup.url != addr || sup.city != podTestCity) {
				t.Fatalf("podSupervisorTarget = %+v, want url %q city %q", sup, addr, podTestCity)
			}
			note := podSupervisorNoAPINote("session list", sup)
			wantNote := ""
			if tt.noAPI {
				wantNote = "gc session list: GC_NO_API is set: not using the city's supervisor at " + addr
			}
			if note != wantNote {
				t.Fatalf("GC_NO_API note = %q, want %q", note, wantNote)
			}
		})
	}
}

func TestPodSupervisorClientSendsOnlyTheCSRFHeader(t *testing.T) {
	fake := newFakeSupervisor(t, nil)
	setPodSupervisorEnv(t, fake.server.URL)
	t.Setenv("GC_CONTROLLER_TOKEN", "sentinel-token")
	sup, ok, err := podSupervisorTarget()
	if err != nil || !ok {
		t.Fatalf("podSupervisorTarget = (%+v, %v, %v), want a pod target", sup, ok, err)
	}
	client, err := sup.client()
	if err != nil {
		t.Fatalf("client: %v", err)
	}
	if err := client.KillSession("sess-a"); err != nil {
		t.Fatalf("KillSession: %v", err)
	}
	reqs := fake.requests()
	if len(reqs) != 1 {
		t.Fatalf("the supervisor saw %d requests, want 1", len(reqs))
	}
	r := reqs[0]
	if r.Method != http.MethodPost || r.URL.Path != "/v0/city/"+podTestCity+"/session/sess-a/kill" {
		t.Fatalf("request = %s %s, want POST on the city's kill route", r.Method, r.URL.Path)
	}
	if got := r.Header.Get("X-GC-Request"); got != "true" {
		t.Fatalf("X-GC-Request = %q, want true", got)
	}
	for _, name := range []string{"Authorization", "X-GC-City-Write"} {
		if got := r.Header.Get(name); got != "" {
			t.Fatalf("%s = %q, want none: a pod carries no credential", name, got)
		}
	}
	if _, err := sup.eventsClient(); err != nil {
		t.Fatalf("eventsClient: %v", err)
	}
}

func TestPodSupervisorErrorMessages(t *testing.T) {
	const cmd = "session wake"
	const route = "POST /session/{id}/wake"
	answers := []struct {
		name   string
		status int
		detail string
		want   []string
		forbid []string
	}{
		{
			name: "missing grant", status: http.StatusUnauthorized, detail: "missing X-GC-City-Write grant",
			want:   []string{"gc session wake: the city's supervisor requires a signed grant for POST /session/{id}/wake", "a session pod cannot mint"},
			forbid: []string{"X-GC", "missing", "write grant"},
		},
		{
			name: "grant rejected", status: http.StatusForbidden, detail: "write grant rejected: Bearer sentinel-token",
			want:   []string{"requires a signed grant", "a session pod cannot mint"},
			forbid: []string{"X-GC", "sentinel-token", "Bearer", "rejected"},
		},
		{
			name: "read only", status: http.StatusForbidden, detail: "read_only: mutations disabled: server bound to non-localhost address",
			want: []string{"serves this city read-only", "a non-loopback bind without allow_mutations", "a session pod cannot change sessions through it"},
		},
		{
			name: "host not allowed", status: http.StatusMisdirectedRequest, detail: "host_not_allowed: supervisor Host header is not allowed",
			want: []string{"does not accept the host of GC_REMOTE_STAGE_API_URL", "[supervisor] allowed_hosts"},
		},
		{
			name: "city not running", status: http.StatusNotFound, detail: "not_found: city not found or not running: pod-city",
			want: []string{"serves no running city named pod-city (GC_REMOTE_STAGE_CITY)"},
		},
		{
			name: "live subagents", status: http.StatusConflict, detail: "live_subagents: sess-a has 2 live background subagents",
			want: []string{"refused", "live background subagents", "--force"},
		},
		{
			name: "session starting", status: http.StatusConflict, detail: "session_starting: another holder has the runtime lease",
			want: []string{"still starting", "retry shortly"},
		},
		{
			name: "anything else", status: http.StatusNotFound, detail: "not_found: session sess-b not found",
			want: []string{"gc session wake: POST /session/{id}/wake: API error: not_found: session sess-b not found"},
		},
	}
	for _, tt := range answers {
		t.Run(tt.name, func(t *testing.T) {
			fake := newFakeSupervisor(t, func(w http.ResponseWriter, _ *http.Request) { problem(w, tt.status, tt.detail) })
			setPodSupervisorEnv(t, fake.server.URL)
			sup, ok, err := podSupervisorTarget()
			if err != nil || !ok {
				t.Fatalf("podSupervisorTarget = (%+v, %v, %v)", sup, ok, err)
			}
			client, err := sup.client()
			if err != nil {
				t.Fatalf("client: %v", err)
			}
			err = client.WakeSessionWithKey("sess-a", "")
			if err == nil {
				t.Fatal("the supervisor refused, but the client reported success")
			}
			msg := podSupervisorError(cmd, route, sup, err)
			if !strings.HasPrefix(msg, "gc "+cmd+": ") {
				t.Fatalf("message %q does not lead with the command", msg)
			}
			for _, want := range tt.want {
				if !strings.Contains(msg, want) {
					t.Errorf("message %q does not contain %q", msg, want)
				}
			}
			for _, forbid := range tt.forbid {
				if strings.Contains(msg, forbid) {
					t.Errorf("message %q contains %q", msg, forbid)
				}
			}
			if strings.Contains(msg, "\n") {
				t.Errorf("message %q spans several lines", msg)
			}
		})
	}
}

func TestPodSupervisorErrorWhenTheSupervisorIsDown(t *testing.T) {
	fake := newFakeSupervisor(t, nil)
	setPodSupervisorEnv(t, fake.server.URL)
	sup, ok, err := podSupervisorTarget()
	if err != nil || !ok {
		t.Fatalf("podSupervisorTarget = (%+v, %v, %v)", sup, ok, err)
	}
	client, err := sup.client()
	if err != nil {
		t.Fatalf("client: %v", err)
	}
	fake.server.Close()
	err = client.WakeSessionWithKey("sess-a", "")
	if err == nil {
		t.Fatal("nothing answered, but the client reported success")
	}
	msg := podSupervisorError("session wake", "POST /session/{id}/wake", sup, err)
	for _, want := range []string{"gc session wake: the city's supervisor at " + sup.url + " did not answer", "nothing was sent"} {
		if !strings.Contains(msg, want) {
			t.Errorf("message %q does not contain %q", msg, want)
		}
	}
	if strings.Contains(msg, "request failed") || strings.Contains(msg, "/v0/city") {
		t.Errorf("message %q repeats the request instead of the cause", msg)
	}
}
