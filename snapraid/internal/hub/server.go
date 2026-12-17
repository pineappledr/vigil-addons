package hub

import (
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/pineappledr/vigil-addons/shared/addonutil"
	"github.com/pineappledr/vigil-addons/snapraid/internal/config"
)

// Server is the Hub HTTP server exposing registry, command, and telemetry endpoints.
type Server struct {
	cfg         *config.HubConfig
	registry    *Registry
	aggregator  *Aggregator
	router      *CommandRouter
	sigVerifier *addonutil.SignatureVerifier
	mux         *http.ServeMux
	logger      *slog.Logger
	pskMu       sync.RWMutex
	psk         string
	rejectLog   *addonutil.LogLimiter
}

// NewServer creates the Hub server with all dependencies.
func NewServer(cfg *config.HubConfig, registry *Registry, aggregator *Aggregator, router *CommandRouter, psk string, sigVerifier *addonutil.SignatureVerifier, logger *slog.Logger) *Server {
	s := &Server{
		cfg:         cfg,
		registry:    registry,
		aggregator:  aggregator,
		router:      router,
		sigVerifier: sigVerifier,
		mux:         http.NewServeMux(),
		logger:      logger,
		psk:         psk,
		rejectLog:   addonutil.NewLogLimiter(time.Minute),
	}
	if router != nil {
		router.SetPSKSource(s.getPSK)
	}
	s.routes()
	return s
}

// Handler returns the root HTTP handler.
func (s *Server) Handler() http.Handler {
	return s.mux
}

// resolveAgentID returns the agent_id from the query string, falling back to
// the first online agent in the registry. Returns empty string if none found.
func (s *Server) resolveAgentID(r *http.Request) string {
	if id := r.URL.Query().Get("agent_id"); id != "" {
		return id
	}
	for _, v := range s.registry.ListViews() {
		if v.Status == "online" {
			return v.ID
		}
	}
	return ""
}

// decodeJSON decodes the request body into T and writes a 400 error response
// on failure. Returns the decoded value and true on success.
func decodeJSON[T any](w http.ResponseWriter, r *http.Request, errMsg string) (T, bool) {
	var v T
	if err := json.NewDecoder(r.Body).Decode(&v); err != nil {
		addonutil.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": errMsg})
		return v, false
	}
	return v, true
}

// getPSK returns the current PSK under the read lock.
func (s *Server) getPSK() string {
	s.pskMu.RLock()
	defer s.pskMu.RUnlock()
	return s.psk
}

// pskHint returns a short, non-secret identifier for a PSK: the first and
// last four characters. Used in diagnostic logs so a mismatch can be traced
// without leaking the key.
func pskHint(psk string) string {
	if len(psk) < 8 {
		return "<empty or too short>"
	}
	return psk[:4] + "…" + psk[len(psk)-4:]
}

// requirePSK is middleware that validates the Authorization: Bearer <psk> header.
func (s *Server) requirePSK(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		if !strings.HasPrefix(auth, "Bearer ") {
			s.logger.Warn("rejected request: missing or malformed Authorization header",
				"path", r.URL.Path, "remote_addr", r.RemoteAddr)
			addonutil.WriteJSON(w, http.StatusUnauthorized, map[string]string{"error": "missing or invalid authorization header"})
			return
		}
		presented := strings.TrimPrefix(auth, "Bearer ")
		if subtle.ConstantTimeCompare([]byte(presented), []byte(s.getPSK())) != 1 {
			s.logger.Warn("rejected request: pre-shared key mismatch — the agent's hub_psk does not match this hub's PSK; re-run the deploy wizard or copy the PSK from the hub's PSK file into the agent config",
				"path", r.URL.Path,
				"remote_addr", r.RemoteAddr,
				"expected_psk", pskHint(s.getPSK()),
				"presented_psk", pskHint(presented),
				"hub_psk_path", PSKPath(s.cfg.Data.RegistryPath))
			addonutil.WriteJSON(w, http.StatusUnauthorized, map[string]string{
				"error": "invalid pre-shared key: the agent's configured hub_psk does not match this hub",
			})
			return
		}
		next(w, r)
	}
}

