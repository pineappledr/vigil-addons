package hub

import (
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

const (
	testVigilToken = "vigil-registration-token-0123456789"
	testHubPSK     = "hub-psk-abcdef0123456789abcdef0123"
)

// fakeAgent records every request the hub forwards to it.
type fakeAgent struct {
	mu    sync.Mutex
	paths []string
	auths []string
	srv   *httptest.Server
}

func newFakeAgent(t *testing.T) *fakeAgent {
	t.Helper()
	fa := &fakeAgent{}
	fa.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fa.mu.Lock()
		fa.paths = append(fa.paths, r.Method+" "+r.URL.Path)
		fa.auths = append(fa.auths, r.Header.Get("Authorization"))
		fa.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"status":"accepted"}`)
	}))
	t.Cleanup(fa.srv.Close)
	return fa
}

func (fa *fakeAgent) requests() []string {
	fa.mu.Lock()
	defer fa.mu.Unlock()
	return append([]string(nil), fa.paths...)
}

// newTestHub builds a hub with one registered agent ("node1") and the given
// Vigil registration token ("" = none configured).
func newTestHub(t *testing.T, vigilToken string) (*Server, *fakeAgent) {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	dir := t.TempDir()
	reg, err := NewAgentRegistry(dir, logger)
	if err != nil {
		t.Fatal(err)
	}
	fa := newFakeAgent(t)
	reg.Register(AgentRegistration{AgentID: "node1", Hostname: "node1", AdvertiseAddr: strings.TrimPrefix(fa.srv.URL, "http://")})
	agg := NewAggregator(nil, reg, testHubPSK, AlertThresholds{}, logger)
	return NewServer(reg, agg, testHubPSK, vigilToken, ":0", dir, logger), fa
}

func do(t *testing.T, s *Server, method, path, body, auth string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	return rec
}

// guardedRoutes are the hub routes that change state or return a secret.
var guardedRoutes = []struct {
	name, method, path, body string
}{
	{"deploy-info", http.MethodGet, "/api/deploy-info", ""},
	{"execute", http.MethodPost, "/api/execute", `{"agent_id":"node1","command":"burnin","target":"/dev/sdz"}`},
	{"rotate-psk", http.MethodPost, "/api/rotate-psk", `{"confirm":"ROTATE"}`},
	{"delete-agent", http.MethodDelete, "/api/agents/node1", ""},
	{"cancel-job", http.MethodDelete, "/api/jobs/job-1", ""},
}

// Every state-changing or secret-returning route must reject a caller that
// does not present the Vigil registration token. Nothing may reach the agent,
// the PSK must not change, and the response must not carry the PSK.
func TestGuardedRoutes_RejectWithoutVigilToken(t *testing.T) {
	creds := map[string]string{
		"no header":   "",
		"wrong token": "Bearer not-the-token",
		"agent psk":   "Bearer " + testHubPSK,
		"not bearer":  testVigilToken,
	}
	for _, rt := range guardedRoutes {
		for credName, auth := range creds {
			t.Run(rt.name+"/"+credName, func(t *testing.T) {
				s, fa := newTestHub(t, testVigilToken)
				rec := do(t, s, rt.method, rt.path, rt.body, auth)

				if rec.Code != http.StatusUnauthorized {
					t.Errorf("status = %d, want 401 (body %s)", rec.Code, rec.Body.String())
				}
				if strings.Contains(rec.Body.String(), testHubPSK) {
					t.Error("response leaks the hub PSK")
				}
				if got := fa.requests(); len(got) != 0 {
					t.Errorf("request reached the agent: %v", got)
				}
				if s.getPSK() != testHubPSK {
					t.Error("PSK changed")
				}
				if s.registry.Get("node1") == nil {
					t.Error("agent was deleted")
				}
			})
		}
	}
}

// With no Vigil token configured the guarded routes stay closed.
func TestGuardedRoutes_ClosedWhenNoTokenConfigured(t *testing.T) {
	for _, rt := range guardedRoutes {
		t.Run(rt.name, func(t *testing.T) {
			s, fa := newTestHub(t, "")
			for _, auth := range []string{"", "Bearer ", "Bearer x"} {
				if rec := do(t, s, rt.method, rt.path, rt.body, auth); rec.Code != http.StatusUnauthorized {
					t.Errorf("auth %q: status = %d, want 401", auth, rec.Code)
				}
			}
			if got := fa.requests(); len(got) != 0 {
				t.Errorf("request reached the agent: %v", got)
			}
		})
	}
}

// The real UI paths: the "execute" form and the Rotate PSK button go through
// vigil-server's /action proxy, the wizard prefill and the DELETE row actions
// through its /proxy; both send Authorization: Bearer <registration token>.
func TestVigilServerCalls_WithToken(t *testing.T) {
	bearer := "Bearer " + testVigilToken

	t.Run("execute action", func(t *testing.T) {
		s, fa := newTestHub(t, testVigilToken)
		data, _ := json.Marshal(map[string]interface{}{"agent_id": "node1", "command": "smart", "target": "/dev/sdz"})
		rec := do(t, s, http.MethodPost, "/api/execute", string(data), bearer)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d (body %s)", rec.Code, rec.Body.String())
		}
		if got := fa.requests(); len(got) != 1 || got[0] != "POST /api/execute" {
			t.Fatalf("agent requests = %v", got)
		}
	})

	t.Run("cancel job via proxy", func(t *testing.T) {
		s, fa := newTestHub(t, testVigilToken)
		do(t, s, http.MethodDelete, "/api/jobs/job-1", "", bearer)
		if got := fa.requests(); len(got) != 1 || got[0] != "DELETE /api/jobs/job-1" {
			t.Fatalf("agent requests = %v", got)
		}
	})

	t.Run("delete agent via proxy", func(t *testing.T) {
		s, _ := newTestHub(t, testVigilToken)
		if rec := do(t, s, http.MethodDelete, "/api/agents/node1", "", bearer); rec.Code != http.StatusOK {
			t.Fatalf("status = %d", rec.Code)
		}
	})

	t.Run("deploy-info prefill via proxy", func(t *testing.T) {
		s, _ := newTestHub(t, testVigilToken)
		rec := do(t, s, http.MethodGet, "/api/deploy-info", "", bearer)
		var got map[string]string
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &got) != nil || got["hub_psk"] != testHubPSK {
			t.Fatalf("status = %d body = %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("rotate-psk action", func(t *testing.T) {
		s, _ := newTestHub(t, testVigilToken)
		rec := do(t, s, http.MethodPost, "/api/rotate-psk", `{"confirm":"ROTATE"}`, bearer)
		var got map[string]string
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &got) != nil {
			t.Fatalf("status = %d body = %s", rec.Code, rec.Body.String())
		}
		if got["hub_psk"] == "" || got["hub_psk"] != s.getPSK() || s.getPSK() == testHubPSK {
			t.Errorf("PSK not rotated: response %v", got)
		}
	})
}

// Agent registration keeps using the PSK; the Vigil token does not open it.
func TestAgentRegister_StillUsesPSK(t *testing.T) {
	s, _ := newTestHub(t, testVigilToken)
	body := `{"agent_id":"node2","hostname":"node2","advertise_addr":"127.0.0.1:1"}`
	if rec := do(t, s, http.MethodPost, "/api/agents/register", body, "Bearer "+testHubPSK); rec.Code != http.StatusOK {
		t.Errorf("register with PSK: status = %d, want 200", rec.Code)
	}
	if rec := do(t, s, http.MethodPost, "/api/agents/register", body, "Bearer wrong-psk"); rec.Code != http.StatusUnauthorized {
		t.Errorf("register with a wrong PSK: status = %d, want 401", rec.Code)
	}
	if rec := do(t, s, http.MethodPost, "/api/agents/register", body, "Bearer "+testVigilToken); rec.Code == http.StatusOK {
		t.Error("register with the Vigil token must be rejected")
	}
}

// Read-only, non-secret GETs used by the UI stay open.
func TestReadOnlyRoutes_StayOpen(t *testing.T) {
	s, _ := newTestHub(t, testVigilToken)
	for _, path := range []string{"/health", "/api/agents", "/api/jobs/active", "/api/smart/deltas", "/api/logs/history"} {
		if rec := do(t, s, http.MethodGet, path, "", ""); rec.Code != http.StatusOK {
			t.Errorf("GET %s: status = %d, want 200", path, rec.Code)
		}
	}
}

func (fa *fakeAgent) authHeaders() []string {
	fa.mu.Lock()
	defer fa.mu.Unlock()
	return append([]string(nil), fa.auths...)
}

// Every call the hub makes to an agent carries the current hub PSK, which
// the agent requires on the routes that start or abort a job.
func TestHubToAgentCalls_SendPSK(t *testing.T) {
	s, fa := newTestHub(t, testVigilToken)
	bearer := "Bearer " + testVigilToken
	do(t, s, http.MethodPost, "/api/execute", `{"agent_id":"node1","command":"smart","target":"/dev/sdz"}`, bearer)
	do(t, s, http.MethodDelete, "/api/jobs/job-1", "", bearer)
	do(t, s, http.MethodGet, "/api/jobs/history", "", "")
	do(t, s, http.MethodGet, "/api/jobs/job-1", "", "")

	got := fa.authHeaders()
	if len(got) != 4 {
		t.Fatalf("agent got %d requests (%v), want 4", len(got), fa.requests())
	}
	for i, a := range got {
		if a != "Bearer "+testHubPSK {
			t.Errorf("%s: Authorization = %q, want the hub PSK", fa.requests()[i], a)
		}
	}

	// After a rotation the hub presents the new PSK.
	do(t, s, http.MethodPost, "/api/rotate-psk", `{"confirm":"ROTATE"}`, bearer)
	do(t, s, http.MethodPost, "/api/execute", `{"agent_id":"node1","command":"smart","target":"/dev/sdz"}`, bearer)
	got = fa.authHeaders()
	if last := got[len(got)-1]; last != "Bearer "+s.getPSK() || s.getPSK() == testHubPSK {
		t.Errorf("after rotate: Authorization = %q, want the new PSK", last)
	}
}

// The agent telemetry websocket must accept the PSK in force after a
// rotation and reject the old one.
func TestTelemetryWebsocket_FollowsRotatedPSK(t *testing.T) {
	s, _ := newTestHub(t, testVigilToken)
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/api/agents/node1/telemetry"

	dial := func(psk string) int {
		h := http.Header{}
		h.Set("Authorization", "Bearer "+psk)
		conn, resp, err := websocket.DefaultDialer.Dial(wsURL, h)
		if err == nil {
			conn.Close()
			return http.StatusSwitchingProtocols
		}
		if resp == nil {
			t.Fatalf("dial: %v", err)
		}
		return resp.StatusCode
	}

	if code := dial(testHubPSK); code != http.StatusSwitchingProtocols {
		t.Fatalf("before rotate: status = %d, want 101", code)
	}
	if rec := do(t, s, http.MethodPost, "/api/rotate-psk", `{"confirm":"ROTATE"}`, "Bearer "+testVigilToken); rec.Code != http.StatusOK {
		t.Fatalf("rotate: status = %d", rec.Code)
	}
	if code := dial(s.getPSK()); code != http.StatusSwitchingProtocols {
		t.Errorf("new PSK: status = %d, want 101", code)
	}
	if code := dial(testHubPSK); code != http.StatusUnauthorized {
		t.Errorf("old PSK: status = %d, want 401", code)
	}
}

// A telemetry websocket opened with the old PSK must not outlive a rotation:
// rotating is how the owner cuts off a leaked key.
func TestTelemetryWebsocket_ClosedOnRotation(t *testing.T) {
	s, _ := newTestHub(t, testVigilToken)
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/api/agents/node1/telemetry"

	h := http.Header{}
	h.Set("Authorization", "Bearer "+testHubPSK)
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, h)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()

	if rec := do(t, s, http.MethodPost, "/api/rotate-psk", `{"confirm":"ROTATE"}`, "Bearer "+testVigilToken); rec.Code != http.StatusOK {
		t.Fatalf("rotate: status = %d", rec.Code)
	}
	conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, _, err := conn.ReadMessage(); err == nil {
		t.Fatal("old-PSK websocket still open after rotation")
	} else if ne, ok := err.(net.Error); ok && ne.Timeout() {
		t.Fatal("old-PSK websocket still open after rotation (read timed out)")
	}
}

// A handshake that passed the PSK check just before a rotation must be closed
// by the re-check, and must leave no entry behind. The PSK getter returns the
// old key on its first call (the handshake check) and the new one after.
func TestTelemetryWebsocket_RotationMidHandshake(t *testing.T) {
	s, _ := newTestHub(t, testVigilToken)
	var calls int
	var mu sync.Mutex
	s.aggregator.psk = func() string {
		mu.Lock()
		defer mu.Unlock()
		calls++
		if calls == 1 {
			return testHubPSK
		}
		return "rotated-psk-0123456789abcdef0123456789"
	}
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()
	h := http.Header{}
	h.Set("Authorization", "Bearer "+testHubPSK)
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http")+"/api/agents/node1/telemetry", h)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, _, err := conn.ReadMessage(); err == nil {
		t.Fatal("stale handshake left open")
	} else if ne, ok := err.(net.Error); ok && ne.Timeout() {
		t.Fatal("stale handshake left open (read timed out)")
	}
	s.aggregator.mu.Lock()
	n := len(s.aggregator.conns)
	s.aggregator.mu.Unlock()
	if n != 0 {
		t.Fatalf("a.conns has %d entries after a stale handshake, want 0", n)
	}
}
