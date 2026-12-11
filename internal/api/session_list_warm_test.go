package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/session"
)

// probeLogProvider is a provider that logs, in order, the calls a session list
// makes on it: one "is-running <name>" per IsRunning and, when the provider is
// a warmProbeProvider, one "warm <names...>" per warm-up.
type probeLogProvider struct {
	runtime.Provider
	mu  *sync.Mutex
	log *[]string
}

func (p probeLogProvider) record(entry string) {
	p.mu.Lock()
	*p.log = append(*p.log, entry)
	p.mu.Unlock()
}

func (p probeLogProvider) IsRunning(name string) bool {
	p.record("is-running " + name)
	return p.Provider.IsRunning(name)
}

// warmProbeProvider adds the optional warm-up capability.
type warmProbeProvider struct{ probeLogProvider }

func (p warmProbeProvider) WarmSessionProbes(names []string) {
	p.record("warm " + strings.Join(names, " "))
}

var _ runtime.ProbeWarmer = warmProbeProvider{}

// sessionListRoutes serves GET /sessions through both handlers that build a
// page: the city route and the legacy one.
func sessionListRoutes(t *testing.T, state *sessionListWakeReasonerState) map[string]func(query string) []sessionResponse {
	t.Helper()
	srv := New(state)
	h := newTestCityHandlerWith(t, state, srv)
	decode := func(rec *httptest.ResponseRecorder) []sessionResponse {
		t.Helper()
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d; body=%s", rec.Code, rec.Body.String())
		}
		var body struct {
			Items []sessionResponse `json:"items"`
		}
		if err := json.NewDecoder(rec.Body).Decode(&body); err != nil {
			t.Fatalf("decode: %v", err)
		}
		return body.Items
	}
	return map[string]func(string) []sessionResponse{
		"city": func(query string) []sessionResponse {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, cityURL(state, "/sessions"+query), nil))
			return decode(rec)
		},
		"legacy": func(query string) []sessionResponse {
			rec := httptest.NewRecorder()
			srv.legacySessionHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v0/sessions"+query, nil))
			return decode(rec)
		},
	}
}

func newWarmListState(t *testing.T, warm bool) (*sessionListWakeReasonerState, *[]string) {
	t.Helper()
	fs := newSessionFakeState(t)
	for _, title := range []string{"one", "two", "three"} {
		createTestSession(t, fs.cityBeadStore, fs.sp, title)
	}
	var (
		mu  sync.Mutex
		log []string
	)
	base := probeLogProvider{Provider: fs.sp, mu: &mu, log: &log}
	if warm {
		fs.sessionProvider = warmProbeProvider{probeLogProvider: base}
	} else {
		fs.sessionProvider = base
	}
	return &sessionListWakeReasonerState{fakeState: fs, reasons: map[string][]string{}}, &log
}

func (s *sessionListWakeReasonerState) Closed(t *testing.T, id string) {
	t.Helper()
	if err := s.cityBeadStore.Close(id); err != nil {
		t.Fatalf("Close(%s): %v", id, err)
	}
}

// TestSessionListWarmsTheProbesOfTheOverlayOnce (T-API-1): a list asks the
// provider once, before the runtime overlay reads any session, with the runtime
// names of the sessions the overlay is about to probe: the open sessions the
// state and template filters keep, and not a closed one or one the filters
// drop. The overlay reads every such session before the page is cut, so the
// page limit does not narrow the call. Neither the overlay nor the row loop
// changes: they read the same sessions as before, in the same order.
func TestSessionListWarmsTheProbesOfTheOverlayOnce(t *testing.T) {
	for _, route := range []string{"city", "legacy"} {
		t.Run(route, func(t *testing.T) {
			state, log := newWarmListState(t, true)
			list := sessionListRoutes(t, state)[route]

			all := list("?state=all")
			if len(all) != 3 {
				t.Fatalf("rows = %d, want 3", len(all))
			}
			closed := all[len(all)-1]
			state.Closed(t, closed.ID)
			var open []string
			for _, r := range all {
				if r.ID != closed.ID {
					open = append(open, r.SessionName)
				}
			}
			slices.Sort(open)

			for _, tc := range []struct {
				query string
				want  []string // nil: no warm-up at all
			}{
				{query: "", want: open},
				{query: "?state=all", want: open},
				{query: "?state=active", want: open},
				{query: "?state=all&limit=1", want: open},
				{query: "?state=closed"},
				{query: "?state=asleep"},
				{query: "?template=no-such-template"},
			} {
				*log = nil
				list(tc.query)
				var warms []string
				for i, entry := range *log {
					if !strings.HasPrefix(entry, "warm ") {
						continue
					}
					if i != 0 {
						t.Errorf("%q: the warm-up came after %q, want before every read: %v", tc.query, (*log)[0], *log)
					}
					warms = append(warms, entry)
				}
				if tc.want == nil {
					if len(warms) != 0 {
						t.Errorf("%q: warmed %v, want no warm-up: the overlay probes none of these", tc.query, warms)
					}
					continue
				}
				if len(warms) != 1 {
					t.Errorf("%q: warm-ups = %d, want exactly 1: %v", tc.query, len(warms), *log)
					continue
				}
				got := strings.Fields(strings.TrimPrefix(warms[0], "warm "))
				slices.Sort(got)
				if !slices.Equal(got, tc.want) {
					t.Errorf("%q: warmed %v, want %v", tc.query, got, tc.want)
				}
			}
		})
	}
}

