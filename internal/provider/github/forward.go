package github

import (
	"context"
	"errors"
	"net/http"

	"github.com/fondoger/copilotchat/internal/provider"
)

func (c *Client) Forward(ctx context.Context, raw provider.RawRequest) (*http.Response, error) {
	if !provider.InferencePath(raw.Endpoint) && raw.Endpoint != provider.InteractionsEndpoint {
		return nil, errors.New("unsupported inference path")
	}
	if err := c.loadAccount(ctx); err != nil {
		return nil, err
	}
	req, err := c.PrepareInference(ctx, provider.Request{ConversationID: raw.ConversationID, Background: raw.AgentInitiated}, provider.Model{Endpoint: raw.Endpoint}, raw.Body, raw.Vision)
	if err != nil {
		return nil, err
	}
	switch raw.Endpoint {
	case provider.InteractionsEndpoint:
		if !raw.Stream {
			req.Header.Set("Accept", "application/json")
		}
	case "/responses/compact", "/responses/input_tokens", "/v1/messages/count_tokens":
		provider.CopyProtocolHeaders(req.Header, raw.Header)
		req.Header.Set("Accept", "application/json")
	default:
		provider.CopyProtocolHeaders(req.Header, raw.Header)
	}
	req.URL.RawQuery = raw.RawQuery
	return c.Do(req)
}