// requireVigilToken gates the routes Vigil server calls on behalf of a
// logged-in user (form actions and the add-on proxy) on the add-on
// registration token, which Vigil server sends as Authorization: Bearer.
// With no token configured (standalone) there is nothing to check against,
// so the routes stay closed rather than open.
func (s *Server) requireVigilToken(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		expected := s.cfg.Vigil.Token
		presented, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		switch {
		case expected == "":
			s.rejectLog.Warn(s.logger, "rejected request: no VIGIL token configured on this hub", "path", r.URL.Path, "remote_addr", r.RemoteAddr)
		case !ok || subtle.ConstantTimeCompare([]byte(presented), []byte(expected)) != 1:
			s.rejectLog.Warn(s.logger, "rejected request: missing or invalid VIGIL token", "path", r.URL.Path, "remote_addr", r.RemoteAddr)
		default:
			next(w, r)
			return
		}
		addonutil.WriteJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
	}
}

func (s *Server) routes() {
	// Routes that change state or return a secret take the Vigil token;
	// agent-facing routes take the PSK; read-only GETs stay open.
	vigil := s.requireVigilToken
	s.mux.HandleFunc("GET /health", s.handleHealth)
	s.mux.HandleFunc("GET /api/deploy-info", vigil(s.handleDeployInfo))
	s.mux.HandleFunc("POST /api/agents/register", s.requirePSK(s.handleAgentRegister))
	s.mux.HandleFunc("GET /api/agents", s.handleAgentList)
	s.mux.HandleFunc("POST /api/command", vigil(s.handleCommand))
	s.mux.HandleFunc("POST /api/telemetry/ingest", s.requirePSK(s.handleTelemetryIngest))
	s.mux.HandleFunc("POST /api/config/{agentID}", vigil(s.handleConfigForward))
	s.mux.HandleFunc("POST /api/config", vigil(s.handleConfigFromBody))
	s.mux.HandleFunc("GET /api/config", s.handleGetConfig)
	s.mux.HandleFunc("DELETE /api/agents/{id}", vigil(s.handleAgentDelete))
	s.mux.HandleFunc("GET /api/jobs/history", s.handleProxyToAgent)
	s.mux.HandleFunc("GET /api/jobs/{id}", s.handleProxyToAgent)
	s.mux.HandleFunc("GET /api/logs/history", s.handleProxyToAgent)
	s.mux.HandleFunc("GET /api/disk_status", s.handleTelemetryField)
	s.mux.HandleFunc("GET /api/active_job", s.handleTelemetryField)
	s.mux.HandleFunc("GET /api/disk_storage", s.handleTelemetryField)
	s.mux.HandleFunc("POST /api/logs/ingest", s.requirePSK(s.handleLogIngest))
	s.mux.HandleFunc("GET /api/jobs/active", s.handleActiveJobs)
	s.mux.HandleFunc("DELETE /api/jobs/{id}", vigil(s.handleCancelJob))
	s.mux.HandleFunc("POST /api/rotate-psk", vigil(s.handleRotatePSK))
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeRawJSON(w, []byte(`{"status":"ok"}`))
}

// handleDeployInfo returns connection details that the deploy-wizard
// prefills into the agent docker-compose template. It carries the PSK, so
// it is only served to Vigil server (the wizard fetches it via the proxy).
func (s *Server) handleDeployInfo(w http.ResponseWriter, r *http.Request) {
	addonutil.WriteJSON(w, http.StatusOK, map[string]string{
		"hub_url": fmt.Sprintf("http://%s:%d", r.Host, s.cfg.Listen.Port),
		"hub_psk": s.getPSK(),
	})
}

