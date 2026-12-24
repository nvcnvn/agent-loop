package api

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"

	"github.com/nvcnvn/agent-loop/core"
	"github.com/nvcnvn/agent-loop/model"
	"github.com/nvcnvn/agent-loop/runtime"
)

type startRunReq struct {
	SessionID      core.SessionID         `json:"session_id"`
	IdempotencyKey string                 `json:"idempotency_key,omitempty"`
	Workflow       runtime.Workflow       `json:"workflow"`
	Template       string                 `json:"template,omitempty"`
	Input          map[string]string      `json:"input,omitempty"`
	Images         map[string]model.Image `json:"images,omitempty"`
	Limits         core.Limits            `json:"limits,omitempty"`
	OnActive       runtime.OnActive       `json:"on_active,omitempty"`
}
type startRunResp struct {
	RunID core.RunID `json:"run_id"`
}

func (s *Server) listRuns(w http.ResponseWriter, r *http.Request) {
	sid := core.SessionID(r.PathValue("sid"))
	if !s.allowSession(w, r, sid, needRead) {
		return
	}
	runs, err := s.Store.ListRuns(r.Context(), tenantOf(r), sid)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal_error", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"runs": runs})
}

// runErrStatus maps an error starting a run to its HTTP status and code.
func runErrStatus(err error) (int, string) {
	switch {
	case errors.Is(err, core.ErrOverloaded):
		return http.StatusServiceUnavailable, "overloaded"
	case errors.Is(err, core.ErrConflict):
		return http.StatusConflict, "conflict"
	}
	return http.StatusBadRequest, "validation_error"
}

func writeRunErr(w http.ResponseWriter, err error) {
	status, code := runErrStatus(err)
	if status == http.StatusServiceUnavailable {
		w.Header().Set("Retry-After", "1")
	}
	writeErr(w, status, code, err.Error())
}

func (s *Server) startRun(w http.ResponseWriter, r *http.Request) {
	var req startRunReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeDecodeErr(w, err)
		return
	}
	if req.SessionID == "" {
		writeErr(w, http.StatusBadRequest, "validation_error", "session_id required")
		return
	}
	if len(req.Workflow.Stages) == 0 && req.Template == "" {
		writeErr(w, http.StatusBadRequest, "validation_error", "workflow.stages or template required")
		return
	}
	if !s.allowSession(w, r, req.SessionID, needWrite) {
		return
	}
	idemFromHeader := r.Header.Get("Idempotency-Key")
	if req.IdempotencyKey == "" {
		req.IdempotencyKey = idemFromHeader
	}
	runID, err := s.Orch.StartRun(r.Context(), runtime.StartRunInput{
		TenantID:       tenantOf(r),
		PrincipalID:    principalOf(r),
		SessionID:      req.SessionID,
		IdempotencyKey: req.IdempotencyKey,
		Workflow:       req.Workflow,
		Template:       req.Template,
		Input:          req.Input,
		Images:         req.Images,
		Limits:         req.Limits,
		OnActive:       req.OnActive,
	})
	if err != nil {
		writeRunErr(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, startRunResp{RunID: runID})
}

func (s *Server) getRun(w http.ResponseWriter, r *http.Request) {
	run, ok := s.allowRun(w, r, core.RunID(r.PathValue("rid")), needRead)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, run)
}

func (s *Server) listEvents(w http.ResponseWriter, r *http.Request) {
	rid := core.RunID(r.PathValue("rid"))
	if _, ok := s.allowRun(w, r, rid, needRead); !ok {
		return
	}
	after, _ := strconv.ParseInt(r.URL.Query().Get("after"), 10, 64)
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	events, err := s.Store.ListRunEvents(r.Context(), tenantOf(r), rid, after, limit)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal_error", err.Error())
		return
	}
	hidden := s.Visibility.HiddenPayload(identityOf(r).Role)
	visible := events[:0]
	for _, e := range events {
		if !s.visible(r, e.Visibility) {
			continue
		}
		if !hidden {
			e.HiddenPayload = nil
		}
		visible = append(visible, e)
	}
	writeJSON(w, http.StatusOK, map[string]any{"events": visible})
}

func (s *Server) cancelRun(w http.ResponseWriter, r *http.Request) {
	rid := core.RunID(r.PathValue("rid"))
	var req struct {
		Reason string `json:"reason"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		writeDecodeErr(w, err)
		return
	}
	if len(req.Reason) > 1024 {
		writeErr(w, http.StatusBadRequest, "validation_error", "reason is longer than 1024 bytes")
		return
	}
	if _, ok := s.allowRun(w, r, rid, needWrite); !ok {
		return
	}
	switch err := s.Orch.Cancel(r.Context(), tenantOf(r), rid, principalOf(r), req.Reason); {
	case errors.Is(err, core.ErrConflict):
		writeErr(w, http.StatusConflict, "conflict", err.Error())
		return
	case err != nil:
		writeErr(w, http.StatusNotFound, "not_found", err.Error())
		return
	}
	w.WriteHeader(http.StatusAccepted)
}

// reExecuteRun answers with the copy's result, whatever its status; an error
// means the copy could not start.
func (s *Server) reExecuteRun(w http.ResponseWriter, r *http.Request) {
	rid := core.RunID(r.PathValue("rid"))
	if _, ok := s.allowRun(w, r, rid, needWrite); !ok {
		return
	}
	res, err := s.Orch.ReExecute(r.Context(), tenantOf(r), rid, principalOf(r))
	switch {
	case res.RunID != "":
		writeJSON(w, http.StatusOK, res)
	case errors.Is(err, core.ErrNotFound):
		writeErr(w, http.StatusNotFound, "not_found", err.Error())
	case errors.Is(err, core.ErrConflict):
		writeErr(w, http.StatusConflict, "conflict", err.Error())
	case errors.Is(err, runtime.ErrNotRecorded):
		writeErr(w, http.StatusUnprocessableEntity, "not_recorded", err.Error())
	default:
		writeErr(w, http.StatusInternalServerError, "internal_error", err.Error())
	}
}

func (s *Server) resumeRun(w http.ResponseWriter, r *http.Request) {
	rid := core.RunID(r.PathValue("rid"))
	if _, ok := s.allowRun(w, r, rid, needWrite); !ok {
		return
	}
	var req struct {
		Limits core.Limits `json:"limits"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		writeDecodeErr(w, err)
		return
	}
	switch err := s.Orch.Resume(r.Context(), tenantOf(r), rid, principalOf(r), req.Limits); {
	case errors.Is(err, core.ErrNotFound):
		writeErr(w, http.StatusNotFound, "not_found", err.Error())
	case errors.Is(err, core.ErrConflict):
		writeErr(w, http.StatusConflict, "conflict", err.Error())
	case errors.Is(err, core.ErrOverloaded):
		w.Header().Set("Retry-After", "1")
		writeErr(w, http.StatusServiceUnavailable, "overloaded", err.Error())
	case err != nil:
		writeErr(w, http.StatusInternalServerError, "internal_error", err.Error())
	default:
		w.WriteHeader(http.StatusAccepted)
	}
}
