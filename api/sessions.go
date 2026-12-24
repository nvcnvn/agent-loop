package api

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/nvcnvn/agent-loop/core"
	"github.com/nvcnvn/agent-loop/runtime"
	"github.com/nvcnvn/agent-loop/store"
)

// maxProjectBytes caps a session's project label.
const maxProjectBytes = 200

type createSessionReq struct {
	Title   string `json:"title"`
	Project string `json:"project"`
}
type createSessionResp struct {
	SessionID core.SessionID `json:"session_id"`
}

type postMessageReq struct {
	Role    string `json:"role"`
	Content string `json:"content"`
	// RunID is the run of the session the message is for; when empty the runtime picks it.
	RunID core.RunID `json:"run_id,omitempty"`
	// Run, when set, starts a run in the session with the message as input "message".
	Run *struct {
		IdempotencyKey string            `json:"idempotency_key,omitempty"`
		Workflow       runtime.Workflow  `json:"workflow"`
		Template       string            `json:"template,omitempty"`
		Input          map[string]string `json:"input,omitempty"`
		Limits         core.Limits       `json:"limits,omitempty"`
		OnActive       runtime.OnActive  `json:"on_active,omitempty"`
	} `json:"run,omitempty"`
}

func (s *Server) createSession(w http.ResponseWriter, r *http.Request) {
	if !allowRole(w, identityOf(r).Role.CreatesSessions()) {
		return
	}
	var req createSessionReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		writeDecodeErr(w, err)
		return
	}
	req.Project = strings.TrimSpace(req.Project)
	if len(req.Project) > maxProjectBytes {
		writeErr(w, http.StatusBadRequest, "validation_error", fmt.Sprintf("project is longer than %d bytes", maxProjectBytes))
		return
	}
	id, err := s.Store.CreateSession(r.Context(), store.Session{
		TenantID:  tenantOf(r),
		CreatedBy: principalOf(r),
		Title:     req.Title,
		Project:   req.Project,
	})
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal_error", err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, createSessionResp{SessionID: id})
}

func (s *Server) getSession(w http.ResponseWriter, r *http.Request) {
	sid := core.SessionID(r.PathValue("sid"))
	if !s.allowSession(w, r, sid, needRead) {
		return
	}
	sess, err := s.Store.GetSession(r.Context(), tenantOf(r), sid)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, sess)
}

func (s *Server) listSessions(w http.ResponseWriter, r *http.Request) {
	id := identityOf(r)
	var participant core.PrincipalID
	if !id.Role.Operates() {
		participant = id.Principal
	}
	sessions, err := s.Store.ListSessions(r.Context(), id.Tenant, participant)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal_error", err.Error())
		return
	}
	if project := r.URL.Query().Get("project"); project != "" {
		sessions = slices.DeleteFunc(sessions, func(sess store.Session) bool { return sess.Project != project })
	}
	writeJSON(w, http.StatusOK, map[string]any{"sessions": sessions})
}

func (s *Server) listMessages(w http.ResponseWriter, r *http.Request) {
	sid := core.SessionID(r.PathValue("sid"))
	if !s.allowSession(w, r, sid, needRead) {
		return
	}
	messages, err := s.Store.ListMessages(r.Context(), tenantOf(r), sid)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	messages = slices.DeleteFunc(messages, func(m store.MessageProjection) bool { return !s.visible(r, m.Visibility) })
	writeJSON(w, http.StatusOK, map[string]any{"messages": messages})
}

func (s *Server) postMessage(w http.ResponseWriter, r *http.Request) {
	var req postMessageReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeDecodeErr(w, err)
		return
	}
	sid := core.SessionID(r.PathValue("sid"))
	tenant := tenantOf(r)
	if !s.allowSession(w, r, sid, needWrite) {
		return
	}
	if req.RunID != "" && (req.Run != nil || uuid.Validate(string(req.RunID)) != nil) {
		writeErr(w, http.StatusBadRequest, "validation_error", "run_id must be a run of the session, and not with run")
		return
	}
	var run *runtime.StartRunInput
	if req.Run != nil {
		if len(req.Run.Workflow.Stages) == 0 && req.Run.Template == "" {
			writeErr(w, http.StatusBadRequest, "validation_error", "run needs workflow.stages or template")
			return
		}
		run = &runtime.StartRunInput{
			IdempotencyKey: cmp.Or(req.Run.IdempotencyKey, r.Header.Get("Idempotency-Key")),
			Workflow:       req.Run.Workflow, Template: req.Run.Template, Input: req.Run.Input, Limits: req.Run.Limits, OnActive: req.Run.OnActive,
		}
	}
	posted, err := s.Orch.PostMessage(r.Context(), runtime.HumanMessage{
		Tenant: tenant, Session: sid, By: principalOf(r), Role: req.Role, Content: req.Content, To: req.RunID, Run: run,
	})
	if req.RunID != "" && errors.Is(err, core.ErrNotFound) {
		writeNotFound(w)
		return
	}
	if err != nil && posted.Event.ID == "" {
		writeRunErr(w, err)
		return
	}
	resp := map[string]any{"event": posted.Event}
	if posted.Answered != "" {
		resp["answered_run_id"], resp["answered_approval_id"] = posted.Answered, posted.Approval
	}
	if posted.Told != "" {
		resp["told_run_id"] = posted.Told
	}
	if posted.RunID != "" {
		resp["run_id"] = posted.RunID
	}
	if posted.Replayed {
		delete(resp, "event")
		resp["replayed"] = true
	}
	if err != nil {
		status, code := runErrStatus(err)
		resp["run_error"] = errorResp{Code: code, Message: err.Error(), Retryable: status == http.StatusServiceUnavailable}
	}
	writeJSON(w, http.StatusCreated, resp)
}
