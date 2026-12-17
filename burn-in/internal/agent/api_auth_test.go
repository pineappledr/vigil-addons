package agent

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const testPSK = "hub-psk-abcdef0123456789abcdef0123"

type stubDispatcher struct{ started int }

func (d *stubDispatcher) StartJob(JobCommand) (string, error) {
	d.started++
	return "job-1", nil
}

// newTestAgent returns an agent API with a stub dispatcher and one active
// job ("job-1") whose cancel func counts calls.
func newTestAgent(t *testing.T, psk string) (*AgentAPI, *stubDispatcher, *int) {
	t.Helper()
	api, err := NewAgentAPI("", psk, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	d := &stubDispatcher{}
	api.SetJobDispatcher(d)
	cancelled := 0
	api.RegisterJob("job-1", func() { cancelled++ })
	return api, d, &cancelled
}

func send(api *AgentAPI, method, path, body, auth string) int {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	rec := httptest.NewRecorder()
	api.Handler().ServeHTTP(rec, req)
	return rec.Code
}

const executeBody = `{"agent_id":"node1","command":"burnin","target":"/dev/sdz"}`

// The routes that start or abort a burn-in must refuse anyone who does not
// present the hub PSK: a burn-in overwrites the target disk.
func TestWriteRoutes_RequirePSK(t *testing.T) {
	for name, auth := range map[string]string{
		"no header":  "",
		"wrong psk":  "Bearer not-the-psk",
		"not bearer": testPSK,
	} {
		t.Run(name, func(t *testing.T) {
			api, d, cancelled := newTestAgent(t, testPSK)
			if code := send(api, http.MethodPost, "/api/execute", executeBody, auth); code != http.StatusUnauthorized {
				t.Errorf("execute: status = %d, want 401", code)
			}
			if code := send(api, http.MethodDelete, "/api/jobs/job-1", "", auth); code != http.StatusUnauthorized {
				t.Errorf("abort: status = %d, want 401", code)
			}
			if d.started != 0 || *cancelled != 0 {
				t.Errorf("job started %d times, cancelled %d times", d.started, *cancelled)
			}
		})
	}
}

// An agent without a PSK has nothing to check against: closed, not open.
func TestWriteRoutes_ClosedWithoutPSK(t *testing.T) {
	api, d, cancelled := newTestAgent(t, "")
	for _, auth := range []string{"", "Bearer ", "Bearer x"} {
		send(api, http.MethodPost, "/api/execute", executeBody, auth)
		send(api, http.MethodDelete, "/api/jobs/job-1", "", auth)
	}
	if d.started != 0 || *cancelled != 0 {
		t.Errorf("job started %d times, cancelled %d times", d.started, *cancelled)
	}
}

func TestWriteRoutes_AcceptPSK(t *testing.T) {
	api, d, cancelled := newTestAgent(t, testPSK)
	if code := send(api, http.MethodPost, "/api/execute", executeBody, "Bearer "+testPSK); code != http.StatusAccepted || d.started != 1 {
		t.Errorf("execute: status = %d, started = %d", code, d.started)
	}
	if code := send(api, http.MethodDelete, "/api/jobs/job-1", "", "Bearer "+testPSK); code != http.StatusOK || *cancelled != 1 {
		t.Errorf("abort: status = %d, cancelled = %d", code, *cancelled)
	}
	// Read-only routes stay open.
	if code := send(api, http.MethodGet, "/health", "", ""); code != http.StatusOK {
		t.Errorf("health: status = %d", code)
	}
}
