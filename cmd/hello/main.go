// Command hello asks an agent with one tool a question. It needs Ollama (https://ollama.com) with the model below.
package main

import (
	"context"
	"fmt"
	"log"

	"github.com/nvcnvn/agent-loop/core"
	"github.com/nvcnvn/agent-loop/model/ollama"
	"github.com/nvcnvn/agent-loop/runtime"
	"github.com/nvcnvn/agent-loop/store"
	"github.com/nvcnvn/agent-loop/tool"
)

type city struct{ Name string }

func main() {
	tools := tool.NewRegistry()
	weather := core.ToolDefinition{Name: "weather", Description: "The weather in a city.", SideEffect: core.SideReadExternal}
	if err := tool.Add(tools, weather, func(_ context.Context, _ tool.Call, in city) (string, error) {
		return "light rain in " + in.Name, nil
	}); err != nil {
		log.Fatal(err)
	}
	agent := runtime.Agent{Name: "assistant", Model: "qwen3-vl:2b", Provider: ollama.New("", nil), Tools: []string{"weather"}}
	o := runtime.NewOrchestrator(store.NewMemStore(), tools, []runtime.Agent{agent})
	for ev, err := range o.Run(context.Background(), runtime.Ask("assistant", "Do I need an umbrella in Hanoi?")) {
		if err != nil {
			log.Fatal(err)
		}
		fmt.Println(ev.Type, ev.Text())
	}
}
