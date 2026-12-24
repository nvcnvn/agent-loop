package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"

	"github.com/google/uuid"

	"github.com/nvcnvn/agent-loop/core"
	"github.com/nvcnvn/agent-loop/store"
)

// approvalPage is the default and largest page of GET /v1/approvals.
const approvalPage = 100

func (s *Server) listApprovals(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	f := store.ApprovalFilter{RunID: core.RunID(q.Get("run_id")), Status: q.Get("status"), After: core.ApprovalID(q.Get("after")), Limit: approvalPage}
	switch f.Status {
	case "":
		f.Status = "requested"
	case "all":
		f.Status = ""
	case "requested", "approved", "rejected", "expired", "canceled":
	default:
		writeErr(w, http.StatusBadRequest, "validation_error", "status must be requested, approved, rejected, expired, canceled or all")
		return
	}
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > approvalPage {
			writeErr(w, http.StatusBadRequest, "validation_error", fmt.Sprintf("limit must be from 1 to %d", approvalPage))
			return
		}
		f.Limit = n
	}
	if f.After != "" && uuid.Validate(string(f.After)) != nil {
		writeErr(w, http.StatusBadRequest, "validation_error", "after must be an approval ID")
		return
	}
	if f.RunID != "" {
		if _, ok := s.allowRun(w, r, f.RunID, needRead); !ok {
			return
		}
	}
	if id := identityOf(r); !id.Role.Operates() {
		f.Participant = id.Principal
	}
	approvals, err := s.Store.ListApprovals(r.Context(), tenantOf(r), f)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal_error", err.Error())
		return
	}
	resp := map[string]any{"approvals": approvals}
	if len(approvals) == f.Limit {
		resp["next_after"] = approvals[len(approvals)-1].ID
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) resolveApproval(w http.ResponseWriter, r *http.Request) {
	aid := core.ApprovalID(r.PathValue("aid"))
	var req struct {
		Decision string          `json:"decision"`
		Payload  json.RawMessage `json:"payload"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeDecodeErr(w, err)
		return
	}
	if req.Decision != "approved" && req.Decision != "rejected" {
		writeErr(w, http.StatusBadRequest, "validation_error", "decision must be approved|rejected")
		return
	}
	if uuid.Validate(string(aid)) != nil {
		writeNotFound(w)
		return
	}
	approval, err := s.Store.GetApproval(r.Context(), tenantOf(r), aid)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	if _, ok := s.allowRun(w, r, approval.RunID, needWrite); !ok {
		return
	}
	switch err := s.Store.ResolveApproval(r.Context(), tenantOf(r), aid, req.Decision, principalOf(r), req.Payload); {
	case errors.Is(err, core.ErrNotFound):
		writeErr(w, http.StatusNotFound, "not_found", err.Error())
		return
	case errors.Is(err, core.ErrConflict):
		writeErr(w, http.StatusConflict, "conflict", "approval is already resolved or expired")
		return
	case err != nil:
		writeErr(w, http.StatusInternalServerError, "internal_error", err.Error())
		return
	}
	w.WriteHeader(http.StatusOK)
}
