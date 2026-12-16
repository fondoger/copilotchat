package agentconfig

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"github.com/fondoger/copilotchat/internal/localproxy"
	"github.com/fondoger/copilotchat/internal/provider"
)

const CopilotCLI = "GitHub Copilot CLI"

const (
	copilotCLIOpenAIProvider      = "copilot-chat-openai"
	copilotCLICompletionsProvider = "copilot-chat-completions"
	copilotCLIAnthropicProvider   = "copilot-chat-anthropic"
)

var copilotCLIRecognizedEfforts = []string{"none", "minimal", "low", "medium", "high", "xhigh", "max"}

type copilotCLIProvider struct {
	Name    string `json:"name"`
	Type    string `json:"type"`
	BaseURL string `json:"baseUrl"`
	APIKey  string `json:"apiKey"`
	WireAPI string `json:"wireApi,omitempty"`
}

func isOpenAIModel(upstreamID string) bool {
	id := strings.ToLower(strings.TrimSpace(upstreamID))
	if id == "" {
		return false
	}
	parts := strings.Split(id, "/")
	for _, seg := range parts[:len(parts)-1] {
		if seg == "openai" {
			return true
		}
	}
	model := parts[len(parts)-1]
	if model == "gpt" || strings.HasPrefix(model, "gpt-") || strings.HasPrefix(model, "gpt.") {
		return true
	}
	if model == "codex" || strings.HasPrefix(model, "codex-") || strings.HasSuffix(model, "-codex") {
		return true
	}
	if strings.HasPrefix(model, "chatgpt-") {
		return true
	}
	for _, family := range []string{"o1", "o3", "o4"} {
		if model == family || strings.HasPrefix(model, family+"-") || strings.HasPrefix(model, family+".") {
			return true
		}
	}
	return false
}

func copilotCLIProviderFor(model provider.Model) (string, bool) {
	if isOpenAIModel(model.ID) {
		if hasEndpoint(model, "/responses") {
			return copilotCLIOpenAIProvider, true
		}
		if hasEndpoint(model, "/chat/completions") {
			return copilotCLICompletionsProvider, true
		}
		if hasEndpoint(model, "/v1/messages") || hasEndpoint(model, "/interactions") {
			return copilotCLIOpenAIProvider, true
		}
		return "", false
	}
	if hasEndpoint(model, "/v1/messages") || hasEndpoint(model, "/responses") || hasEndpoint(model, "/interactions") {
		return copilotCLIAnthropicProvider, true
	}
	if hasEndpoint(model, "/chat/completions") {
		return copilotCLICompletionsProvider, true
	}
	return "", false
}

type copilotCLIConfig struct {
	Providers []copilotCLIProvider `json:"providers"`
	Models    []map[string]any     `json:"models"`
}

func generateCopilotCLI(o Options) (string, error) {
	used := map[string]bool{}
	models := []map[string]any{}
	for _, m := range o.Models {
		providerName, ok := copilotCLIProviderFor(m.Model)
		if !ok {
			continue
		}
		id := m.ID
		if id == "" {
			id = m.Model.ID
		}
		if id == "" {
			continue
		}
		used[providerName] = true
		models = append(models, copilotCLIModelEntry(m, id, providerName))
	}
	if len(models) == 0 {
		return "", errors.New("enable at least one compatible model below for GitHub Copilot CLI")
	}
	providers := []copilotCLIProvider{}
	if used[copilotCLIOpenAIProvider] {
		providers = append(providers, copilotCLIProvider{
			Name:    copilotCLIOpenAIProvider,
			Type:    "openai",
			BaseURL: o.BaseURL,
			APIKey:  o.Key,
			WireAPI: "responses",
		})
	}
	if used[copilotCLICompletionsProvider] {
		providers = append(providers, copilotCLIProvider{
			Name:    copilotCLICompletionsProvider,
			Type:    "openai",
			BaseURL: o.BaseURL,
			APIKey:  o.Key,
			WireAPI: "completions",
		})
	}
	if used[copilotCLIAnthropicProvider] {
		providers = append(providers, copilotCLIProvider{
			Name:    copilotCLIAnthropicProvider,
			Type:    "anthropic",
			BaseURL: o.BaseURL,
			APIKey:  o.Key,
		})
	}
	data, err := json.MarshalIndent(copilotCLIConfig{
		Providers: providers,
		Models:    models,
	}, "", "  ")
	return string(data) + "\n", err
}

func copilotCLIModelEntry(m localproxy.Model, id, providerName string) map[string]any {
	model := m.Model
	entry := map[string]any{
		"id":       id,
		"provider": providerName,
	}
	if model.ID != "" && model.ID != id {
		entry["modelId"] = model.ID
	}
	label := model.Name
	if label == "" {
		label = model.ID
	}
	if m.ProviderName != "" {
		label += " (" + m.ProviderName + ")"
	}
	if label != "" {
		entry["name"] = label
	}
	if model.ContextWindow > 0 {
		entry["maxContextWindowTokens"] = model.ContextWindow
		promptTokens := model.ContextWindow
		if model.MaxOutputTokens > 0 && model.ContextWindow > model.MaxOutputTokens {
			promptTokens = model.ContextWindow - model.MaxOutputTokens
		}
		entry["maxPromptTokens"] = promptTokens
	}
	if model.MaxOutputTokens > 0 {
		entry["maxOutputTokens"] = model.MaxOutputTokens
	}
	supports := map[string]any{}
	if model.VisionKnown || model.Vision {
		supports["vision"] = model.Vision
	}
	if model.ToolsKnown || model.Tools {
		supports["tool_calls"] = model.Tools
	}
	efforts := []string{}
	for _, effort := range model.ThinkingEfforts {
		if slices.Contains(copilotCLIRecognizedEfforts, effort) && !slices.Contains(efforts, effort) {
			efforts = append(efforts, effort)
		}
	}
	if len(efforts) > 0 {
		supports["reasoning_effort"] = efforts
	}
	if providerName == copilotCLIAnthropicProvider && (model.AdaptiveThinking || (!hasEndpoint(model, "/v1/messages") && len(efforts) > 0)) {
		supports["adaptive_thinking"] = "optional"
	}
	if len(supports) > 0 {
		supports["streaming"] = true
		entry["capabilities"] = map[string]any{"supports": supports}
	}
	return entry
}
