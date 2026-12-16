package agentconfig

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/fondoger/copilotchat/internal/localproxy"
	"github.com/fondoger/copilotchat/internal/provider"
)

func TestCopilotCLIModelProtocolSelection(t *testing.T) {
	o := Options{
		Agent:   CopilotCLI,
		BaseURL: localproxy.BaseURL(39321, "work"),
		Key:     "copilotchat",
		Models: []localproxy.Model{
			{
				ID:           "github-copilot/gpt-5.4",
				ProviderName: "GitHub Copilot",
				Model: provider.Model{
					ID: "gpt-5.4", Name: "GPT-5.4", Endpoint: "/responses",
					ContextWindow: 400000, MaxOutputTokens: 128000,
					Vision: true, VisionKnown: true, Tools: true, ToolsKnown: true,
					ThinkingEfforts: []string{"low", "medium", "high", "xhigh", "unsupported"},
				},
			},
			{
				ID:           "github-copilot/gpt-4o",
				ProviderName: "GitHub Copilot",
				Model: provider.Model{
					ID: "gpt-4o", Name: "GPT-4o", Endpoint: "/chat/completions",
					ContextWindow: 128000, MaxOutputTokens: 16384,
				},
			},
			{
				ID:           "github-copilot/o3-mini",
				ProviderName: "GitHub Copilot",
				Model: provider.Model{
					ID: "o3-mini", Name: "o3-mini", Endpoints: []string{"/responses", "/chat/completions"},
				},
			},
			{
				ID:           "github-copilot/claude-sonnet-4.6",
				ProviderName: "GitHub Copilot",
				Model: provider.Model{
					ID: "claude-sonnet-4.6", Name: "Claude Sonnet 4.6", Endpoint: "/v1/messages",
					ContextWindow: 200000, MaxOutputTokens: 64000,
					AdaptiveThinking: true, ThinkingEfforts: []string{"low", "medium", "high"},
				},
			},
			{
				ID:           "github-copilot/gemini-4-neon",
				ProviderName: "GitHub Copilot",
				Model: provider.Model{
					ID: "gemini-4-neon", Name: "Gemini 4 Neon", Endpoint: "/interactions",
					ContextWindow: 1000000, MaxOutputTokens: 65536,
					ThinkingEfforts: []string{"low", "medium", "high"},
				},
			},
			{
				ID:           "github-copilot/grok-code-fast-1",
				ProviderName: "GitHub Copilot",
				Model: provider.Model{
					ID: "grok-code-fast-1", Name: "Grok Code Fast 1", Endpoint: "/responses",
				},
			},
			{
				ID:           "github-copilot/deepseek-chat-only",
				ProviderName: "GitHub Copilot",
				Model: provider.Model{
					ID: "deepseek-chat-only", Name: "DeepSeek Chat Only", Endpoint: "/chat/completions",
				},
			},
			{
				ID:           "github-copilot/embed-only",
				ProviderName: "GitHub Copilot",
				Model: provider.Model{
					ID: "embed-only", Name: "Embed Only", Endpoint: "/embeddings",
				},
			},
		},
	}
	text, err := Generate(o)
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		Providers []copilotCLIProvider `json:"providers"`
		Models    []map[string]any     `json:"models"`
	}
	if err := json.Unmarshal([]byte(text), &cfg); err != nil {
		t.Fatal(err)
	}
	wantProviders := []copilotCLIProvider{
		{Name: copilotCLIOpenAIProvider, Type: "openai", BaseURL: o.BaseURL, APIKey: o.Key, WireAPI: "responses"},
		{Name: copilotCLICompletionsProvider, Type: "openai", BaseURL: o.BaseURL, APIKey: o.Key, WireAPI: "completions"},
		{Name: copilotCLIAnthropicProvider, Type: "anthropic", BaseURL: o.BaseURL, APIKey: o.Key},
	}
	if !reflect.DeepEqual(cfg.Providers, wantProviders) {
		t.Fatalf("providers = %+v, want %+v", cfg.Providers, wantProviders)
	}
	if len(cfg.Models) != 7 {
		t.Fatalf("expected 7 compatible models (excluding embeddings-only), got %d:\n%s", len(cfg.Models), text)
	}
	byID := map[string]map[string]any{}
	for _, m := range cfg.Models {
		byID[m["id"].(string)] = m
	}
	wantProvider := map[string]string{
		"github-copilot/gpt-5.4":            copilotCLIOpenAIProvider,
		"github-copilot/gpt-4o":             copilotCLICompletionsProvider,
		"github-copilot/o3-mini":            copilotCLIOpenAIProvider,
		"github-copilot/claude-sonnet-4.6":  copilotCLIAnthropicProvider,
		"github-copilot/gemini-4-neon":      copilotCLIAnthropicProvider,
		"github-copilot/grok-code-fast-1":   copilotCLIAnthropicProvider,
		"github-copilot/deepseek-chat-only": copilotCLICompletionsProvider,
	}
	for id, want := range wantProvider {
		entry := byID[id]
		if entry == nil || entry["provider"] != want {
			t.Fatalf("model %s provider = %v, want %s", id, entry, want)
		}
	}
	gpt := byID["github-copilot/gpt-5.4"]
	if gpt["modelId"] != "gpt-5.4" || gpt["name"] != "GPT-5.4 (GitHub Copilot)" ||
		gpt["maxContextWindowTokens"] != float64(400000) || gpt["maxOutputTokens"] != float64(128000) || gpt["maxPromptTokens"] != float64(272000) {
		t.Fatalf("unexpected gpt-5.4 entry: %+v", gpt)
	}
	gptSupports := gpt["capabilities"].(map[string]any)["supports"].(map[string]any)
	if gptSupports["vision"] != true || gptSupports["tool_calls"] != true || gptSupports["adaptive_thinking"] != nil ||
		!reflect.DeepEqual(gptSupports["reasoning_effort"], []any{"low", "medium", "high", "xhigh"}) {
		t.Fatalf("unexpected gpt-5.4 supports: %+v", gptSupports)
	}
	geminiSupports := byID["github-copilot/gemini-4-neon"]["capabilities"].(map[string]any)["supports"].(map[string]any)
	if geminiSupports["adaptive_thinking"] != "optional" {
		t.Fatalf("bridged reasoning model on anthropic protocol must advertise adaptive thinking: %+v", geminiSupports)
	}
	if _, hasCaps := byID["github-copilot/grok-code-fast-1"]["capabilities"]; hasCaps {
		t.Fatalf("unknown capabilities should be omitted: %+v", byID["github-copilot/grok-code-fast-1"])
	}
}

