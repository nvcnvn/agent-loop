package api

import (
	"errors"
	"net/http"
	"regexp"

	"github.com/nvcnvn/agent-loop/core"
	"github.com/nvcnvn/agent-loop/runtime"
	"github.com/nvcnvn/agent-loop/store"
)

type errorResp struct {
	Code      string `json:"code"`
	Message   string `json:"message"`
	Retryable bool   `json:"retryable"`
	RequestID string `json:"request_id"`
}

// requestIDHeader names a request in its response, in errors and in the log.
const requestIDHeader = "X-Request-Id"

var goodRequestID = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)

// requestID is the ID a proxy gave the request, or a new one.
func requestID(r *http.Request) string {
	if id := r.Header.Get(requestIDHeader); goodRequestID.MatchString(id) {
		return id
	}
	return core.NewID()
}

func writeErr(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, errorResp{
		Code: code, Message: msg, RequestID: w.Header().Get(requestIDHeader),
		Retryable: status == http.StatusInternalServerError || status == http.StatusServiceUnavailable,
	})
}

// callerErrors are the errors whose message tells the caller what to change.
var callerErrors = []struct {
	err    error
	status int
	code   string
}{
	{core.ErrInvalid, http.StatusBadRequest, "validation_error"},
	{store.ErrInvalidMemory, http.StatusBadRequest, "validation_error"},
	{store.ErrMemoryTooLarge, http.StatusRequestEntityTooLarge, "validation_error"},
	{runtime.ErrNotRecorded, http.StatusUnprocessableEntity, "not_recorded"},
	{core.ErrConflict, http.StatusConflict, "conflict"},
	{core.ErrOverloaded, http.StatusServiceUnavailable, "overloaded"},
}

// writeFailure answers a request that failed with err. What the server itself
// failed at goes only to its log.
func writeFailure(w http.ResponseWriter, err error) {
	for _, c := range callerErrors {
		if errors.Is(err, c.err) {
			if c.status == http.StatusServiceUnavailable {
				w.Header().Set("Retry-After", "1")
			}
			writeErr(w, c.status, c.code, err.Error())
			return
		}
	}
	if errors.Is(err, core.ErrNotFound) {
		writeNotFound(w)
		return
	}
	if rec, ok := w.(*statusRecorder); ok {
		rec.err = err
	}
	writeErr(w, http.StatusInternalServerError, "internal_error", "the server failed; its log has the reason under the request ID")
}

// writeNotFound answers alike for what does not exist and what the caller may not see.
func writeNotFound(w http.ResponseWriter) {
	writeErr(w, http.StatusNotFound, "not_found", core.ErrNotFound.Error())
}

func writeDecodeErr(w http.ResponseWriter, err error) {
	if tooLarge := (*http.MaxBytesError)(nil); errors.As(err, &tooLarge) {
		writeErr(w, http.StatusRequestEntityTooLarge, "validation_error", err.Error())
		return
	}
	writeErr(w, http.StatusBadRequest, "validation_error", err.Error())
}
