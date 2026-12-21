package localproxy

import (
	"testing"

	"github.com/fondoger/copilotchat/internal/provider"
)

func TestCodexCatalogSearchCapability(t *testing.T) {
	for _, test := range []struct {
		name  string
		model provider.Model
		want  bool
	}{
		{"opaque-gpt-alias", provider.Model{ID: "GPT-upstream", Endpoint: "/responses", Tools: true}, true},
		{"gpt-5-native", provider.Model{ID: "gpt-5.4", Endpoint: "/responses", Tools: true}, true},
		{"legacy-gpt-4", provider.Model{ID: "gpt-4.1", Endpoint: "/responses", Tools: true}, false},
		{"gpt-oss", provider.Model{ID: "gpt-oss-120b", Endpoint: "/responses", Tools: true}, false},
		{"gpt-public-alias", provider.Model{ID: "grok-4.7", Endpoint: "/responses", Tools: true}, false},
		{"other-responses", provider.Model{ID: "mai-code", Endpoint: "/responses", Tools: true}, false},
		{"messages-tools", provider.Model{ID: "claude", Endpoint: "/v1/messages", Tools: true}, true},
		{"interactions-tools", provider.Model{ID: "gemini-4-neon", Endpoint: "/interactions", Tools: true}, true},
		{"no-tools", provider.Model{ID: "gpt", Endpoint: "/responses"}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			models := []Model{{ID: test.name, Model: test.model}}
			rows := array(parsed(t, string(CodexCatalog(models)))["models"])
			if len(rows) != 1 {
				t.Fatal("routable model missing from catalog", rows)
			}
			row := obj(rows[0])
			if got, exists := row["supports_search_tool"].(bool); !exists || got != test.want {
				t.Fatal("incorrect search capability", row)
			}
			if row["supports_parallel_tool_calls"] != test.model.Tools {
				t.Fatal("ordinary tool capability changed", row)
			}
			gotPatch, hasPatch := row["apply_patch_tool_type"]
			if test.model.Tools {
				if !hasPatch || gotPatch != "freeform" {
					t.Fatal("missing freeform apply_patch capability", row)
				}
			} else if hasPatch {
				t.Fatal("tool-less model must not advertise apply_patch", row)
			}
		})
	}
	models := []Model{
		{ID: "incompatible", Model: provider.Model{ID: "embed", Endpoint: "/embeddings", Tools: true}},
		{ID: "chat-only", Model: provider.Model{ID: "gpt-4o", Endpoint: "/chat/completions", Tools: true}},
	}
	if rows := array(parsed(t, string(CodexCatalog(models)))["models"]); len(rows) != 0 {
		t.Fatal("catalog must exclude unroutable models", rows)
	}
}
