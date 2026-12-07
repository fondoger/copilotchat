package github

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/fondoger/copilotchat/internal/provider"
)

func TestCopilotModelEndpointKeepsNativeProtocols(t *testing.T) {
	for _, tc := range []struct {
		model, native, want string
	}{
		{"claude-sonnet", "/v1/messages", "/v1/messages"},
		{"gpt-5", "/responses", "/responses"},
		{"gemini-4-neon", "/responses", provider.InteractionsEndpoint},
	} {
		if got := modelEndpoint(tc.model, []string{provider.InteractionsEndpoint, tc.native}); got != tc.want {
			t.Errorf("%s: selected %s, want %s", tc.model, got, tc.want)
		}
	}
}

func TestCopilotInteractionsCatalogAndForward(t *testing.T) {
	const modelID = "gemini-4-neon"
	var advertised atomic.Bool
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-token" {
			t.Error("missing account bearer token")
		}
		switch r.URL.Path {
		case "/copilot_internal/user":
			io.WriteString(w, `{"chat_enabled":true}`)
		case "/models":
			endpoints := `["/chat/completions"]`
			if advertised.Load() {
				endpoints = `["/chat/completions","/interactions"]`
			}
			fmt.Fprintf(w, `{"data":[{"id":%q,"supported_endpoints":%s},{"id":"gpt-4o-mini","supported_endpoints":["/chat/completions"]}]}`, modelID, endpoints)
		case provider.InteractionsEndpoint:
			stream := requests.Add(1) == 1
			wantAccept, wantInitiator := "application/json", "user"
			if stream {
				wantAccept, wantInitiator = "text/event-stream", "agent"
			}
			for name, want := range map[string]string{
				"Content-Type": "application/json", "Accept": wantAccept, "X-GitHub-Api-Version": apiVersion,
				"X-Initiator": wantInitiator, "X-Interaction-Id": "local-conversation", "X-Client-Session-Id": "local-conversation",
				"Anthropic-Beta": "", "OpenAI-Beta": "",
			} {
				if got := r.Header.Get(name); got != want {
					t.Errorf("%s = %q, want %q", name, got, want)
				}
			}
			io.WriteString(w, `{}`)
		default:
			t.Errorf("unexpected request to %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	client := testClient(server)
	ctx := context.Background()
	models, err := client.Models(ctx)
	if err != nil || len(models) != 1 || models[0].ID != "gpt-4o-mini" || models[0].Endpoint != "/chat/completions" {
		t.Fatalf("stale endpoint or wrong non-Gemini model: %+v, %v", models, err)
	}
	if m, err := client.LookupModel(ctx, modelID); err == nil {
		t.Fatalf("routed Gemini without Interactions: %+v", m)
	}
	advertised.Store(true)
	models, err = client.Models(ctx)
	if err != nil || len(models) != 2 || models[0].ID != modelID || models[0].Endpoint != provider.InteractionsEndpoint || !slices.Equal(models[0].Endpoints, []string{provider.InteractionsEndpoint}) {
		t.Fatalf("incorrect Interactions catalog: %+v, %v", models, err)
	}
	for _, stream := range []bool{true, false} {
		body := fmt.Appendf(nil, `{"model":%q,"stream":%t,"store":false,"input":"hello"}`, modelID, stream)
		res, err := client.Forward(ctx, provider.RawRequest{
			Endpoint: provider.InteractionsEndpoint, Stream: stream, AgentInitiated: stream, ConversationID: "local-conversation", Body: body,
			Header: http.Header{"Anthropic-Beta": {"client-beta"}, "Openai-Beta": {"client-beta"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusOK {
			t.Fatalf("unexpected HTTP status %v", res.StatusCode)
		}
	}
}
