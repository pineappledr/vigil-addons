package agent

import (
	"encoding/json"
	"os"
	"sync"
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

// Every field the hub UI form can send must be understood by the agent.
// agent_id is consumed by the hub; disk_aliases is not implemented anywhere yet.
func TestManifestConfigFieldsAreHandled(t *testing.T) {
	raw, err := os.ReadFile("../../cmd/hub/manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	var m struct {
		Pages []struct {
			Components []struct {
				Config struct {
					Action string `json:"action"`
					Fields []struct {
						Name string `json:"name"`
					} `json:"fields"`
				} `json:"config"`
			} `json:"components"`
		} `json:"pages"`
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	seen := 0
	for _, p := range m.Pages {
		for _, c := range p.Components {
			if c.Config.Action != "config" {
				continue
			}
			for _, f := range c.Config.Fields {
				seen++
				if f.Name == "agent_id" || f.Name == "disk_aliases" {
					continue
				}
				if !applyCacheValue(&config.AgentConfig{}, f.Name, "1") {
					t.Errorf("manifest field %q is not handled by the agent", f.Name)
				}
			}
		}
	}
	if seen == 0 {
		t.Fatal("no config fields found in manifest")
	}
}

// Concurrent POSTs and pipeline-style readers must not race on the config.
func TestHandleConfigConcurrentWithReaders(t *testing.T) {
	s := configServer(t)
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				c := s.cfg.Snapshot()
				_ = c.Scrub.Plan + c.Hooks.PreSync
				_ = len(c.Docker.PauseContainers)
			}
		}
	}()
	for i := 0; i < 50; i++ {
		rec := postConfig(s, `{"values":{"scrub_plan":"2","hooks_pre_sync":"x","docker_pause_containers":"a,b"}}`)
		if rec.Code != http.StatusOK {
			t.Fatalf("code %d", rec.Code)
		}
	}
	close(stop)
	wg.Wait()
}