func TestCopilotCLIOmitsUnusedProvidersAndRejectsEmptyCatalog(t *testing.T) {
	base := localproxy.BaseURL(39321, "default")
	if _, err := Generate(Options{Agent: CopilotCLI, BaseURL: base, Key: "copilotchat"}); err == nil {
		t.Fatal("empty Copilot CLI catalog accepted")
	}
	if _, err := Generate(Options{
		Agent: CopilotCLI, BaseURL: base, Key: "copilotchat",
		Models: []localproxy.Model{{ID: "github-copilot/embed-only", Model: provider.Model{ID: "embed-only", Endpoint: "/embeddings"}}},
	}); err == nil {
		t.Fatal("unsupported endpoint model accepted")
	}

	text, err := Generate(Options{
		Agent: CopilotCLI, BaseURL: base, Key: "copilotchat",
		Models: []localproxy.Model{{ID: "github-copilot/claude-opus-4.6", Model: provider.Model{ID: "claude-opus-4.6", Endpoint: "/v1/messages"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		Providers []copilotCLIProvider `json:"providers"`
	}
	if err := json.Unmarshal([]byte(text), &cfg); err != nil {
		t.Fatal(err)
	}
	if len(cfg.Providers) != 1 || cfg.Providers[0].Name != copilotCLIAnthropicProvider || cfg.Providers[0].Type != "anthropic" {
		t.Fatalf("unused OpenAI provider was emitted: %+v", cfg.Providers)
	}
}

func TestCopilotCLIOpenAIModelClassification(t *testing.T) {
	for _, id := range []string{
		"gpt-5.4", "gpt-5.3-codex", "gpt-4o", "gpt-4.1", "gpt-oss-120b",
		"o1", "o1-mini", "o3", "o3-mini", "o4-mini",
		"codex-mini-latest", "chatgpt-4o-latest",
		"openai/gpt-5", "openai/custom", "azure/gpt-5.2",
		"openrouter/openai/gpt-4o", "openrouter/openai/custom",
		"azure/openai/gpt-5.2", "azure/us-east/gpt-5.2", "provider/region/o3-mini",
	} {
		if !isOpenAIModel(id) {
			t.Errorf("isOpenAIModel(%q) = false, want true", id)
		}
	}
	for _, id := range []string{
		"", "openai",
		"claude-sonnet-4.6", "claude-opus-4.6", "claude-fable-5-2",
		"gemini-4-neon", "gemini-2.5-pro", "grok-code-fast-1",
		"mai-code-1.1-flash", "deepseek-r1", "opus-4", "o2-custom",
		"openrouter/anthropic/claude-sonnet-4.6", "openrouter/google/gemini-2.5-pro",
	} {
		if isOpenAIModel(id) {
			t.Errorf("isOpenAIModel(%q) = true, want false", id)
		}
	}
}

func TestApplyCopilotCLIMergesPreservingExternalProvidersAndIdempotency(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".copilot", "providers.json")
	original := `{
  "$schema": "https://example.invalid/providers.json",
  "providers": [
    {
      "name": "ollama",
      "type": "openai",
      "baseUrl": "http://127.0.0.1:11434/v1",
      "customCount": 9007199254740993
    },
    {
      "name": "copilot-chat-openai",
      "type": "openai",
      "baseUrl": "http://127.0.0.1:39321/old",
      "apiKey": "old-key"
    },
    {
      "name": "copilot-chat-completions",
      "type": "openai",
      "baseUrl": "http://127.0.0.1:39321/old",
      "apiKey": "old-key"
    }
  ],
  "models": [
    {
      "id": "qwen3-coder",
      "provider": "ollama",
      "metadata": {"adapterId": "ollama"}
    },
    {
      "id": "github-copilot/old-gpt",
      "provider": "copilot-chat-openai"
    },
    {
      "id": "github-copilot/old-gpt-4o",
      "provider": "copilot-chat-completions"
    }
  ]
}`
	fixtureFile(t, path, original)
	generated, err := Generate(Options{
		Agent: CopilotCLI, BaseURL: "http://127.0.0.1:39321/new-profile", Key: "copilotchat",
		Models: []localproxy.Model{
			{ID: "github-copilot/claude-sonnet-4.6", ProviderName: "GitHub Copilot", Model: provider.Model{ID: "claude-sonnet-4.6", Name: "Claude Sonnet 4.6", Endpoint: "/v1/messages"}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	res, err := applyCopilotCLI(path, []byte(generated))
	if err != nil || res.Path != path || res.BackupPath != "" {
		t.Fatalf("applyCopilotCLI failed: res=%+v err=%v", res, err)
	}
	first := readFixture(t, path)
	if !bytes.Contains(first, []byte(`9007199254740993`)) || !bytes.Contains(first, []byte(`"https://example.invalid/providers.json"`)) {
		t.Fatalf("unrelated top-level field or numeric precision lost:\n%s", first)
	}
	var doc struct {
		Providers []map[string]any `json:"providers"`
		Models    []map[string]any `json:"models"`
	}
	if err := json.Unmarshal(first, &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.Providers) != 2 || doc.Providers[0]["name"] != "ollama" || doc.Providers[1]["name"] != copilotCLIAnthropicProvider {
		t.Fatalf("stale managed providers were not replaced cleanly: %+v", doc.Providers)
	}
	if len(doc.Models) != 2 || doc.Models[0]["id"] != "qwen3-coder" || doc.Models[1]["id"] != "github-copilot/claude-sonnet-4.6" {
		t.Fatalf("models were not merged cleanly: %+v", doc.Models)
	}
	if _, err := applyCopilotCLI(path, []byte(generated)); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(first, readFixture(t, path)) {
		t.Fatalf("repeated Apply changed configuration:\nfirst:\n%s\nsecond:\n%s", first, readFixture(t, path))
	}
}

func TestApplyCopilotCLICreatesMissingAndHandlesNullArrays(t *testing.T) {
	generated := generatedApplyConfig(t, CopilotCLI)

	missing := filepath.Join(t.TempDir(), ".copilot", "providers.json")
	if _, err := applyCopilotCLI(missing, generated); err != nil {
		t.Fatal(err)
	}
	doc := fixtureJSON(t, missing)
	if doc["providers"] == nil || doc["models"] == nil || doc["lastModifiedBy"] != nil {
		t.Fatalf("unexpected created providers.json: %+v", doc)
	}

	nullArrays := filepath.Join(t.TempDir(), "providers.json")
	fixtureFile(t, nullArrays, `{"providers":null,"models":null}`)
	if _, err := applyCopilotCLI(nullArrays, generated); err != nil {
		t.Fatal(err)
	}
}

func TestApplyCopilotCLIRejectsMalformedArrays(t *testing.T) {
	generated := generatedApplyConfig(t, CopilotCLI)
	for _, content := range []string{
		`{"providers":{}}`,
		`{"models":"bad"}`,
		`{"providers":["not-an-object"]}`,
		`{"providers":[{"name":123}]}`,
		`{"models":[{"provider":true}]}`,
	} {
		path := filepath.Join(t.TempDir(), "providers.json")
		fixtureFile(t, path, content)
		if _, err := applyCopilotCLI(path, generated); err == nil {
			t.Fatalf("malformed file %s accepted", content)
		}
		if string(readFixture(t, path)) != content {
			t.Fatalf("malformed file %s was overwritten", content)
		}
	}
}

func TestCopilotCLIProvidersPathEnvOverrides(t *testing.T) {
	home := filepath.Join("home", "user")
	t.Setenv("COPILOT_PROVIDERS_CONFIG", "")
	t.Setenv("COPILOT_HOME", "")
	if got, want := copilotCLIProvidersPath(home), filepath.Join(home, ".copilot", "providers.json"); got != want {
		t.Fatalf("default path = %q, want %q", got, want)
	}
	customHome := filepath.Join("custom", "copilot")
	t.Setenv("COPILOT_HOME", customHome)
	if got, want := copilotCLIProvidersPath(home), filepath.Join(customHome, "providers.json"); got != want {
		t.Fatalf("COPILOT_HOME path = %q, want %q", got, want)
	}
	customFile := filepath.Join("explicit", "my-providers.json")
	t.Setenv("COPILOT_PROVIDERS_CONFIG", customFile)
	if got := copilotCLIProvidersPath(home); got != customFile {
		t.Fatalf("COPILOT_PROVIDERS_CONFIG path = %q, want %q", got, customFile)
	}
}
