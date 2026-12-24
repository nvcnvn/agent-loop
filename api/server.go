// Package api exposes the agent-loop runtime over HTTP REST + SSE. The
// embedded OpenAPI document openapi.json, served at /v1/openapi.json,
// describes every route and marks each stable or internal.
package api

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/nvcnvn/agent-loop/core"
	"github.com/nvcnvn/agent-loop/observe"
	"github.com/nvcnvn/agent-loop/policy"
	"github.com/nvcnvn/agent-loop/runtime"
	"github.com/nvcnvn/agent-loop/store"
)

//go:embed web/*
var webFS embed.FS

// Server wires the runtime into an http.Handler.
type Server struct {
	Orch  *runtime.Orchestrator
	Store store.Store
	// Auth resolves who a request acts as; nil means the default tenant and principal.
	Auth Authenticator
	// Debug serves the debug console and /v1/debug/*, which expose agent instructions.
	Debug bool
	// MaxBodyBytes caps request bodies (zero means no cap); larger ones get 413.
	MaxBodyBytes int64
	// Log receives request and error logs; NewServer sets slog.Default().
	Log *slog.Logger
	// Metrics, when set, is served at /metrics and records HTTP requests; NewServer uses Orch.Metrics.
	Metrics *observe.Metrics
	// Visibility is which event and message visibilities each role reads; NewServer sets policy.DefaultVisibility.
	Visibility policy.Visibility
	// Memory ingests documents and artifacts into long-term memory; nil answers those routes 501.
	Memory Ingester

	streamsClosed chan struct{}
	closeStreams  sync.Once
}

func NewServer(orch *runtime.Orchestrator, s store.Store) *Server {
	return &Server{
		Orch: orch, Store: s, Auth: HeaderIdentity, MaxBodyBytes: 1 << 20, Log: slog.Default(), Metrics: orch.Metrics,
		Visibility: policy.DefaultVisibility(), streamsClosed: make(chan struct{}),
	}
}

// HTTPServer returns an http.Server for Handler with read and idle timeouts.
func (s *Server) HTTPServer(addr string) *http.Server {
	if s.streamsClosed == nil {
		s.streamsClosed = make(chan struct{})
	}
	// No WriteTimeout: SSE streams stay open for the whole run.
	hs := &http.Server{
		Addr:              addr,
		Handler:           s.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}
	// Shutdown waits for active requests, which an open SSE stream never stops being.
	hs.RegisterOnShutdown(func() { s.closeStreams.Do(func() { close(s.streamsClosed) }) })
	return hs
}

// Handler returns an http.Handler with all v1 routes wired.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	for pattern, h := range s.routes() {
		mux.HandleFunc(pattern, h)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.MaxBodyBytes > 0 {
			r.Body = http.MaxBytesReader(w, r.Body, s.MaxBodyBytes)
		}
		started := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		_, r.Pattern = mux.Handler(r)
		route := r.Pattern
		id, err := s.resolve(r)
		if err != nil {
			rec.Header().Set("WWW-Authenticate", "Bearer")
			writeErr(rec, http.StatusUnauthorized, "unauthorized", err.Error())
		} else {
			r = withIdentity(r, id)
			mux.ServeHTTP(rec, r)
		}
		if route == "" {
			route = "unmatched"
		}
		s.Metrics.Observe("agentloop_http_request_duration_seconds", time.Since(started).Seconds(),
			"route", route, "code", strconv.Itoa(rec.status))
		attrs := []any{"method", r.Method, "path", r.URL.Path, "status", rec.status, "duration", time.Since(started)}
		if err == nil {
			attrs = append(attrs, "tenant_id", id.Tenant)
		}
		s.Log.InfoContext(r.Context(), "http request", attrs...)
	})
}

