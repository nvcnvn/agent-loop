package tool

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/nvcnvn/agent-loop/core"
)

type text struct {
	Text string `json:"text"`
}

type document struct {
	Name, Content, Kind string
	MimeType            string `json:"mime_type"`
}

// RegisterBuiltins adds the demo tools, and artifact.save, which lets an agent save a document it wrote as a run artifact.
func RegisterBuiltins(r *Registry) error {
	pure := func(name, description, input string) core.ToolDefinition {
		return core.ToolDefinition{
			Name: name, Description: description, InputSchema: json.RawMessage(input),
			Idempotency: core.IdemIdempotent, SideEffect: core.SideNone, Concurrency: core.ConcurrencyParallelRead,
		}
	}
	const oneText = `{"type":"object","properties":{"text":{"type":"string"}},"required":["text"]}`
	const twoNumbers = `{"type":"object","properties":{"a":{"type":"number"},"b":{"type":"number"}},"required":["a","b"]}`
	return errors.Join(
		Add(r, pure("echo", "Echo back the provided text. Read-only, parallel safe.", oneText), func(_ context.Context, _ Call, in text) (text, error) {
			return in, nil
		}),
		Add(r, pure("uppercase", "Return the uppercase version of the provided text.", oneText), func(_ context.Context, _ Call, in text) (text, error) {
			return text{strings.ToUpper(in.Text)}, nil
		}),
		Add(r, pure("math.add", "Return the sum of a and b.", twoNumbers), func(_ context.Context, _ Call, in struct{ A, B float64 }) (map[string]float64, error) {
			return map[string]float64{"sum": in.A + in.B}, nil
		}),
		Add(r, core.ToolDefinition{
			Name:        "artifact.save",
			Description: "Save a document you wrote, such as a report, code patch or test result, as a file of this run.",
			InputSchema: json.RawMessage(`{
				"type":"object",
				"properties":{
					"name":{"type":"string","minLength":1,"description":"file name, such as report.md"},
					"content":{"type":"string","description":"the whole document"},
					"kind":{"type":"string","enum":["file","json","report","patch","test_result"]},
					"mime_type":{"type":"string","description":"defaults to text/plain"}
				},
				"required":["name","content"]
			}`),
			SideEffect:  core.SideWriteInternal,
			Concurrency: core.ConcurrencyParallelIsolatedWrite,
		}, saveArtifact),
	)
}

func saveArtifact(_ context.Context, _ Call, in document) (Result, error) {
	if in.MimeType == "" {
		in.MimeType = "text/plain; charset=utf-8"
	}
	out, err := json.Marshal(map[string]any{"saved": in.Name, "size": len(in.Content)})
	return Result{Output: out, Artifacts: []Artifact{{Name: in.Name, Kind: in.Kind, MimeType: in.MimeType, Content: []byte(in.Content)}}}, err
}
