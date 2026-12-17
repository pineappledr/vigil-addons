package agent

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pineappledr/vigil-addons/snapraid/internal/config"
	agentdb "github.com/pineappledr/vigil-addons/snapraid/internal/db"
)

func configServer(t *testing.T) *Server {
	t.Helper()
	d, err := agentdb.Open(filepath.Join(t.TempDir(), "agent.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	return &Server{cfg: &config.AgentConfig{}, db: d, logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
}

func postConfig(s *Server, body string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	s.handleConfig(rec, httptest.NewRequest(http.MethodPost, "/api/config", strings.NewReader(body)))
	return rec
}

// Every key must take effect in memory without a restart, not only the crons.
func TestHandleConfigAppliesAllKeysLive(t *testing.T) {
	s := configServer(t)
	rec := postConfig(s, `{"values":{"scrub_cron":"0 7 * * 0","scrub_plan":"2","older_than_days":"14"}}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("code %d: %s", rec.Code, rec.Body)
	}
	if s.cfg.Scheduler.ScrubCron != "0 7 * * 0" || s.cfg.Scrub.Plan != "2" || s.cfg.Scrub.OlderThanDays != 14 {
		t.Fatalf("cfg not updated live: %+v %+v", s.cfg.Scheduler, s.cfg.Scrub)
	}
}

// An invalid cron is rejected up front: 400, nothing persisted, cfg untouched.
func TestHandleConfigRejectsInvalidCron(t *testing.T) {
	s := configServer(t)
	rec := postConfig(s, `{"values":{"scrub_plan":"2","scrub_cron":"not a cron"}}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("code %d, want 400", rec.Code)
	}
	got, _ := agentdb.GetAllCacheValues(s.db)
	if len(got) != 0 || s.cfg.Scrub.Plan != "" {
		t.Fatalf("invalid request left state behind: cache=%v cfg=%+v", got, s.cfg.Scrub)
	}
}

// A bad cron already in the cache must not crash the agent at startup.
func TestHydrateSkipsInvalidCachedCron(t *testing.T) {
	s := configServer(t)
	_ = agentdb.SetCacheValues(s.db, map[string]string{"scrub_cron": "garbage", "scrub_plan": "3"})
	cfg := &config.AgentConfig{}
	cfg.Scheduler.ScrubCron = "0 6 * * 0"
	if err := HydrateConfigFromCache(s.db, cfg, s.logger); err != nil {
		t.Fatal(err)
	}
	if cfg.Scheduler.ScrubCron != "0 6 * * 0" || cfg.Scrub.Plan != "3" {
		t.Fatalf("hydration wrong: %+v %+v", cfg.Scheduler, cfg.Scrub)
	}
}