// TestSessionListWithoutTheWarmCapabilityAsksNothingMore (T-API-2): a provider
// without the capability is asked exactly what it was asked before, and a
// provider with it is asked exactly the same reads plus the one warm-up.
func TestSessionListWithoutTheWarmCapabilityAsksNothingMore(t *testing.T) {
	for _, route := range []string{"city", "legacy"} {
		t.Run(route, func(t *testing.T) {
			plain, plainLog := newWarmListState(t, false)
			warm, warmLog := newWarmListState(t, true)

			sessionListRoutes(t, plain)[route]("")
			sessionListRoutes(t, warm)[route]("")

			if n := countPrefix(*plainLog, "warm "); n != 0 {
				t.Errorf("a provider without the capability was warmed %d times", n)
			}
			if len(*plainLog) == 0 || countPrefix(*plainLog, "is-running ") != len(*plainLog) {
				t.Errorf("a provider without the capability was asked something other than IsRunning: %v", *plainLog)
			}
			// Same reads, same order, session names aside (the two fixtures
			// create their own sessions): only the warm-up is added.
			var withoutWarm []string
			for _, entry := range *warmLog {
				if !strings.HasPrefix(entry, "warm ") {
					withoutWarm = append(withoutWarm, entry)
				}
			}
			if len(withoutWarm) != len(*plainLog) {
				t.Errorf("reads with the capability = %d, without = %d: the warm-up must add no read\nwith: %v\nwithout: %v", len(withoutWarm), len(*plainLog), *warmLog, *plainLog)
			}
			if n := countPrefix(*warmLog, "warm "); n != 1 {
				t.Errorf("warm-ups = %d, want 1: %v", n, *warmLog)
			}
		})
	}
}

// TestSessionListWakeReasonsAreComputedAfterTheWarmUp (T-API-3): with
// wake_reasons=true the page is warmed once, before the rows and before the
// reasoner reads the inactive rows (which asks the provider whether each is
// attached): the reasoner's per-row reads find the memory the warm-up filled.
// The count a row pays after the warm-up is established at the provider's level
// in internal/runtime/k8s (TestWarmSessionProbesPageExecBound: IsRunning,
// IsAttached and the activity read of every row, 0 execs after the warm-up).
func TestSessionListWakeReasonsAreComputedAfterTheWarmUp(t *testing.T) {
	// Only the city route computes wake reasons; the legacy route has none.
	for _, route := range []string{"city"} {
		t.Run(route, func(t *testing.T) {
			state, log := newWarmListState(t, true)
			var reasonerSaw []string
			wrapped := &orderedWakeReasoner{sessionListWakeReasonerState: state, log: log, saw: &reasonerSaw}
			srv := New(wrapped)
			h := newTestCityHandlerWith(t, wrapped, srv)

			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, cityURL(wrapped, "/sessions?wake_reasons=true"), nil))
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d; body=%s", rec.Code, rec.Body.String())
			}
			if n := countPrefix(*log, "warm "); n != 1 {
				t.Fatalf("warm-ups = %d, want 1: %v", n, *log)
			}
			warmAt, reasonerAt := slices.IndexFunc(*log, func(s string) bool { return strings.HasPrefix(s, "warm ") }), slices.Index(*log, "wake-reasons")
			if reasonerAt < 0 {
				t.Fatalf("the reasoner was not asked: %v", *log)
			}
			if warmAt > reasonerAt {
				t.Errorf("the reasoner ran before the warm-up: %v", *log)
			}
			if len(reasonerSaw) != 3 {
				t.Errorf("the reasoner saw %d rows, want the page's 3", len(reasonerSaw))
			}
		})
	}
}

// orderedWakeReasoner records the moment the reasoner is asked in the provider's
// log, so a test can order it against the warm-up.
type orderedWakeReasoner struct {
	*sessionListWakeReasonerState
	log *[]string
	saw *[]string
}

func (o *orderedWakeReasoner) SessionListWakeReasons(listed []session.Info, persisted map[string]session.Info) map[string][]string {
	*o.log = append(*o.log, "wake-reasons")
	for _, info := range listed {
		*o.saw = append(*o.saw, info.ID)
	}
	return o.sessionListWakeReasonerState.SessionListWakeReasons(listed, persisted)
}

func countPrefix(log []string, prefix string) int {
	n := 0
	for _, entry := range log {
		if strings.HasPrefix(entry, prefix) {
			n++
		}
	}
	return n
}
