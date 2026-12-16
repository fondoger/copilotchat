package agentconfig

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

func copilotCLIProvidersPath(home string) string {
	if path := strings.TrimSpace(os.Getenv("COPILOT_PROVIDERS_CONFIG")); path != "" {
		return path
	}
	if dir := strings.TrimSpace(os.Getenv("COPILOT_HOME")); dir != "" {
		return filepath.Join(dir, "providers.json")
	}
	return filepath.Join(home, ".copilot", "providers.json")
}

func isManagedCopilotCLIProvider(name string) bool {
	return name == copilotCLIOpenAIProvider || name == copilotCLICompletionsProvider || name == copilotCLIAnthropicProvider
}

func decodeCopilotCLIArray(doc jsonObject, field string) ([]json.RawMessage, error) {
	raw, ok := doc[field]
	if !ok {
		return nil, nil
	}
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, fmt.Errorf("%s must be a JSON array: %w", field, err)
	}
	return items, nil
}

func entryStringField(raw json.RawMessage, field, container string) (string, error) {
	obj, err := decodeJSON(raw)
	if err != nil {
		return "", fmt.Errorf("%s entries must be JSON objects: %w", container, err)
	}
	rawValue, ok := obj[field]
	if !ok {
		return "", nil
	}
	var value string
	if err := json.Unmarshal(rawValue, &value); err != nil {
		return "", fmt.Errorf("%s entry %s must be a string: %w", container, field, err)
	}
	return value, nil
}

func applyCopilotCLI(path string, data []byte) (ApplyResult, error) {
	result := ApplyResult{Path: path}
	generated, err := decodeJSON(data)
	if err != nil {
		return result, err
	}
	genProviders, err := decodeCopilotCLIArray(generated, "providers")
	if err != nil {
		return result, fmt.Errorf("parse generated Copilot CLI configuration: %w", err)
	}
	genModels, err := decodeCopilotCLIArray(generated, "models")
	if err != nil {
		return result, fmt.Errorf("parse generated Copilot CLI configuration: %w", err)
	}
	if len(genProviders) == 0 || len(genModels) == 0 {
		return result, fmt.Errorf("generated Copilot CLI configuration must include providers and models")
	}
	for _, raw := range genProviders {
		if _, err := entryStringField(raw, "name", "providers"); err != nil {
			return result, fmt.Errorf("parse generated Copilot CLI configuration: %w", err)
		}
	}
	for _, raw := range genModels {
		if _, err := entryStringField(raw, "provider", "models"); err != nil {
			return result, fmt.Errorf("parse generated Copilot CLI configuration: %w", err)
		}
	}
	doc, _, _, err := readJSON(path)
	if err != nil {
		return result, err
	}
	existingProviders, err := decodeCopilotCLIArray(doc, "providers")
	if err != nil {
		return result, fmt.Errorf("parse %s: %w", path, err)
	}
	existingModels, err := decodeCopilotCLIArray(doc, "models")
	if err != nil {
		return result, fmt.Errorf("parse %s: %w", path, err)
	}
	mergedProviders := make([]json.RawMessage, 0, len(existingProviders)+len(genProviders))
	for _, raw := range existingProviders {
		name, err := entryStringField(raw, "name", "providers")
		if err != nil {
			return result, fmt.Errorf("parse %s: %w", path, err)
		}
		if !isManagedCopilotCLIProvider(name) {
			mergedProviders = append(mergedProviders, raw)
		}
	}
	mergedProviders = append(mergedProviders, genProviders...)

	mergedModels := make([]json.RawMessage, 0, len(existingModels)+len(genModels))
	for _, raw := range existingModels {
		providerName, err := entryStringField(raw, "provider", "models")
		if err != nil {
			return result, fmt.Errorf("parse %s: %w", path, err)
		}
		if !isManagedCopilotCLIProvider(providerName) {
			mergedModels = append(mergedModels, raw)
		}
	}
	mergedModels = append(mergedModels, genModels...)

	doc["providers"] = jsonValue(mergedProviders)
	doc["models"] = jsonValue(mergedModels)
	return result, writeJSON(path, doc)
}
