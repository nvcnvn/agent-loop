package runtime

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/nvcnvn/agent-loop/core"
	"github.com/nvcnvn/agent-loop/model"
	"github.com/nvcnvn/agent-loop/store"
)

// heard is what people wrote to a run while it was going, for one of its
// agents to read, and the sequence of the last of it.
type heard struct {
	turns   []model.Message
	through int64
}

// hear returns what people wrote to the run after sequence, for an agent whose conversation is messages.
func (o *Orchestrator) hear(ctx context.Context, at scope, messages []model.Message, after int64) (heard, error) {
	h := heard{through: after}
	if o.replayWords != nil {
		return o.replayWords.hear(messages, h), nil
	}
	events, err := o.Store.ListRunEvents(ctx, at.tenant, at.run, after, 0, core.EvHumanMessage)
	if err != nil {
		return h, fmt.Errorf("messages to the run: %w", err)
	}
	for _, ev := range events {
		h.add(ev)
	}
	return h, nil
}

func (h *heard) add(ev core.Event) {
	var said struct{ Content string }
	_ = json.Unmarshal(ev.Payload, &said)
	h.turns, h.through = append(h.turns, model.Message{Role: model.RoleUser, Content: said.Content}), ev.Sequence
}

// wordsReplay lets an agent of a re-execution read each message before the same model call as in the original run.
type wordsReplay struct {
	said  []core.Event    // the messages people wrote to the original
	asked map[string]bool // the conversations its model calls were made with
}

func (r *wordsReplay) hear(messages []model.Message, h heard) heard {
	with := h
	conversation := slices.Clone(messages)
	for _, ev := range r.said {
		if ev.Sequence <= h.through {
			continue
		}
		with.add(ev)
		if r.asked[string(mustJSON(append(conversation, with.turns...)))] {
			return with
		}
	}
	return h
}

// withoutWords drops the messages that people wrote to the run itself, which its agents hear as they come.
func (o *Orchestrator) withoutWords(ctx context.Context, tenant core.TenantID, run core.RunID, messages []store.MessageProjection) ([]store.MessageProjection, error) {
	events, err := o.Store.ListRunEvents(ctx, tenant, run, 0, 0, core.EvHumanMessage)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(messages, func(m store.MessageProjection) bool {
		return slices.ContainsFunc(events, func(ev core.Event) bool { return ev.ID == m.EventID })
	}), nil
}
