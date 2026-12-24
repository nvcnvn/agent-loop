package api

import (
	"cmp"
	"mime"
	"net/http"
	"strconv"

	"github.com/google/uuid"

	"github.com/nvcnvn/agent-loop/core"
)

func (s *Server) listArtifacts(w http.ResponseWriter, r *http.Request) {
	rid := core.RunID(r.PathValue("rid"))
	if _, ok := s.allowRun(w, r, rid, needRead); !ok {
		return
	}
	// ponytail: the store reads every artifact's content to list them; add a metadata-only query if runs hold large files.
	artifacts, err := s.Store.ListRunArtifacts(r.Context(), tenantOf(r), rid)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal_error", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"artifacts": artifacts})
}

// downloadArtifact serves an artifact as an attachment that browsers neither
// sniff nor run, since tools and models choose its content and MIME type.
func (s *Server) downloadArtifact(w http.ResponseWriter, r *http.Request) {
	aid := r.PathValue("aid")
	if uuid.Validate(aid) != nil {
		writeErr(w, http.StatusNotFound, "not_found", "no such artifact")
		return
	}
	a, err := s.Store.GetArtifact(r.Context(), tenantOf(r), aid)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	if !s.allowSession(w, r, a.SessionID, needRead) {
		return
	}
	contentType := "application/octet-stream"
	if _, _, err := mime.ParseMediaType(a.MimeType); err == nil {
		contentType = a.MimeType
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Disposition", cmp.Or(mime.FormatMediaType("attachment", map[string]string{"filename": a.Name}), "attachment"))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "sandbox")
	w.Header().Set("Content-Length", strconv.Itoa(len(a.Content)))
	_, _ = w.Write(a.Content)
}

// listArtifactVersions lists every version of the artifact's name in its session.
func (s *Server) listArtifactVersions(w http.ResponseWriter, r *http.Request) {
	aid := r.PathValue("aid")
	if uuid.Validate(aid) != nil {
		writeNotFound(w)
		return
	}
	a, err := s.Store.GetArtifact(r.Context(), tenantOf(r), aid)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	if !s.allowSession(w, r, a.SessionID, needRead) {
		return
	}
	versions, err := s.Store.ListArtifactVersions(r.Context(), a.TenantID, a.SessionID, a.Name)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"artifacts": versions})
}