func (s *Server) handleRotatePSK(w http.ResponseWriter, r *http.Request) {
	type rotateRequest struct {
		Data    struct{ Confirm string `json:"confirm"` } `json:"data"`
		Confirm string                                    `json:"confirm"`
	}
	req, ok := decodeJSON[rotateRequest](w, r, "invalid request")
	if !ok {
		return
	}

	confirm := req.Data.Confirm
	if confirm == "" {
		confirm = req.Confirm
	}
	if confirm != "ROTATE" {
		addonutil.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "type ROTATE to confirm"})
		return
	}

	newPSK, err := generateRandom()
	if err != nil {
		s.logger.Error("failed to generate new PSK", "error", err)
		addonutil.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": "PSK generation failed"})
		return
	}

	if err := PersistPSK(s.cfg.Data.RegistryPath, newPSK); err != nil {
		s.logger.Error("failed to persist new PSK", "error", err)
		addonutil.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to save PSK"})
		return
	}

	s.pskMu.Lock()
	s.psk = newPSK
	s.pskMu.Unlock()

	s.logger.Info("hub PSK rotated successfully")
	addonutil.WriteJSON(w, http.StatusOK, map[string]string{
		"status":  "rotated",
		"hub_psk": newPSK,
	})
}

// AgentRegisterRequest is the payload from Agent self-registration.
type AgentRegisterRequest struct {
	ID       string `json:"id"`
	Hostname string `json:"hostname"`
	Address  string `json:"address"`
	Version  string `json:"version"`
}

func (s *Server) handleAgentRegister(w http.ResponseWriter, r *http.Request) {
	req, ok := decodeJSON[AgentRegisterRequest](w, r, "invalid request")
	if !ok {
		return
	}

	entry := AgentEntry{
		ID:       req.ID,
		Hostname: req.Hostname,
		Address:  req.Address,
		Version:  req.Version,
	}

	if err := s.registry.Register(entry); err != nil {
		s.logger.Error("failed to register agent", "agent_id", req.ID, "error", err)
		addonutil.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": "registration failed"})
		return
	}

	s.logger.Info("agent registered", "agent_id", req.ID, "hostname", req.Hostname, "address", req.Address)
	addonutil.WriteJSON(w, http.StatusOK, map[string]string{"status": "registered"})
}

func (s *Server) handleAgentList(w http.ResponseWriter, r *http.Request) {
	addonutil.WriteJSON(w, http.StatusOK, s.registry.ListViews())
}

func (s *Server) handleAgentDelete(w http.ResponseWriter, r *http.Request) {
	agentID := r.PathValue("id")
	if agentID == "" {
		addonutil.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "missing agent id"})
		return
	}

	if !s.registry.Delete(agentID) {
		addonutil.WriteJSON(w, http.StatusNotFound, map[string]string{"error": "agent not found"})
		return
	}

	s.logger.Info("agent deleted", "agent_id", agentID)
	addonutil.WriteJSON(w, http.StatusOK, map[string]string{"status": "deleted", "agent_id": agentID})
}

func (s *Server) handleCommand(w http.ResponseWriter, r *http.Request) {
	// Read the raw body so we can verify the signature before parsing.
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		addonutil.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "failed to read request body"})
		return
	}

	// Verify Ed25519 signature if a server public key is configured.
	if s.sigVerifier.Enabled() {
		if err := s.sigVerifier.VerifyJSON(body); err != nil {
			s.logger.Warn("command signature verification failed", "error", err)
			addonutil.WriteJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid signature"})
			return
		}
		s.logger.Info("command signature verified")
	}

	// Accept both {"action":"status"} and {"command":"status"} since the
	// Vigil action proxy forwards form data as-is (which uses "command").
	type commandRequest struct {
		AgentID string          `json:"agent_id"`
		Action  string          `json:"action"`
		Command string          `json:"command"`
		Params  json.RawMessage `json:"params"`
	}
	var raw commandRequest
	if err := json.Unmarshal(body, &raw); err != nil {
		addonutil.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid command"})
		return
	}

	cmd := CommandMessage{
		AgentID: raw.AgentID,
		Action:  raw.Action,
		Params:  raw.Params,
	}
	if cmd.Action == "" {
		cmd.Action = raw.Command
	}

	resp, err := s.router.RouteCommand(cmd)
	if err != nil {
		s.logger.Error("command routing failed", "agent_id", cmd.AgentID, "error", err)

		// Emit a job_failed notification upstream.
		s.aggregator.emitCommandFailure(cmd.AgentID, cmd.Action, err)

		addonutil.WriteJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}

	writeRawJSON(w, resp)
}

