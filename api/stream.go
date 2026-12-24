package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/nvcnvn/agent-loop/core"
	"github.com/nvcnvn/agent-loop/runtime"
)

// streamEvents serves SSE. It honours Last-Event-ID by parsing the last seen
// run-sequence number out of the value (we encode events as
// "<run-sequence>" so resume is trivial).
func (s *Server) streamEvents(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	rid := core.RunID(r.PathValue("rid"))
	tenant := tenantOf(r)
	if _, ok := s.allowRun(w, r, rid, needRead); !ok {
		return
	}
	visible := func(v core.Visibility) bool { return s.visible(r, v) }
	var deltas <-chan runtime.Delta
	if r.URL.Query().Get("deltas") == "1" {
		var stop func()
		deltas, stop = s.Orch.SubscribeDeltas(rid)
		defer stop()
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	afterSeq, err := strconv.ParseInt(r.Header.Get("Last-Event-ID"), 10, 64)
	if err != nil {
		afterSeq, _ = strconv.ParseInt(r.URL.Query().Get("after"), 10, 64)
	}

	// 1. Drain history first. A terminal event followed by others ended an
	// attempt of a run that was resumed later.
	history, _ := s.Store.ListRunEvents(r.Context(), tenant, rid, afterSeq, 0)
	for i, ev := range history {
		writeSSE(w, ev, visible)
		afterSeq = ev.Sequence
		if endsRun(ev) && i == len(history)-1 {
			flusher.Flush()
			return
		}
	}
	flusher.Flush()

	// 2. Subscribe to live events.
	ch, cancel := s.Store.Subscribe(r.Context(), rid, afterSeq)
	defer cancel()
	heartbeat := time.NewTicker(15 * time.Second)
	defer heartbeat.Stop()

	ctx := r.Context()
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.streamsClosed:
			return
		case ev, ok := <-ch:
			if !ok {
				return
			}
			if ev.Sequence <= afterSeq {
				continue
			}
			for drained := false; !drained; {
				select {
				case d := <-deltas:
					writeDelta(w, d)
				default:
					drained = true
				}
			}
			writeSSE(w, ev, visible)
			afterSeq = ev.Sequence
			flusher.Flush()
			if endsRun(ev) {
				return
			}
		case d := <-deltas:
			writeDelta(w, d)
			flusher.Flush()
		case <-heartbeat.C:
			_, _ = fmt.Fprintf(w, ": heartbeat\n\n")
			flusher.Flush()
		}
	}
}

// deltaEvent is the SSE event of a reply delta. It has no id, so it does not
// move Last-Event-ID; a reconnecting client misses deltas, not events.
const deltaEvent = "agent_message_delta"

func writeDelta(w http.ResponseWriter, d runtime.Delta) {
	body, _ := json.Marshal(d)
	_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", deltaEvent, body)
}

func endsRun(ev core.Event) bool {
	if ev.Type != core.EvRunStateChanged {
		return false
	}
	var p struct {
		Status core.RunStatus `json:"status"`
	}
	_ = json.Unmarshal(ev.Payload, &p)
	return p.Status.Terminal()
}

func writeSSE(w http.ResponseWriter, ev core.Event, visible func(core.Visibility) bool) {
	if !visible(ev.Visibility) {
		return
	}
	envelope := map[string]any{
		"schema_version": "2026-05-09",
		"tenant_id":      ev.TenantID,
		"session_id":     ev.SessionID,
		"run_id":         ev.RunID,
		"sequence":       ev.Sequence,
		"visibility":     ev.Visibility,
		"occurred_at":    ev.OccurredAt,
		"payload":        ev.Payload,
		"event_id":       ev.ID,
		"correlation_id": ev.CorrelationID,
		"actor_id":       ev.ActorID,
	}
	if ev.ParentEventID != "" {
		envelope["parent_event_id"] = ev.ParentEventID
	}
	if ev.CausationID != "" {
		envelope["causation_id"] = ev.CausationID
	}
	body, _ := json.Marshal(envelope)
	_, _ = fmt.Fprintf(w, "id: %d\nevent: %s\ndata: %s\n\n", ev.Sequence, ev.Type, body)
}