// routes maps each pattern the server serves, every one described in openapi.json, to its handler.
func (s *Server) routes() map[string]http.HandlerFunc {
	routes := map[string]http.HandlerFunc{
		"GET /v1/openapi.json":                         serveOpenAPI,
		"GET /v1/agents":                               s.listTenantAgents,
		"PUT /v1/agents/{name}":                        s.putAgent,
		"DELETE /v1/agents/{name}":                     s.deleteAgent,
		"POST /v1/sessions":                            s.createSession,
		"GET /v1/sessions":                             s.listSessions,
		"GET /v1/sessions/{sid}":                       s.getSession,
		"GET /v1/sessions/{sid}/messages":              s.listMessages,
		"GET /v1/sessions/{sid}/runs":                  s.listRuns,
		"GET /v1/sessions/{sid}/participants":          s.listParticipants,
		"POST /v1/sessions/{sid}/memories":             s.ingestDocument,
		"POST /v1/artifacts/{aid}/memories":            s.ingestArtifact,
		"PUT /v1/sessions/{sid}/participants/{pid}":    s.putParticipant,
		"DELETE /v1/sessions/{sid}/participants/{pid}": s.removeParticipant,
		"POST /v1/sessions/{sid}/messages":             s.postMessage,
		"POST /v1/runs":                                s.startRun,
		"GET /v1/runs/{rid}":                           s.getRun,
		"GET /v1/runs/{rid}/events":                    s.listEvents,
		streamRoute:                                    s.streamEvents,
		"GET /v1/runs/{rid}/artifacts":                 s.listArtifacts,
		"GET /v1/artifacts/{aid}":                      s.downloadArtifact,
		"GET /v1/artifacts/{aid}/versions":             s.listArtifactVersions,
		"POST /v1/runs/{rid}/cancel":                   s.cancelRun,
		"POST /v1/runs/{rid}/resume":                   s.resumeRun,
		"POST /v1/runs/{rid}/reexecute":                s.reExecuteRun,
		"GET /v1/approvals":                            s.listApprovals,
		"POST /v1/approvals/{aid}":                     s.resolveApproval,
		"GET /readyz":                                  s.readyz,
		"GET /healthz": func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("ok"))
		},
	}
	if s.Debug {
		assets, err := fs.Sub(webFS, "web")
		if err != nil {
			panic(err)
		}
		routes["GET /ui/"] = http.StripPrefix("/ui/", http.FileServer(http.FS(assets))).ServeHTTP
		routes["GET /"] = s.debugConsole
		routes["GET /v1/debug/agents"] = s.listAgents
		routes["GET /v1/debug/tools"] = s.listTools
	}
	if s.Metrics != nil {
		routes["GET /metrics"] = s.Metrics.ServeHTTP
	}
	return routes
}

//go:embed openapi.json
var openAPI []byte

func serveOpenAPI(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(openAPI)
}

// publicRoutes need no identity; every other route, matched or not, does.
var publicRoutes = map[string]bool{
	"GET /healthz":         true,
	"GET /readyz":          true,
	"GET /metrics":         true,
	"GET /":                true,
	"GET /ui/":             true,
	"GET /v1/openapi.json": true,
}

// resolve authenticates a request whose r.Pattern is the route it will match.
func (s *Server) resolve(r *http.Request) (Identity, error) {
	if s.Auth == nil || publicRoutes[r.Pattern] {
		return identityOf(r), nil
	}
	return s.Auth(r)
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

func (r *statusRecorder) Flush() {
	if f, ok := r.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (s *Server) readyz(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if err := s.Store.Ping(ctx); err != nil {
		s.Log.ErrorContext(ctx, "readiness ping failed", "err", err)
		writeErr(w, http.StatusServiceUnavailable, "not_ready", "store unreachable")
		return
	}
	_, _ = w.Write([]byte("ok"))
}

func (s *Server) debugConsole(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	http.ServeFileFS(w, r, webFS, "web/index.html")
}

type errorResp struct {
	Code      string `json:"code"`
	Message   string `json:"message"`
	Retryable bool   `json:"retryable"`
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, errorResp{Code: code, Message: msg, Retryable: status == http.StatusServiceUnavailable})
}

func writeDecodeErr(w http.ResponseWriter, err error) {
	if tooLarge := (*http.MaxBytesError)(nil); errors.As(err, &tooLarge) {
		writeErr(w, http.StatusRequestEntityTooLarge, "validation_error", err.Error())
		return
	}
	writeErr(w, http.StatusBadRequest, "validation_error", err.Error())
}

func tenantOf(r *http.Request) core.TenantID { return identityOf(r).Tenant }

func principalOf(r *http.Request) core.PrincipalID { return identityOf(r).Principal }

func (s *Server) listAgents(w http.ResponseWriter, r *http.Request) {
	if !allowRole(w, identityOf(r).Role.Operates()) {
		return
	}
	type agentDebug struct {
		Name         string   `json:"name"`
		Role         string   `json:"role,omitempty"`
		Instructions string   `json:"instructions,omitempty"`
		Model        string   `json:"model"`
		Tools        []string `json:"tools,omitempty"`
		Children     []string `json:"children,omitempty"`
		MaxToolLoops int      `json:"max_tool_loops"`
	}
	agents := make([]agentDebug, 0, len(s.Orch.Agents))
	for _, agent := range s.Orch.Agents {
		agents = append(agents, agentDebug{
			Name:         agent.Name,
			Role:         agent.Role,
			Instructions: agent.Instructions,
			Model:        agent.Model,
			Tools:        append([]string(nil), agent.Tools...),
			Children:     append([]string(nil), agent.Children...),
			MaxToolLoops: agent.MaxToolLoops,
		})
	}
	sort.Slice(agents, func(i, j int) bool { return agents[i].Name < agents[j].Name })
	writeJSON(w, http.StatusOK, map[string]any{"agents": agents})
}

func (s *Server) listTools(w http.ResponseWriter, r *http.Request) {
	if !allowRole(w, identityOf(r).Role.Operates()) {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"tools": s.Orch.ListTools(tenantOf(r))})
}
