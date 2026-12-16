package agentconfig

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"github.com/fondoger/copilotchat/internal/localproxy"
	"github.com/fondoger/copilotchat/internal/provider"
)

const PiAgent = "Pi Agent"

const (
	piSchemaURL    = "https://pi.dev/schemas/models.schema.json"
	piProviderID   = "copilot-chat"
	piProviderName = "Copilot Chat"
)

type piModelsConfig struct {
	Schema    string                `json:"$schema"`
	Providers map[string]piProvider `json:"providers"`
}

type piProvider struct {
	Name    string           `json:"name"`
	BaseURL string           `json:"baseUrl"`
	APIKey  string           `json:"apiKey"`
	Models  []map[string]any `json:"models"`
}

func piAPIFor(model provider.Model) (string, bool) {
	if hasEndpoint(model, "/v1/messages") {
		return "anthropic-messages", true
	}
	if hasEndpoint(model, "/responses") {
		return "openai-responses", true
	}
	if hasEndpoint(model, "/interactions") {
		return "anthropic-messages", true
	}
	if hasEndpoint(model, "/chat/completions") {
		return "openai-completions", true
	}
	return "", false
}

// Pi treats $NAME / ${NAME} as env expansion and a leading ! as a shell command;
// $$ and $! represent literal characters.
func escapePiLiteral(value string) string {
	escaped := strings.ReplaceAll(value, "$", "$$")
	if strings.HasPrefix(escaped, "!") {
		escaped = "$" + escaped
	}
	return escaped
}

func generatePiAgent(o Options) (string, error) {
	models := []map[string]any{}
	for _, m := range o.Models {
		api, ok := piAPIFor(m.Model)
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
		models = append(models, piModelEntry(m, id, api))
	}
	if len(models) == 0 {
		return "", errors.New("enable at least one compatible model below for Pi Agent")
	}
	data, err := json.MarshalIndent(piModelsConfig{
		Schema: piSchemaURL,
		Providers: map[string]piProvider{
			piProviderID: {
				Name:    piProviderName,
				BaseURL: o.BaseURL,
				APIKey:  escapePiLiteral(o.Key),
				Models:  models,
			},
		},
	}, "", "  ")
	return string(data) + "\n", err
}

func piModelEntry(m localproxy.Model, id, api string) map[string]any {
	model := m.Model
	entry := map[string]any{
		"id":  id,
		"api": api,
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
	reasoning := model.Reasoning || model.AdaptiveThinking || model.MaxThinkingBudget > 0 || len(model.ThinkingEfforts) > 0
	entry["reasoning"] = reasoning
	input := []string{"text"}
	if model.Vision {
		input = append(input, "image")
	}
	entry["input"] = input
	if model.ContextWindow > 0 {
		entry["contextWindow"] = model.ContextWindow
	}
	if model.MaxOutputTokens > 0 {
		entry["maxTokens"] = model.MaxOutputTokens
	}
	if len(model.ThinkingEfforts) > 0 {
		levelMap := map[string]any{}
		for _, level := range []string{"minimal", "low", "medium", "high"} {
			if !slices.Contains(model.ThinkingEfforts, level) {
				levelMap[level] = nil
			}
		}
		for _, level := range []string{"xhigh", "max"} {
			if slices.Contains(model.ThinkingEfforts, level) {
				levelMap[level] = level
			}
		}
		if len(levelMap) > 0 {
			entry["thinkingLevelMap"] = levelMap
		}
	}
	if api == "anthropic-messages" && (model.AdaptiveThinking || (!hasEndpoint(model, "/v1/messages") && len(model.ThinkingEfforts) > 0)) {
		entry["compat"] = map[string]any{"forceAdaptiveThinking": true}
	}
	return entry
}
