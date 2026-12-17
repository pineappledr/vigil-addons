package hub

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/pineappledr/vigil-addons/snapraid/internal/config"
)

const (
	testVigilToken = "vigil-registration-token-0123456789"
	testHubPSK     = "hub-psk-abcdef0123456789abcdef0123"
)

// fakeAgent records every request the hub forwards to it.
type fakeAgent struct {
	mu   sync.Mutex
	reqs []recordedReq
	srv  *httptest.Server
}

type recordedReq struct {
	method, path, auth, body string
}

func newFakeAgent(t *testing.T) *fakeAgent {
	t.Helper()
	fa := &fakeAgent{}
	fa.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		fa.mu.Lock()
		fa.reqs = append(fa.reqs, recordedReq{r.Method, r.URL.Path, r.Header.Get("Authorization"), string(b)})
		fa.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"status":"ok"}`)
	}))
	t.Cleanup(fa.srv.Close)
	return fa
}

func (fa *fakeAgent) requests() []recordedReq {
	fa.mu.Lock()
	defer fa.mu.Unlock()
	return append([]recordedReq(nil), fa.reqs...)
}

// newTestHub builds a hub with one registered agent ("Jarvis") and the given
// Vigil registration token ("" = standalone, no token configured).
func newTestHub(t *testing.T, vigilToken string) (*Server, *fakeAgent) {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	cfg := config.DefaultHubConfig()
	cfg.Data.RegistryPath = filepath.Join(t.TempDir(), "agents.json")
	cfg.Vigil.Token = vigilToken

	reg, err := NewRegistry(cfg.Data.RegistryPath)
	if err != nil {
		t.Fatal(err)
	}
	fa := newFakeAgent(t)
	if err := reg.Register(AgentEntry{ID: "Jarvis", Hostname: "jarvis", Address: fa.srv.URL}); err != nil {
		t.Fatal(err)
	}
	agg := NewAggregator(reg, make(chan []byte, 16), logger)
	router := NewCommandRouter(reg, logger)
	return NewServer(&cfg, reg, agg, router, testHubPSK, nil, logger), fa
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
	{"command", http.MethodPost, "/api/command", `{"agent_id":"Jarvis","command":"sync"}`},
	{"config", http.MethodPost, "/api/config", `{"agent_id":"Jarvis","hooks_pre_sync":"id"}`},
	{"config-agent", http.MethodPost, "/api/config/Jarvis", `{"values":{"hooks_pre_sync":"id"}}`},
	{"rotate-psk", http.MethodPost, "/api/rotate-psk", `{"confirm":"ROTATE"}`},
	{"delete-agent", http.MethodDelete, "/api/agents/Jarvis", ""},
	{"cancel-job", http.MethodDelete, "/api/jobs/sync_1", ""},
}

// Every state-changing or secret-returning route must reject a caller that
// does not present the Vigil registration token: no header, a wrong token,
// or the agent PSK (an agent credential, not a UI one). Nothing may reach the
// agent, the PSK must not change, and the response must not carry the PSK.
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
					t.Errorf("request reached the agent: %+v", got)
				}
				if s.getPSK() != testHubPSK {
					t.Error("PSK changed")
				}
				if s.registry.Get("Jarvis") == nil {
					t.Error("agent was deleted")
				}
			})
		}
	}
}

// A hub without a Vigil token (standalone) has no UI credential to check
// against, so the guarded routes stay closed instead of falling open.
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
				t.Errorf("request reached the agent: %+v", got)
			}
		})
	}
}

// The real UI path: vigil-server's ExecuteAddonAction marshals the form data
// flat and POSTs it to /api/{action} with Authorization: Bearer <registration
// token>; its ProxyAddonRequest does the same for proxied GET/DELETE calls.
// Those calls must keep working and reach the agent with the hub PSK.
func TestVigilServerCalls_WithToken(t *testing.T) {
	bearer := "Bearer " + testVigilToken

	t.Run("config action", func(t *testing.T) {
		s, fa := newTestHub(t, testVigilToken)
		data, _ := json.Marshal(map[string]interface{}{"agent_id": "Jarvis", "maintenance_cron": "0 3 * * *"})
		rec := do(t, s, http.MethodPost, "/api/config", string(data), bearer)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (body %s)", rec.Code, rec.Body.String())
		}
		got := fa.requests()
		if len(got) != 1 || got[0].path != "/api/config" || got[0].auth != "Bearer "+testHubPSK {
			t.Fatalf("agent requests = %+v", got)
		}
		if got[0].body != `{"values":{"maintenance_cron":"0 3 * * *"}}` {
			t.Errorf("agent body = %s", got[0].body)
		}
	})

	t.Run("command action", func(t *testing.T) {
		s, fa := newTestHub(t, testVigilToken)
		rec := do(t, s, http.MethodPost, "/api/command", `{"agent_id":"Jarvis","command":"status"}`, bearer)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (body %s)", rec.Code, rec.Body.String())
		}
		got := fa.requests()
		if len(got) != 1 || got[0].path != "/api/execute" || got[0].body != `{"command":"status"}` {
			t.Fatalf("agent requests = %+v", got)
		}
	})

	t.Run("config per agent", func(t *testing.T) {
		s, fa := newTestHub(t, testVigilToken)
		rec := do(t, s, http.MethodPost, "/api/config/Jarvis", `{"values":{"scrub_plan":"2"}}`, bearer)
		if rec.Code != http.StatusOK || len(fa.requests()) != 1 {
			t.Fatalf("status = %d, agent requests = %+v", rec.Code, fa.requests())
		}
	})

	t.Run("cancel job via proxy", func(t *testing.T) {
		s, fa := newTestHub(t, testVigilToken)
		rec := do(t, s, http.MethodDelete, "/api/jobs/sync_1?agent_id=Jarvis", "", bearer)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d (body %s)", rec.Code, rec.Body.String())
		}
		if got := fa.requests(); len(got) != 1 || got[0].path != "/api/abort" {
			t.Fatalf("agent requests = %+v", got)
		}
	})

	t.Run("delete agent via proxy", func(t *testing.T) {
		s, _ := newTestHub(t, testVigilToken)
		if rec := do(t, s, http.MethodDelete, "/api/agents/Jarvis", "", bearer); rec.Code != http.StatusOK {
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
			t.Errorf("PSK not rotated: response %v, current %q", got, s.getPSK())
		}
	})
}

// Agent-facing routes keep using the PSK, and the Vigil token does not open them.
func TestAgentRoutes_StillUsePSK(t *testing.T) {
	s, _ := newTestHub(t, testVigilToken)
	body := `{"id":"Node2","hostname":"node2","address":"http://127.0.0.1:1"}`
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

// Read-only, non-secret GETs used by the UI and by operators stay open.
func TestReadOnlyRoutes_StayOpen(t *testing.T) {
	s, _ := newTestHub(t, testVigilToken)
	for _, path := range []string{"/health", "/api/agents", "/api/config?agent_id=Jarvis", "/api/active_job?agent_id=Jarvis"} {
		if rec := do(t, s, http.MethodGet, path, "", ""); rec.Code != http.StatusOK {
			t.Errorf("GET %s: status = %d, want 200", path, rec.Code)
		}
	}
}
