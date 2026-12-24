package tool_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/nvcnvn/agent-loop/core"
	"github.com/nvcnvn/agent-loop/tool"
)

type refund struct {
	Order  string `json:"order" jsonschema:"the order's ID"`
	Reason string `json:"reason,omitempty"`
}

type refunded struct {
	ID  string `json:"id"`
	Key string `json:"key"`
}

func TestAddTakesTheInputSchemaFromTheFunction(t *testing.T) {
	r := tool.NewRegistry()
	err := tool.Add(r, core.ToolDefinition{Name: "refund"}, func(_ context.Context, call tool.Call, in refund) (refunded, error) {
		if in.Order == "O-0" {
			return refunded{}, errors.New("no such order")
		}
		return refunded{ID: "R-" + in.Order, Key: call.IdempotencyKey}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	def, exec, _ := r.Get("refund")
	if !strings.Contains(string(def.InputSchema), `"the order's ID"`) {
		t.Errorf("schema %s", def.InputSchema)
	}
	for in, ok := range map[string]bool{
		`{"order":"1"}`: true, `{"order":"1","reason":"late"}`: true,
		`{}`: false, `{"order":1}`: false, `{"order":"1","dry_run":true}`: false,
	} {
		if err := r.CheckInput("refund", json.RawMessage(in)); (err == nil) != ok {
			t.Errorf("CheckInput(%s) = %v", in, err)
		}
	}
	for in, want := range map[string]string{
		`{"order":"1"}`: `{"id":"R-1","key":"k"}`, `{"order":"O-0"}`: "no such order", `{"order":1}`: "cannot unmarshal",
	} {
		res, err := exec.Execute(t.Context(), tool.Call{Input: json.RawMessage(in), IdempotencyKey: "k"})
		if got := string(res.Output); err != nil && !strings.Contains(err.Error(), want) || err == nil && got != want {
			t.Errorf("%s: %s %v", in, got, err)
		}
	}
}

func TestAddKeepsAGivenSchemaAndAWholeResult(t *testing.T) {
	r := tool.NewRegistry()
	given := json.RawMessage(`{"type":"object","properties":{"kind":{"enum":["a","b"]}}}`)
	err := tool.Add(r, core.ToolDefinition{Name: "x", InputSchema: given}, func(_ context.Context, _ tool.Call, in struct{ Kind string }) (tool.Result, error) {
		return tool.Result{Output: json.RawMessage(`"` + in.Kind + `"`), CostUnits: 3}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	def, exec, _ := r.Get("x")
	res, err := exec.Execute(t.Context(), tool.Call{Input: json.RawMessage(`{"kind":"b"}`)})
	if err != nil || string(res.Output) != `"b"` || res.CostUnits != 3 || string(def.InputSchema) != string(given) {
		t.Fatalf("%s %+v %v", def.InputSchema, res, err)
	}
}

func TestAddRefusesAnInputNoModelCanWrite(t *testing.T) {
	err := tool.Add(tool.NewRegistry(), core.ToolDefinition{Name: "x"}, func(context.Context, tool.Call, struct{ F func() }) (string, error) { return "", nil })
	if err == nil || !strings.Contains(err.Error(), "tool x: input") {
		t.Fatal(err)
	}
	err = tool.Add(tool.NewRegistry(), core.ToolDefinition{Name: "x"}, func(context.Context, tool.Call, string) (string, error) { return "", nil })
	if err == nil || !strings.Contains(err.Error(), "object") {
		t.Fatal(err)
	}
}

type hex struct{ n int }

func (h *hex) UnmarshalText(b []byte) error { _, err := fmt.Sscanf(string(b), "%x", &h.n); return err }

type celsius struct{ Degrees float64 }

func (c *celsius) UnmarshalJSON(b []byte) error { return json.Unmarshal(b, &c.Degrees) }

func TestAddReadsWhatItsSchemaAsksFor(t *testing.T) {
	type in struct {
		ID    uuid.UUID       `json:"id"`
		Color []*hex          `json:"color"`
		Data  []byte          `json:"data"`
		Any   json.RawMessage `json:"any"`
		When  time.Time       `json:"when"`
		Skip  celsius         `json:"-"`
	}
	r := tool.NewRegistry()
	var got in
	if err := tool.Add(r, core.ToolDefinition{Name: "x"}, func(_ context.Context, _ tool.Call, i in) (string, error) { got = i; return "", nil }); err != nil {
		t.Fatal(err)
	}
	input := json.RawMessage(`{"id":"6ba7b810-9dad-11d1-80b4-00c04fd430c8","color":["ff"],"data":"aGk=","any":{"a":1},"when":"2026-01-02T03:04:05Z"}`)
	if err := r.CheckInput("x", input); err != nil {
		t.Fatal(err)
	}
	_, exec, _ := r.Get("x")
	if _, err := exec.Execute(t.Context(), tool.Call{Input: input}); err != nil {
		t.Fatal(err)
	}
	if got.ID == uuid.Nil || got.Color[0].n != 255 || string(got.Data) != "hi" || string(got.Any) != `{"a":1}` || got.When.Year() != 2026 {
		t.Fatalf("%+v", got)
	}
	for name, err := range map[string]error{
		"celsius": tool.Add(r, core.ToolDefinition{Name: "y"}, func(context.Context, tool.Call, struct{ C []celsius }) (string, error) { return "", nil }),
		"field N": tool.Add(r, core.ToolDefinition{Name: "y"}, func(context.Context, tool.Call, struct {
			N int `json:",string"`
		}) (string, error) {
			return "", nil
		}),
		"no function": tool.Add[struct{}, string](r, core.ToolDefinition{Name: "y"}, nil),
	} {
		if err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("%v, want %q", err, name)
		}
	}
}

func TestAddTakesAResultByPointer(t *testing.T) {
	r := tool.NewRegistry()
	for name, res := range map[string]*tool.Result{"full": {Output: json.RawMessage(`1`), CostUnits: 3}, "none": nil} {
		if err := tool.Add(r, core.ToolDefinition{Name: name}, func(context.Context, tool.Call, struct{}) (*tool.Result, error) { return res, nil }); err != nil {
			t.Fatal(err)
		}
		_, exec, _ := r.Get(name)
		got, err := exec.Execute(t.Context(), tool.Call{Input: json.RawMessage(`{}`)})
		if err != nil || res != nil && (string(got.Output) != "1" || got.CostUnits != 3) || res == nil && string(got.Output) != "null" {
			t.Errorf("%s: %+v %v", name, got, err)
		}
	}
}