// TelemetryIngestRequest carries a raw telemetry frame from an Agent.
type TelemetryIngestRequest struct {
	AgentID string          `json:"agent_id"`
	Payload json.RawMessage `json:"payload"`
}

func (s *Server) handleTelemetryIngest(w http.ResponseWriter, r *http.Request) {
	req, ok := decodeJSON[TelemetryIngestRequest](w, r, "invalid telemetry")
	if !ok {
		return
	}

	s.aggregator.IngestAgentFrame(req.AgentID, req.Payload)
	addonutil.WriteJSON(w, http.StatusOK, map[string]string{"status": "accepted"})
}

// handleConfigFromBody handles POST /api/config where agent_id is in the JSON body.
// This is the path used by the Vigil action proxy (which sends to /api/{action}).
// The proxy sends flat form data: {"agent_id":"x", "key1":"val1", ...}
// The agent expects: {"values": {"key1":"val1", ...}}
func (s *Server) handleConfigFromBody(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		addonutil.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "failed to read body"})
		return
	}

	var flat map[string]interface{}
	if err := json.Unmarshal(body, &flat); err != nil {
		addonutil.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON"})
		return
	}

	agentID, _ := flat["agent_id"].(string)
	if agentID == "" {
		addonutil.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "missing agent_id in body"})
		return
	}

	// Restructure: extract config values (everything except agent_id)
	values := make(map[string]string, len(flat)-1)
	for k, v := range flat {
		if k == "agent_id" {
			continue
		}
		values[k] = fmt.Sprintf("%v", v)
	}

	payload, _ := json.Marshal(map[string]interface{}{
		"values": values,
	})

	s.logger.Info("forwarding config update", "agent_id", agentID, "keys", len(values))

	if err := s.router.RouteConfigUpdate(agentID, payload); err != nil {
		s.logger.Error("config forward failed", "agent_id", agentID, "error", err)
		addonutil.WriteJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}

	addonutil.WriteJSON(w, http.StatusOK, map[string]string{"status": "forwarded"})
}

func (s *Server) handleConfigForward(w http.ResponseWriter, r *http.Request) {
	agentID := r.PathValue("agentID")
	if agentID == "" {
		addonutil.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "missing agent_id"})
		return
	}

	body, err := io.ReadAll(r.Body)
	if err != nil {
		addonutil.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "failed to read body"})
		return
	}

	if err := s.router.RouteConfigUpdate(agentID, body); err != nil {
		s.logger.Error("config forward failed", "agent_id", agentID, "error", err)
		addonutil.WriteJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}

	addonutil.WriteJSON(w, http.StatusOK, map[string]string{"status": "forwarded"})
}


// handleGetConfig proxies GET /api/config?agent_id=xxx to the target agent.
// If no agent_id is given, it returns config from the first online agent.
func (s *Server) handleGetConfig(w http.ResponseWriter, r *http.Request) {
	agentID := s.resolveAgentID(r)
	if agentID == "" {
		addonutil.WriteJSON(w, http.StatusNotFound, map[string]string{"error": "no online agents"})
		return
	}

	body, err := s.router.FetchAgentConfig(agentID)
	if err != nil {
		s.logger.Error("failed to fetch agent config", "agent_id", agentID, "error", err)
		addonutil.WriteJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}

	writeRawJSON(w, body)
}


