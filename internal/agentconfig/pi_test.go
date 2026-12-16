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

func TestPiAgentModelAPISelectionAndCapabilities(t *testing.T) {
	o := Options{
		Agent:   PiAgent,
		BaseURL: localproxy.BaseURL(39321, "work"),
		Key:     "!my$key",
		Models: []localproxy.Model{
			{
				ID:           "github-copilot/claude-opus-4.6",
				ProviderName: "GitHub Copilot",
				Model: provider.Model{
					ID: "claude-opus-4.6", Name: "Claude Opus 4.6", Endpoint: "/v1/messages",
					ContextWindow: 200000, MaxOutputTokens: 64000, Vision: true,
					AdaptiveThinking: true, ThinkingEfforts: []string{"low", "medium", "high", "max"},
				},
			},
			{
				ID:           "github-copilot/gpt-5.4",
				ProviderName: "GitHub Copilot",
				Model: provider.Model{
					ID: "gpt-5.4", Name: "GPT-5.4", Endpoint: "/responses",
					ContextWindow: 400000, MaxOutputTokens: 128000, Vision: true,
					ThinkingEfforts: []string{"low", "medium", "high", "xhigh"},
				},
			},
			{
				ID:           "github-copilot/gemini-4-neon",
				ProviderName: "GitHub Copilot",
				Model: provider.Model{
					ID: "gemini-4-neon", Name: "Gemini 4 Neon", Endpoint: "/interactions",
					ContextWindow: 1000000, MaxOutputTokens: 65536, Vision: true,
					ThinkingEfforts: []string{"minimal", "low", "medium", "high"},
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
				ID:           "github-copilot/grok-code-fast-1",
				ProviderName: "GitHub Copilot",
				Model: provider.Model{
					ID: "grok-code-fast-1", Name: "Grok Code Fast 1", Endpoint: "/responses",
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
		Schema    string                `json:"$schema"`
		Providers map[string]piProvider `json:"providers"`
	}
	if err := json.Unmarshal([]byte(text), &cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.Schema != piSchemaURL {
		t.Fatalf("$schema = %q, want %q", cfg.Schema, piSchemaURL)
	}
	p, ok := cfg.Providers[piProviderID]
	if !ok || p.Name != piProviderName || p.BaseURL != o.BaseURL || p.APIKey != "$!my$$key" {
		t.Fatalf("unexpected provider: %+v", p)
	}
	if len(p.Models) != 5 {
		t.Fatalf("expected 5 compatible models (excluding embeddings-only), got %d:\n%s", len(p.Models), text)
	}
	byID := map[string]map[string]any{}
	for _, m := range p.Models {
		byID[m["id"].(string)] = m
	}
	wantAPI := map[string]string{
		"github-copilot/claude-opus-4.6":  "anthropic-messages",
		"github-copilot/gpt-5.4":          "openai-responses",
		"github-copilot/gemini-4-neon":    "anthropic-messages",
		"github-copilot/gpt-4o":           "openai-completions",
		"github-copilot/grok-code-fast-1": "openai-responses",
	}
	for id, want := range wantAPI {
		entry := byID[id]
		if entry == nil || entry["api"] != want {
			t.Fatalf("model %s api = %v, want %s", id, entry, want)
		}
	}
	claude := byID["github-copilot/claude-opus-4.6"]
	if claude["name"] != "Claude Opus 4.6 (GitHub Copilot)" || claude["reasoning"] != true ||
		!reflect.DeepEqual(claude["input"], []any{"text", "image"}) ||
		claude["contextWindow"] != float64(200000) || claude["maxTokens"] != float64(64000) {
		t.Fatalf("unexpected claude entry: %+v", claude)
	}
	if !reflect.DeepEqual(claude["thinkingLevelMap"], map[string]any{"minimal": nil, "max": "max"}) {
		t.Fatalf("unexpected claude thinkingLevelMap: %+v", claude["thinkingLevelMap"])
	}
	if !reflect.DeepEqual(claude["compat"], map[string]any{"forceAdaptiveThinking": true}) {
		t.Fatalf("adaptive claude model must set forceAdaptiveThinking: %+v", claude["compat"])
	}
	gpt := byID["github-copilot/gpt-5.4"]
	if !reflect.DeepEqual(gpt["thinkingLevelMap"], map[string]any{"minimal": nil, "xhigh": "xhigh"}) {
		t.Fatalf("unexpected gpt-5.4 thinkingLevelMap: %+v", gpt["thinkingLevelMap"])
	}
	if _, hasCompat := gpt["compat"]; hasCompat {
		t.Fatalf("openai-responses model should not set anthropic compat: %+v", gpt["compat"])
	}
	gemini := byID["github-copilot/gemini-4-neon"]
	if _, hasMap := gemini["thinkingLevelMap"]; hasMap {
		t.Fatalf("default thinking levels should omit redundant thinkingLevelMap: %+v", gemini["thinkingLevelMap"])
	}
	if !reflect.DeepEqual(gemini["compat"], map[string]any{"forceAdaptiveThinking": true}) {
		t.Fatalf("bridged reasoning model on anthropic-messages must set forceAdaptiveThinking: %+v", gemini["compat"])
	}
	gpt4o := byID["github-copilot/gpt-4o"]
	if gpt4o["reasoning"] != false || !reflect.DeepEqual(gpt4o["input"], []any{"text"}) {
		t.Fatalf("unexpected gpt-4o entry: %+v", gpt4o)
	}
	grok := byID["github-copilot/grok-code-fast-1"]
	if _, hasCtx := grok["contextWindow"]; hasCtx {
		t.Fatalf("zero contextWindow must be omitted: %+v", grok)
	}
	if _, hasMax := grok["maxTokens"]; hasMax {
		t.Fatalf("zero maxTokens must be omitted: %+v", grok)
	}
}

func TestPiAgentRejectsEmptyCatalog(t *testing.T) {
	base := localproxy.BaseURL(39321, "default")
	if _, err := Generate(Options{Agent: PiAgent, BaseURL: base, Key: "copilotchat"}); err == nil {
		t.Fatal("empty Pi Agent catalog accepted")
	}
	if _, err := Generate(Options{
		Agent: PiAgent, BaseURL: base, Key: "copilotchat",
		Models: []localproxy.Model{{ID: "github-copilot/embed-only", Model: provider.Model{ID: "embed-only", Endpoint: "/embeddings"}}},
	}); err == nil {
		t.Fatal("unsupported endpoint model accepted")
	}
}

func TestEscapePiLiteral(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"copilotchat", "copilotchat"},
		{"a$b", "a$$b"},
		{"!cmd", "$!cmd"},
		{"!cmd$var", "$!cmd$$var"},
		{"$HOME", "$$HOME"},
		{"a!b", "a!b"},
	} {
		if got := escapePiLiteral(tc.in); got != tc.want {
			t.Errorf("escapePiLiteral(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestApplyPiAgentMergesPreservingOtherProvidersAndIdempotency(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".pi", "agent", "models.json")
	original := `{
  "$schema": "https://custom.invalid/models.schema.json",
  "customTop": 9007199254740993,
  "providers": {
    "ollama": {
      "baseUrl": "http://localhost:11434/v1",
      "api": "openai-completions",
      "apiKey": "ollama",
      "customPrecision": 9007199254740993,
      "models": [{"id": "qwen3-coder"}]
    },
    "copilot-chat": {
      "baseUrl": "http://127.0.0.1:39321/old",
      "apiKey": "old-key",
      "models": [{"id": "old-model", "api": "openai-responses"}]
    }
  }
}`
	fixtureFile(t, path, original)
	generated := generatedApplyConfig(t, PiAgent)
	res, err := applyPiAgent(path, generated)
	if err != nil || res.Path != path || res.BackupPath != "" {
		t.Fatalf("applyPiAgent failed: res=%+v err=%v", res, err)
	}
	first := readFixture(t, path)
	if !bytes.Contains(first, []byte(`9007199254740993`)) || !bytes.Contains(first, []byte(`"https://custom.invalid/models.schema.json"`)) {
		t.Fatalf("unrelated top-level fields or numeric precision lost:\n%s", first)
	}
	var doc struct {
		Providers map[string]map[string]any `json:"providers"`
	}
	if err := json.Unmarshal(first, &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.Providers) != 2 || doc.Providers["ollama"]["baseUrl"] != "http://localhost:11434/v1" ||
		doc.Providers[piProviderID]["baseUrl"] != "http://127.0.0.1:39321/test-profile" {
		t.Fatalf("providers were not merged cleanly: %+v", doc.Providers)
	}
	if _, err := applyPiAgent(path, generated); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(first, readFixture(t, path)) {
		t.Fatalf("repeated Apply changed configuration:\nfirst:\n%s\nsecond:\n%s", first, readFixture(t, path))
	}
}

func TestApplyPiAgentCreatesMissingAndRejectsMalformedProviders(t *testing.T) {
	generated := generatedApplyConfig(t, PiAgent)

	missing := filepath.Join(t.TempDir(), ".pi", "agent", "models.json")
	if _, err := applyPiAgent(missing, generated); err != nil {
		t.Fatal(err)
	}
	doc := fixtureJSON(t, missing)
	if doc["$schema"] == nil || doc["providers"] == nil || doc["lastModifiedBy"] != nil {
		t.Fatalf("unexpected created models.json: %+v", doc)
	}

	nullProviders := filepath.Join(t.TempDir(), "models.json")
	fixtureFile(t, nullProviders, `{"providers":null}`)
	if _, err := applyPiAgent(nullProviders, generated); err != nil {
		t.Fatal(err)
	}

	for _, content := range []string{`{"providers":[]}`, `{"providers":"bad"}`, `{"providers":42}`} {
		path := filepath.Join(t.TempDir(), "models.json")
		fixtureFile(t, path, content)
		if _, err := applyPiAgent(path, generated); err == nil {
			t.Fatalf("malformed file %s accepted", content)
		}
		if string(readFixture(t, path)) != content {
			t.Fatalf("malformed file %s was overwritten", content)
		}
	}
}

func TestPiModelsPathEnvOverride(t *testing.T) {
	home := filepath.Join("home", "user")
	t.Setenv("PI_CODING_AGENT_DIR", "")
	if got, want := piModelsPath(home), filepath.Join(home, ".pi", "agent", "models.json"); got != want {
		t.Fatalf("default path = %q, want %q", got, want)
	}
	custom := filepath.Join("custom", "pi-agent")
	t.Setenv("PI_CODING_AGENT_DIR", custom)
	if got, want := piModelsPath(home), filepath.Join(custom, "models.json"); got != want {
		t.Fatalf("PI_CODING_AGENT_DIR path = %q, want %q", got, want)
	}
}
