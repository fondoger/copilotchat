package provider

import "context"

// WebSearchItem is a single result returned by a fallback web search backend.
type WebSearchItem struct {
	Title           string   `json:"title"`
	URL             string   `json:"url"`
	Snippets        []string `json:"snippets,omitempty"`
	LastUpdatedDate string   `json:"last_updated_date,omitempty"`
}

// WebSearcher executes web searches for models that lack native hosted search.
type WebSearcher interface {
	WebSearch(ctx context.Context, query string) ([]WebSearchItem, error)
}
