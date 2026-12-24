package main

import (
	"cmp"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"time"

	"github.com/nvcnvn/agent-loop/model"
	"github.com/nvcnvn/agent-loop/model/ollama"
	"github.com/nvcnvn/agent-loop/model/openai"
	"github.com/nvcnvn/agent-loop/observe"
)

// providerConfig is one model endpoint of the config file.
type providerConfig struct {
	Kind    string         `json:"kind"` // openai or ollama
	BaseURL string         `json:"base_url"`
	APIKey  string         `json:"api_key,omitempty"`
	Timeout time.Duration  `json:"timeout,omitempty"` // of one call; default 2m
	Price   openai.Price   `json:"price,omitzero"`    // openai only
	Extra   map[string]any `json:"extra,omitempty"`   // openai only; merged into every request
}

func openProviders(configs map[string]providerConfig, redactor *observe.Redactor) (map[string]model.Provider, error) {
	out := map[string]model.Provider{}
	for name, c := range configs {
		redactor.Add(c.APIKey)
		if c.BaseURL == "" || c.Timeout < 0 {
			return nil, fmt.Errorf("%s: needs a base_url, and no negative timeout", name)
		}
		client := &http.Client{Timeout: cmp.Or(c.Timeout, 2*time.Minute)}
		switch c.Kind {
		case "openai":
			p := openai.New(c.BaseURL, c.APIKey)
			p.HTTP, p.Price, p.Extra = client, c.Price, c.Extra
			out[name] = model.WithRetry(p)
		case "ollama":
			if c.APIKey != "" || c.Price != (openai.Price{}) || c.Extra != nil {
				return nil, fmt.Errorf("%s: api_key, price and extra are for kind openai", name)
			}
			out[name] = model.WithRetry(ollama.New(c.BaseURL, client))
		default:
			return nil, fmt.Errorf("%s: kind %q is not openai or ollama", name, c.Kind)
		}
	}
	return out, nil
}

// useProviders puts each agent on the provider it names, or else on the default one with its model.
func (c *fileConfig) useProviders(prov model.Provider, modelName string, named map[string]model.Provider) error {
	for i := range c.Agents {
		a := &c.Agents[i]
		if a.ProviderName == "" {
			a.Provider, a.Model = prov, cmp.Or(a.Model, modelName)
			continue
		}
		p, ok := named[a.ProviderName]
		if !ok {
			return fmt.Errorf("agent %q: unknown provider %q", a.Name, a.ProviderName)
		}
		a.Provider = p
	}
	return nil
}

// openProvider returns the default provider and model, which the environment names.
func openProvider() (model.Provider, string) {
	if name := os.Getenv("LLM_MODEL"); name != "" && os.Getenv("LLM_BASE_URL") != "" {
		p := openai.New(os.Getenv("LLM_BASE_URL"), os.Getenv("LLM_API_KEY"))
		if raw := os.Getenv("LLM_PRICE"); raw != "" {
			if _, err := fmt.Sscanf(raw, "%g,%g,%g", &p.Price.Input, &p.Price.CachedInput, &p.Price.Output); err != nil {
				fatal("invalid LLM_PRICE, want input,cached_input,output per million tokens", err)
			}
		}
		slog.Info("using OpenAI-compatible endpoint", "model", name, "base_url", p.BaseURL)
		return model.WithRetry(p), name
	}
	modelName := os.Getenv("OLLAMA_MODEL")
	if modelName == "" {
		return model.NewMockProvider(model.MockResponse{Content: "Hello from agent-loop!"}), "mock"
	}
	baseURL := os.Getenv("OLLAMA_BASE_URL")
	if baseURL == "" {
		baseURL = os.Getenv("OLLAMA_URL")
	}
	timeout := 60 * time.Second
	if raw := os.Getenv("OLLAMA_TIMEOUT_SECONDS"); raw != "" {
		seconds, err := strconv.Atoi(raw)
		if err != nil || seconds <= 0 {
			fatal("invalid OLLAMA_TIMEOUT_SECONDS", fmt.Errorf("%q", raw))
		}
		timeout = time.Duration(seconds) * time.Second
	}
	slog.Info("using Ollama", "model", modelName, "timeout", timeout)
	return model.WithRetry(ollama.New(baseURL, &http.Client{Timeout: timeout})), modelName
}
