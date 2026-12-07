package localproxy

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"slices"
)

const interactionsSignaturePrefix = "copilotchat-interactions:"

// The set of declared names determines how history is translated (direct call
// or deferred invocation). A registry change can rewrite signed call steps.
func interactionsReplayScope(tools []any) string {
	if len(tools) == 0 {
		return ""
	}
	names := make([]string, 0, len(tools))
	for _, tool := range tools {
		names = append(names, text(obj(tool)["name"]))
	}
	slices.Sort(names)
	data, _ := json.Marshal(names)
	digest := sha256.Sum256(data)
	return base64.RawStdEncoding.EncodeToString(digest[:])
}

func encodeInteractionsSignature(model, scope, signature string) string {
	if model == "" || signature == "" {
		return ""
	}
	payload := object{"model": model, "signature": signature}
	if scope != "" {
		payload["tool_scope"] = scope
	}
	return encodeZlibEnvelope(interactionsSignaturePrefix, payload)
}

// A native signature belongs to an upstream model, not to its client-facing
// alias. Unrecognized envelopes are foreign history and must not be replayed.
func decodeInteractionsSignature(model, scope, value string) (signature string, matched bool, err error) {
	payload, recognized, err := decodeZlibEnvelope(interactionsSignaturePrefix, "Interactions signature", value)
	if !recognized || err != nil {
		return "", false, err
	}
	signedModel, signature := text(payload["model"]), text(payload["signature"])
	if signedModel == "" || signature == "" {
		return "", false, errors.New("invalid Interactions signature")
	}
	if signedModel != model || text(payload["tool_scope"]) != scope {
		return "", false, nil
	}
	return signature, true, nil
}
