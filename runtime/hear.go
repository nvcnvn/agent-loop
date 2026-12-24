package runtime

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/nvcnvn/agent-loop/core"
	"github.com/nvcnvn/agent-loop/model"
)

// heard is what people wrote to a run while it was going, for one of its
// agents to read, and the sequence of the last of it.
type heard struct {
	turns   []model.Message
	through int64
}

// hear returns what people wrote to the run after the sequence after, and other agents to this one, for the agent
// of a task whose conversation is messages, and which the delegate call step gave it, if one did.
func (o *Orchestrator) hear(ctx context.Context, at scope, step core.StepID, messages []model.Message, after int64) (heard, error) {
	h := heard{through: after}
	if o.replay != nil {
		h.turns = o.replay.hear(at.task, messages)
		return h, nil
	}
	events, err := o.Store.ListRunEvents(ctx, at.tenant, at.run, h.through, 0, core.EvHumanMessage, core.EvTaskMessage)
	if err != nil {
		return h, fmt.Errorf("messages to the run: %w", err)
	}
	for _, ev := range events {
		if isFor(ev, at.task, step) {
			h.add(ev)
		}
	}
	return h, nil
}

func (h *heard) add(ev core.Event) {
	var said struct{ Content string }
	_ = json.Unmarshal(ev.Payload, &said)
	h.turns, h.through = append(h.turns, model.Message{Role: model.RoleUser, Content: said.Content}), ev.Sequence
}
