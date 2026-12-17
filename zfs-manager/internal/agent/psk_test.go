package agent

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/pineappledr/vigil-addons/zfs-manager/internal/config"
)

func callZFSProtected(cfg *config.AgentConfig, auth string) (status int, ran bool) {
	s := &Server{cfg: cfg, logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	h := s.requirePSK(func(w http.ResponseWriter, r *http.Request) { ran = true })
	req := httptest.NewRequest(http.MethodPost, "/api/pools/scrub", nil)
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	rec := httptest.NewRecorder()
	h(rec, req)
	return rec.Code, ran
}

// An agent pointed at a hub but with no PSK can't register anyway, so its
// write routes must not stay open to the LAN.
func TestRequirePSK_HubWithoutPSKIsClosed(t *testing.T) {
	cfg := &config.AgentConfig{}
	cfg.Hub.URL = "http://hub.example:9500"
	for _, auth := range []string{"", "Bearer ", "Bearer x"} {
		if code, ran := callZFSProtected(cfg, auth); ran || code != http.StatusUnauthorized {
			t.Fatalf("hub set, no PSK, auth %q: ran=%v code=%d, want rejected with 401", auth, ran, code)
		}
	}
}

// Standalone (no hub, no PSK) keeps working as before.
func TestRequirePSK_StandaloneStaysOpen(t *testing.T) {
	if _, ran := callZFSProtected(&config.AgentConfig{}, ""); !ran {
		t.Fatal("a standalone agent must behave as before")
	}
}

func TestRequirePSK_WrongKeyIs401(t *testing.T) {
	cfg := &config.AgentConfig{}
	cfg.Hub.URL, cfg.Hub.PSK = "http://hub.example:9500", "s3cret-psk-value"
	if code, ran := callZFSProtected(cfg, "Bearer nope"); ran || code != http.StatusUnauthorized {
		t.Fatalf("wrong key: ran=%v code=%d, want 401", ran, code)
	}
}
