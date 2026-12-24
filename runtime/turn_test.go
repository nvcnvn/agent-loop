package runtime

import (
	"encoding/json"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/nvcnvn/agent-loop/core"
	"github.com/nvcnvn/agent-loop/model"
)

// However a conversation changes from one call to the next, what is stored gives back each request.
func TestStoredRequestsGiveBackWhatWasAsked(t *testing.T) {
	for seed := range uint64(200) {
		r := rand.New(rand.NewPCG(seed, 1))
		message := func() model.Message {
			m := model.Message{Role: "assistant", Content: string(rune('a' + r.IntN(2))), ToolCallID: string(rune('a' + r.IntN(2)))}
			switch r.IntN(4) {
			case 0:
				m.Thinking = "hm"
			case 1:
				m.ToolCalls = []model.ToolCall{{ID: "c", Input: json.RawMessage(`{ "a": ` + string(rune('0'+r.IntN(2))) + ` }`)}}
			case 2:
				m.Images = []model.Image{{MimeType: "image/png", Data: []byte{byte(r.IntN(2))}}}
			}
			return m
		}
		var asking turn
		var read model.ChatRequest
		req := model.ChatRequest{Model: "m", Tools: []model.ToolSpec{{Name: "t", InputSchema: json.RawMessage(`{ "type": "object" }`)}}}
		for range 20 {
			req.StepID = core.StepID(core.NewID())
			switch r.IntN(6) {
			case 0:
				if len(req.Messages) > 0 {
					req.Messages[r.IntN(len(req.Messages))] = message()
				}
			case 1:
				req.Messages = req.Messages[:r.IntN(len(req.Messages)+1)]
			case 2:
				req.Parameters = map[string]any{"seed": r.IntN(2)}
			}
			req.Messages = append(req.Messages, message())
			hidden, err := json.Marshal(asking.stored(req))
			if err != nil {
				t.Fatal(err)
			}
			if read, err = readRequest(core.Event{StepID: req.StepID, HiddenPayload: hidden}, read); err != nil || !slices.Equal(mustJSON(read), mustJSON(req)) {
				t.Fatalf("seed %d: read %s, asked %s: %v", seed, mustJSON(read), mustJSON(req), err)
			}
			asking.follows(req.StepID, req)
			if r.IntN(5) == 0 { // another process goes on
				asking = turn{}
				asking.follows(req.StepID, read)
			}
		}
	}
}

func FuzzReadRequest(f *testing.F) {
	f.Add([]byte(`{"after":"a","kept":1,"messages":[{"role":"user"}]}`))
	f.Add([]byte(`{"request":{"model":"m"}}`))
	f.Add([]byte(`{"after":"a","kept":-1}`))
	f.Fuzz(func(t *testing.T, hidden []byte) {
		before := model.ChatRequest{StepID: "a", Model: "m", Messages: []model.Message{{Role: "user"}, {Role: "assistant"}}}
		if req, err := readRequest(core.Event{StepID: "b", HiddenPayload: hidden}, before); err == nil && req.StepID != "b" {
			t.Fatalf("%+v", req)
		}
	})
}