// handleProxyToAgent forwards a GET request to the first online agent,
// preserving the request path and query string. Used for /api/jobs/history
// and /api/logs/history.
func (s *Server) handleProxyToAgent(w http.ResponseWriter, r *http.Request) {
	agentID := s.resolveAgentID(r)
	if agentID == "" {
		addonutil.WriteJSON(w, http.StatusNotFound, map[string]string{"error": "no online agents"})
		return
	}

	// Build the path + query to forward.
	pathAndQuery := r.URL.Path
	if r.URL.RawQuery != "" {
		pathAndQuery += "?" + r.URL.RawQuery
	}

	body, statusCode, err := s.router.ProxyGet(agentID, pathAndQuery)
	if err != nil {
		s.logger.Error("proxy to agent failed", "agent_id", agentID, "error", err)
		addonutil.WriteJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(statusCode)
	w.Write(body)
}

// telemetryFieldInfo maps a URL path to its cache key and agent fallback path.
type telemetryFieldInfo struct {
	telemetryKey string
	agentPath    string
}

var telemetryFieldMap = map[string]telemetryFieldInfo{
	"/api/disk_status":  {telemetryKey: "array_status", agentPath: "/api/array_status"},
	"/api/active_job":   {telemetryKey: "active_job", agentPath: "/api/active_job"},
	"/api/disk_storage": {telemetryKey: "disk_storage", agentPath: "/api/disk_storage"},
}

// handleTelemetryField serves cached telemetry data from the aggregator.
// When no cached data exists, falls back to fetching directly from the agent.
func (s *Server) handleTelemetryField(w http.ResponseWriter, r *http.Request) {
	info, ok := telemetryFieldMap[r.URL.Path]
	if !ok {
		addonutil.WriteJSON(w, http.StatusNotFound, map[string]string{"error": "unknown telemetry field"})
		return
	}

	agentID := r.URL.Query().Get("agent_id")

	// Try cached telemetry first.
	if data := s.serveCachedTelemetry(w, agentID, info); data {
		return
	}

	// Fall back to fetching directly from agent.
	if agentID == "" {
		agentID = s.resolveAgentID(r)
	}
	if agentID != "" && s.proxyTelemetryFromAgent(w, agentID, info) {
		return
	}

	// Final fallback: empty response.
	writeRawJSON(w, telemetryEmptyResponse(info.telemetryKey))
}

// serveCachedTelemetry attempts to serve from the aggregator cache.
// Returns true if a response was written.
func (s *Server) serveCachedTelemetry(w http.ResponseWriter, agentID string, info telemetryFieldInfo) bool {
	data := s.aggregator.LatestTelemetryField(agentID, info.telemetryKey)
	if data == nil || string(data) == "null" {
		return false
	}

	// For array_status, extract the nested disk_status/disks array.
	if info.telemetryKey == "array_status" {
		if arr := extractDiskStatusArray(data); arr != nil {
			writeRawJSON(w, arr)
			return true
		}
		return false // fall through to agent proxy
	}

	writeRawJSON(w, data)
	return true
}

// extractDiskStatusArray pulls the "disk_status" or "disks" array from
// a nested array_status JSON object. Returns nil if not extractable.
func extractDiskStatusArray(data json.RawMessage) json.RawMessage {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(data, &obj); err != nil {
		return nil
	}
	for _, key := range []string{"disk_status", "disks"} {
		if arr, exists := obj[key]; exists {
			return arr
		}
	}
	return nil
}

// proxyTelemetryFromAgent fetches the field directly from the agent.
// Returns true if a response was written.
func (s *Server) proxyTelemetryFromAgent(w http.ResponseWriter, agentID string, info telemetryFieldInfo) bool {
	s.logger.Debug("telemetry cache miss, proxying to agent", "agent_id", agentID, "path", info.agentPath)
	body, statusCode, err := s.router.ProxyGet(agentID, info.agentPath)
	if err != nil || statusCode >= 400 {
		s.logger.Warn("agent fallback failed", "agent_id", agentID, "path", info.agentPath, "status", statusCode, "error", err)
		return false
	}
	writeRawJSON(w, body)
	return true
}

// telemetryEmptyResponse returns the appropriate empty value for a telemetry field.
func telemetryEmptyResponse(key string) []byte {
	if key == "active_job" {
		return []byte("null")
	}
	return []byte("[]")
}

// writeRawJSON writes pre-encoded JSON bytes to the response.
func writeRawJSON(w http.ResponseWriter, data []byte) {
	w.Header().Set("Content-Type", "application/json")
	w.Write(data)
}

// LogIngestRequest is the payload from an Agent forwarding a real-time log line.
type LogIngestRequest struct {
	AgentID string `json:"agent_id"`
	Log     struct {
		Timestamp string `json:"timestamp"`
		Level     string `json:"level"`
		Source    string `json:"source"`
		Message   string `json:"message"`
	} `json:"log"`
}

// handleLogIngest receives a real-time log line from an Agent and forwards it
// upstream as a typed "log" frame so the Vigil Server pushes it to the
// frontend via SSE (event: log).
func (s *Server) handleLogIngest(w http.ResponseWriter, r *http.Request) {
	req, ok := decodeJSON[LogIngestRequest](w, r, "invalid log")
	if !ok {
		return
	}

	// Forward via the aggregator's TelemetryClient as a typed "log" frame.
	// This ensures it arrives as SSE event type "log" on the frontend.
	logPayload := map[string]string{
		"level":   req.Log.Level,
		"message": req.Log.Message,
		"source":  req.Log.Source,
	}
	if req.Log.Timestamp != "" {
		logPayload["timestamp"] = req.Log.Timestamp
	}
	s.aggregator.EmitLogLine(logPayload)

	addonutil.WriteJSON(w, http.StatusOK, map[string]string{"status": "accepted"})
}

// handleActiveJobs returns the current active job (if any) as a JSON array
// formatted as ProgressPayload objects for the progress component.
func (s *Server) handleActiveJobs(w http.ResponseWriter, r *http.Request) {
	agentID := r.URL.Query().Get("agent_id")
	data := s.aggregator.LatestTelemetryField(agentID, "active_job")
	if data == nil || string(data) == "null" {
		addonutil.WriteJSON(w, http.StatusOK, []any{})
		return
	}

	// Parse the ActiveJob telemetry and transform it to the ProgressPayload
	// format expected by the frontend progress component.
	var activeJob struct {
		Type            string `json:"type"`
		StartedAt       string `json:"started_at"`
		ProgressPercent int    `json:"progress_percent"`
		CurrentPhase    string `json:"current_phase"`
	}
	if err := json.Unmarshal(data, &activeJob); err != nil {
		addonutil.WriteJSON(w, http.StatusOK, []any{})
		return
	}

	// Compute elapsed seconds from started_at.
	var elapsedSec int64
	if t, err := time.Parse(time.RFC3339Nano, activeJob.StartedAt); err == nil {
		elapsedSec = int64(time.Since(t).Seconds())
	}

	// Non-streaming commands (status, diff, touch, smart) don't produce
	// real-time progress — flag them so the frontend shows an indeterminate bar.
	indeterminate := false
	switch activeJob.Type {
	case "status", "diff", "touch", "smart":
		indeterminate = true
	}

	progressPayload := map[string]any{
		"job_id":        activeJob.Type + "_" + activeJob.StartedAt,
		"command":       activeJob.Type,
		"phase":         activeJob.CurrentPhase,
		"percent":       activeJob.ProgressPercent,
		"elapsed_sec":   elapsedSec,
		"indeterminate": indeterminate,
	}

	addonutil.WriteJSON(w, http.StatusOK, []any{progressPayload})
}

// handleCancelJob aborts the active job on the agent. The job ID path param
// is accepted for API compatibility with the progress component's cancel
// button, but SnapRaid only has one active job at a time so it simply sends
// an abort command to the appropriate agent.
func (s *Server) handleCancelJob(w http.ResponseWriter, r *http.Request) {
	agentID := s.resolveAgentID(r)
	if agentID == "" {
		addonutil.WriteJSON(w, http.StatusNotFound, map[string]string{"error": "no online agent found"})
		return
	}

	_, err := s.router.RouteCommand(CommandMessage{
		AgentID: agentID,
		Action:  "abort",
	})
	if err != nil {
		s.logger.Error("cancel job failed", "agent_id", agentID, "error", err)
		addonutil.WriteJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}

	addonutil.WriteJSON(w, http.StatusOK, map[string]string{"status": "cancelled"})
}

