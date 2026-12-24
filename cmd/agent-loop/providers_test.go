package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nvcnvn/agent-loop/model"
	"github.com/nvcnvn/agent-loop/observe"
)

func TestAgentsRunOnTheProviderTheyName(t *testing.T) {
	var auth, sent string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = r.Header.Get("Authorization")
		body, _ := io.ReadAll(r.Body)
		sent = string(body)
		if strings.Contains(sent, "slow") {
			<-r.Context().Done()
		}
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"hi"}}],"usage":{"prompt_tokens":1000000}}`))
	}))
	defer srv.Close()
	t.Setenv("CHEAP_KEY", "cheap-key-123456")
	path := filepath.Join(t.TempDir(), "agents.json")
	if err := os.WriteFile(path, []byte(`{
		"providers": {"cheap": {"kind": "openai", "base_url": "`+srv.URL+`", "api_key": "${CHEAP_KEY}", "timeout": "300ms", "price": {"input": 7}, "extra": {"max_tokens": 100}}, "local": {"kind": "ollama", "base_url": "http://localhost:1"}},
		"agents": [{"name": "lead"}, {"name": "worker", "provider": "cheap", "model": "small", "parameters": {"temperature": 0.2}}]
	}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := loadConfig(path)
	redactor, _ := observe.NewRedactor()
	providers, err := openProviders(cfg.Providers, redactor)
	if err != nil || len(providers) != 2 {
		t.Fatal(providers, err)
	}
	def := model.NewMockProvider()
	if err := cfg.useProviders(def, "big", providers); err != nil {
		t.Fatal(err)
	}
	lead, worker := cfg.Agents[0], cfg.Agents[1]
	if lead.Provider != model.Provider(def) || lead.Model != "big" || worker.Model != "small" || worker.Parameters["temperature"] != 0.2 {
		t.Fatalf("%+v %+v", lead, worker)
	}
	resp, err := worker.Provider.Chat(t.Context(), model.ChatRequest{Model: worker.Model})
	if err != nil || resp.Message.Content != "hi" || resp.Usage.CostUnits != 7 || auth != "Bearer cheap-key-123456" {
		t.Fatalf("%+v %v, sent %q", resp, err, auth)
	}
	if !strings.Contains(sent, `"max_tokens":100`) {
		t.Fatalf("sent %s without the provider's extra", sent)
	}
	if got := redactor.Redact("key cheap-key-123456"); strings.Contains(got, "cheap-key-123456") {
		t.Fatal("the provider's key is not redacted")
	}
	if _, err := worker.Provider.Chat(t.Context(), model.ChatRequest{Model: "slow"}); err == nil {
		t.Fatal("a slow call is not timed out")
	}
	cfg.Agents[1].ProviderName = "typo"
	if err := cfg.useProviders(def, "big", providers); err == nil || !strings.Contains(err.Error(), `"typo"`) {
		t.Fatal(err)
	}
}

func TestProviderConfigIsChecked(t *testing.T) {
	redactor, _ := observe.NewRedactor()
	for want, c := range map[string]providerConfig{
		"kind": {BaseURL: "http://x"}, "base_url": {Kind: "openai"}, "negative": {Kind: "ollama", BaseURL: "http://x", Timeout: -1},
		"kind openai": {Kind: "ollama", BaseURL: "http://x", APIKey: "k"},
	} {
		if _, err := openProviders(map[string]providerConfig{"p": c}, redactor); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%+v: %v", c, err)
		}
	}
}
