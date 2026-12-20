package github

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestClientWebSearchSSE(t *testing.T) {
	var gotAuth, gotAccept, gotTools, gotPath string
	var gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		gotAccept = r.Header.Get("Accept")
		gotTools = r.Header.Get("X-MCP-Tools")
		var req struct {
			Method string `json:"method"`
			Params struct {
				Name      string            `json:"name"`
				Arguments map[string]string `json:"arguments"`
			} `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		if req.Method != "tools/call" || req.Params.Name != "web_search" {
			t.Fatalf("unexpected RPC: %+v", req)
		}
		gotQuery = req.Params.Arguments["query"]
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"content\":[{\"type\":\"text\",\"text\":\"{\\\"search_result_groups\\\":[{\\\"search_result_type\\\":\\\"webResults\\\",\\\"items\\\":[{\\\"title\\\":\\\"Go 1.27\\\",\\\"url\\\":\\\"https://go.dev/blog/go1.27\\\",\\\"snippets\\\":[\\\"Go 1.27 is released\\\"],\\\"last_updated_date\\\":\\\"2026-08-19T00:00:00\\\"}]}],\\\"error_message\\\":null}\"}]}}\n\n"))
	}))
	defer srv.Close()

	client := NewClient("gho_test_token")
	client.baseURL = srv.URL
	client.accountLoaded = true

	items, err := client.WebSearch(context.Background(), "Go 1.27 release date")
	if err != nil {
		t.Fatalf("WebSearch failed: %v", err)
	}
	if gotPath != "/mcp/" {
		t.Fatalf("expected /mcp/, got %q", gotPath)
	}
	if gotAuth != "Bearer gho_test_token" {
		t.Fatalf("unexpected auth header: %q", gotAuth)
	}
	if !strings.Contains(gotAccept, "application/json") || !strings.Contains(gotAccept, "text/event-stream") {
		t.Fatalf("unexpected Accept header: %q", gotAccept)
	}
	if gotTools != "web_search" {
		t.Fatalf("unexpected X-MCP-Tools header: %q", gotTools)
	}
	if gotQuery != "Go 1.27 release date" {
		t.Fatalf("unexpected query: %q", gotQuery)
	}
	if len(items) != 1 || items[0].Title != "Go 1.27" || items[0].URL != "https://go.dev/blog/go1.27" || len(items[0].Snippets) != 1 {
		t.Fatalf("unexpected items: %+v", items)
	}
}

func TestClientWebSearchErrors(t *testing.T) {
	t.Run("rpc-error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":1,\"error\":{\"code\":-32602,\"message\":\"unknown tool\"}}\n\n"))
		}))
		defer srv.Close()

		client := NewClient("gho_test_token")
		client.baseURL = srv.URL
		client.accountLoaded = true
		if _, err := client.WebSearch(context.Background(), "test"); err == nil || !strings.Contains(err.Error(), "unknown tool") {
			t.Fatalf("expected rpc error, got %v", err)
		}
	})

	t.Run("http-504", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "gateway timeout", http.StatusGatewayTimeout)
		}))
		defer srv.Close()

		client := NewClient("gho_test_token")
		client.baseURL = srv.URL
		client.accountLoaded = true
		if _, err := client.WebSearch(context.Background(), "test"); err == nil || !strings.Contains(err.Error(), "504") {
			t.Fatalf("expected 504 error, got %v", err)
		}
	})
}
