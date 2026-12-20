package github

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/fondoger/copilotchat/internal/appinfo"
	"github.com/fondoger/copilotchat/internal/provider"
	"github.com/fondoger/copilotchat/internal/sse"
)

const (
	mcpWebSearchTimeout  = 45 * time.Second
	mcpWebSearchMaxBytes = 4 << 20
)

var _ provider.WebSearcher = (*Client)(nil)

// WebSearch invokes the GitHub Copilot remote MCP server's stateless web_search tool.
func (c *Client) WebSearch(ctx context.Context, query string) ([]provider.WebSearchItem, error) {
	query = strings.TrimSpace(query)
	if query == "" {
		return nil, errors.New("web search query must not be empty")
	}
	if err := c.loadAccount(ctx); err != nil {
		return nil, err
	}
	token, base := c.credentials()
	if token == "" {
		return nil, errors.New("connect GitHub Copilot in Providers settings first")
	}
	searchCtx, cancel := context.WithTimeout(ctx, mcpWebSearchTimeout)
	defer cancel()

	payload, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "web_search",
			"arguments": map[string]any{
				"query": query,
			},
		},
	})
	if err != nil {
		return nil, fmt.Errorf("encode MCP web_search request: %w", err)
	}

	endpoint := strings.TrimRight(base, "/") + "/mcp/"
	req, err := http.NewRequestWithContext(searchCtx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("X-MCP-Tools", "web_search")
	req.Header.Set("User-Agent", appinfo.UserAgent())

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("GitHub MCP web_search request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		trimmed := strings.TrimSpace(string(msg))
		if trimmed != "" {
			return nil, fmt.Errorf("GitHub MCP web_search failed (%d): %s", resp.StatusCode, trimmed)
		}
		return nil, fmt.Errorf("GitHub MCP web_search failed (%d)", resp.StatusCode)
	}

	var rawRPC []byte
	contentType := strings.ToLower(resp.Header.Get("Content-Type"))
	if strings.Contains(contentType, "text/event-stream") {
		err := sse.Read(resp.Body, mcpWebSearchMaxBytes, func(_, data string) error {
			trimmed := strings.TrimSpace(data)
			if trimmed != "" && len(rawRPC) == 0 {
				rawRPC = []byte(trimmed)
			}
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("read GitHub MCP web_search stream: %w", err)
		}
		if len(rawRPC) == 0 {
			return nil, errors.New("GitHub MCP web_search returned an empty stream")
		}
	} else {
		rawRPC, err = io.ReadAll(io.LimitReader(resp.Body, mcpWebSearchMaxBytes+1))
		if err != nil {
			return nil, fmt.Errorf("read GitHub MCP web_search response: %w", err)
		}
		if len(rawRPC) > mcpWebSearchMaxBytes {
			return nil, errors.New("GitHub MCP web_search response exceeded size limit")
		}
	}

	return parseMCPWebSearchRPC(rawRPC)
}

func parseMCPWebSearchRPC(raw []byte) ([]provider.WebSearchItem, error) {
	var rpc struct {
		Error *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
		Result *struct {
			IsError bool `json:"isError"`
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	if err := json.Unmarshal(raw, &rpc); err != nil {
		return nil, fmt.Errorf("decode GitHub MCP web_search JSON-RPC: %w", err)
	}
	if rpc.Error != nil {
		return nil, fmt.Errorf("GitHub MCP web_search error (%d): %s", rpc.Error.Code, rpc.Error.Message)
	}
	if rpc.Result == nil {
		return nil, errors.New("GitHub MCP web_search returned no result")
	}

	var texts []string
	for _, block := range rpc.Result.Content {
		if block.Type == "text" && strings.TrimSpace(block.Text) != "" {
			texts = append(texts, block.Text)
		}
	}
	combined := strings.TrimSpace(strings.Join(texts, "\n"))
	if rpc.Result.IsError {
		if combined == "" {
			combined = "unknown tool error"
		}
		return nil, fmt.Errorf("GitHub MCP web_search tool error: %s", combined)
	}
	if combined == "" {
		return nil, nil
	}

	var parsed struct {
		SearchResultGroups []struct {
			Items []struct {
				Title           string   `json:"title"`
				URL             string   `json:"url"`
				Snippets        []string `json:"snippets"`
				LastUpdatedDate string   `json:"last_updated_date"`
			} `json:"items"`
		} `json:"search_result_groups"`
		ErrorMessage string `json:"error_message"`
	}
	if err := json.Unmarshal([]byte(combined), &parsed); err != nil {
		// Graceful fallback if the remote MCP server returns plain text instead of structured JSON.
		return []provider.WebSearchItem{{Snippets: []string{combined}}}, nil
	}
	if strings.TrimSpace(parsed.ErrorMessage) != "" {
		return nil, fmt.Errorf("GitHub MCP web_search error: %s", parsed.ErrorMessage)
	}
	items := []provider.WebSearchItem{}
	for _, group := range parsed.SearchResultGroups {
		for _, item := range group.Items {
			items = append(items, provider.WebSearchItem{
				Title:           item.Title,
				URL:             item.URL,
				Snippets:        item.Snippets,
				LastUpdatedDate: item.LastUpdatedDate,
			})
		}
	}
	return items, nil
}
