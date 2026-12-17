package manager

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pineappledr/vigil-addons/zfs-manager/internal/config"
)

const (
	testVigilToken = "vigil-registration-token-0123456789"
	testHubPSK     = "hub-psk-abcdef0123456789abcdef0123"
)

func newTestManager(t *testing.T, vigilToken string) *Server {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	cfg := config.DefaultManagerConfig()
	cfg.Data.RegistryPath = filepath.Join(t.TempDir(), "agents.json")
	cfg.Vigil.Token = vigilToken
	reg, err := NewRegistry(cfg.Data.RegistryPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := reg.Register(AgentEntry{ID: "brain", Hostname: "brain"}); err != nil {
		t.Fatal(err)
	}
	return NewServer(&cfg, reg, NewAggregator(reg, make(chan []byte, 16), logger), testHubPSK, logger)
}

func call(s *Server, method, path, body, auth string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	return rec
}

// deploy-info returns the agent PSK, so only Vigil server (the wizard's
// prefill goes through its proxy with the registration token) may read it.
func TestDeployInfo_RequiresAddonToken(t *testing.T) {
	s := newTestManager(t, testVigilToken)
	for name, auth := range map[string]string{
		"no header":   "",
		"wrong token": "Bearer not-the-token",
		"agent psk":   "Bearer " + testHubPSK,
		"not bearer":  testVigilToken,
	} {
		t.Run(name, func(t *testing.T) {
			rec := call(s, http.MethodGet, "/api/deploy-info", "", auth)
			if rec.Code != http.StatusUnauthorized {
				t.Errorf("status = %d, want 401", rec.Code)
			}
			if strings.Contains(rec.Body.String(), testHubPSK) {
				t.Error("response leaks the hub PSK")
			}
		})
	}

	rec := call(s, http.MethodGet, "/api/deploy-info", "", "Bearer "+testVigilToken)
	var got map[string]string
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &got) != nil || got["hub_psk"] != testHubPSK {
		t.Fatalf("with token: status = %d body = %s", rec.Code, rec.Body.String())
	}
}

// A manager with no Vigil token configured must not fall open: the routes
// gated on the add-on token stay closed.
func TestAddonTokenRoutes_ClosedWhenNoTokenConfigured(t *testing.T) {
	routes := []struct{ method, path, body string }{
		{http.MethodGet, "/api/deploy-info", ""},
		{http.MethodGet, "/api/agents", ""},
		{http.MethodPost, "/api/rotate-psk", `{"confirm":"ROTATE"}`},
		{http.MethodDelete, "/api/agents/brain", ""},
	}
	for _, rt := range routes {
		t.Run(rt.method+" "+rt.path, func(t *testing.T) {
			s := newTestManager(t, "")
			for _, auth := range []string{"", "Bearer ", "Bearer x"} {
				if rec := call(s, rt.method, rt.path, rt.body, auth); rec.Code != http.StatusUnauthorized {
					t.Errorf("auth %q: status = %d, want 401", auth, rec.Code)
				}
			}
			if s.getPSK() != testHubPSK {
				t.Error("PSK changed")
			}
			if s.registry.Get("brain") == nil {
				t.Error("agent was deleted")
			}
		})
	}
}

// A wrong agent PSK answers 401, like a wrong Vigil token and like the other hubs.
func TestAgentRegister_WrongPSKIs401(t *testing.T) {
	s := newTestManager(t, testVigilToken)
	body := `{"agent_id":"node2","hostname":"node2","advertise_addr":"127.0.0.1:1"}`
	if rec := call(s, http.MethodPost, "/api/agents/register", body, "Bearer wrong-psk"); rec.Code != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401", rec.Code)
	}
}
