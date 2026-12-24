package runtime

import (
	"bytes"
	"encoding/json"
	"errors"
	"reflect"
	"slices"

	"github.com/nvcnvn/agent-loop/core"
	"github.com/nvcnvn/agent-loop/model"
)

// turn is what a task remembers from one of its agent's model calls to the next.
type turn struct {
	heard int64             // the sequence of the last message to the run in the conversation
	step  core.StepID       // of the last call
	asked model.ChatRequest // its request
}

// storedRequest is how a model call's request is stored: whole, or as what it
// adds to the conversation of the task's call before.
type storedRequest struct {
	Request  *model.ChatRequest `json:"request,omitempty"`
	After    core.StepID        `json:"after,omitempty"`    // that call
	Kept     int                `json:"kept,omitempty"`     // how many of its messages come first
	Messages []model.Message    `json:"messages,omitempty"` // what follows them
}

// follows makes req, the request of step, what the next one is compared with. It copies the
// conversation, whose end the task may write over.
func (t *turn) follows(step core.StepID, req model.ChatRequest) {
	t.step, t.asked = step, req
	t.asked.Messages = slices.Clone(req.Messages)
}

// alike reports whether a and b are stored alike.
func alike(a, b any) bool {
	return reflect.DeepEqual(a, b) || bytes.Equal(mustJSON(a), mustJSON(b))
}

func (t *turn) stored(req model.ChatRequest) storedRequest {
	if t == nil || t.step == "" {
		return storedRequest{Request: &req}
	}
	kept := 0
	for kept < min(len(t.asked.Messages), len(req.Messages)) && alike(t.asked.Messages[kept], req.Messages[kept]) {
		kept++
	}
	same := t.asked
	same.StepID, same.Messages = req.StepID, req.Messages
	if kept == 0 || !alike(same, req) {
		return storedRequest{Request: &req}
	}
	return storedRequest{After: t.step, Kept: kept, Messages: req.Messages[kept:]}
}

// readRequest puts together the request of a model_call_started event, given
// that of the task's turn before it.
func readRequest(ev core.Event, before model.ChatRequest) (model.ChatRequest, error) {
	var s storedRequest
	if err := json.Unmarshal(ev.HiddenPayload, &s); err != nil {
		return model.ChatRequest{}, err
	}
	if s.Request != nil {
		s.Request.StepID = ev.StepID
		return *s.Request, nil
	}
	if s.After == "" || s.After != before.StepID || s.Kept < 0 || s.Kept > len(before.Messages) {
		return model.ChatRequest{}, errors.New("the call it goes on from is missing")
	}
	before.StepID, before.Messages = ev.StepID, slices.Concat(before.Messages[:s.Kept], s.Messages)
	return before, nil
}
