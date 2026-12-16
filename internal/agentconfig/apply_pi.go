package agentconfig

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

func piModelsPath(home string) string {
	if dir := strings.TrimSpace(os.Getenv("PI_CODING_AGENT_DIR")); dir != "" {
		return filepath.Join(dir, "models.json")
	}
	return filepath.Join(home, ".pi", "agent", "models.json")
}

func decodePiProviders(doc jsonObject) (jsonObject, error) {
	raw, ok := doc["providers"]
	if !ok || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return jsonObject{}, nil
	}
	providers, err := decodeJSON(raw)
	if err != nil {
		return nil, fmt.Errorf("providers must be a JSON object: %w", err)
	}
	return providers, nil
}

func applyPiAgent(path string, data []byte) (ApplyResult, error) {
	result := ApplyResult{Path: path}
	generated, err := decodeJSON(data)
	if err != nil {
		return result, err
	}
	genProviders, err := decodePiProviders(generated)
	if err != nil {
		return result, fmt.Errorf("parse generated Pi Agent configuration: %w", err)
	}
	managed, ok := genProviders[piProviderID]
	if !ok {
		return result, errors.New("generated Pi Agent configuration is missing copilot-chat provider")
	}
	if _, err := decodeJSON(managed); err != nil {
		return result, fmt.Errorf("parse generated Pi Agent provider: %w", err)
	}
	doc, _, _, err := readJSON(path)
	if err != nil {
		return result, err
	}
	providers, err := decodePiProviders(doc)
	if err != nil {
		return result, fmt.Errorf("parse %s: %w", path, err)
	}
	if _, hasSchema := doc["$schema"]; !hasSchema {
		if schema, ok := generated["$schema"]; ok {
			doc["$schema"] = schema
		}
	}
	providers[piProviderID] = managed
	doc["providers"] = jsonValue(providers)
	return result, writeJSON(path, doc)
}
