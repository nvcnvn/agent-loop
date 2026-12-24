package runtime

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sync"

	"github.com/nvcnvn/agent-loop/core"
	"github.com/nvcnvn/agent-loop/model"
)

// heard is what people wrote to a run while it was going, for one of its
// agents to read, and the sequence of the last of it.
type heard struct {
	turns   []model.Message
	through int64
	next    string // in a re-execution, the conversation of the model call that comes next
}

// hear returns what people wrote to the run after h, for agent, whose conversation is messages.
func (o *Orchestrator) hear(ctx context.Context, at scope, agent string, messages []model.Message, h heard) (heard, error) {
	if o.replayWords != nil {
		return o.replayWords.hear(agent, messages, h), nil
	}
	events, err := o.Store.ListRunEvents(ctx, at.tenant, at.run, h.through, 0, core.EvHumanMessage)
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
	said     []core.Event // the messages people wrote to the original
	mu       sync.Mutex
	answered map[string]int // how many model calls of an agent with a conversation got a reply, less those made again
}

func (r *wordsReplay) hear(agent string, messages []model.Message, h heard) heard {
	r.mu.Lock()
	defer r.mu.Unlock()
	if h.next == conversationKey(agent, messages) {
		return h
	}
	with := h
	for i := -1; i < len(r.said); i++ {
		if i >= 0 {
			if r.said[i].Sequence <= h.through {
				continue
			}
			with.add(r.said[i])
		}
		if conversation := conversationKey(agent, append(slices.Clone(messages), with.turns...)); r.answered[conversation] > 0 {
			r.answered[conversation]--
			with.next = conversation
			return with
		}
	}
	return h
}

func conversationKey(agent string, messages []model.Message) string {
	return agent + "\x00" + string(mustJSON(messages))
}
