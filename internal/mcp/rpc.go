package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

const maxMessageBytes = 32 << 20

type rpcMessage struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  any             `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *RPCError       `json:"error,omitempty"`
}

// RPCError is an error response returned by the MCP server.
type RPCError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *RPCError) Error() string { return fmt.Sprintf("MCP error %d: %s", e.Code, e.Message) }

func marshalRPCMessage(message rpcMessage) ([]byte, error) {
	data, err := json.Marshal(message)
	if err != nil {
		return nil, err
	}
	if len(data) > maxMessageBytes {
		return nil, errors.New("MCP request exceeds 32 MiB")
	}
	return data, nil
}

// serverRequestReply builds an explicit reply for server-initiated JSON-RPC
// requests (this client advertises no sampling, elicitation, or roots).
func serverRequestReply(message rpcMessage) (rpcMessage, bool) {
	if len(message.ID) == 0 || string(message.ID) == "null" {
		return rpcMessage{}, false
	}
	reply := rpcMessage{JSONRPC: "2.0", ID: message.ID}
	if message.Method == "ping" {
		reply.Result = json.RawMessage(`{}`)
	} else {
		reply.Error = &RPCError{Code: -32601, Message: "Client method not supported"}
	}
	return reply, true
}

func sendCancelNotification(notify func(context.Context, string, any) error, id string) {
	go func() {
		cancelCtx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = notify(cancelCtx, "notifications/cancelled", map[string]any{"requestId": json.RawMessage(id), "reason": "client request cancelled"})
	}()
}

func responseResult(message rpcMessage) (json.RawMessage, error) {
	if message.JSONRPC != "2.0" {
		return nil, fmt.Errorf("invalid MCP JSON-RPC version %q", message.JSONRPC)
	}
	if message.Error != nil {
		return nil, message.Error
	}
	if len(message.Result) == 0 {
		return nil, fmt.Errorf("MCP response has no result")
	}
	return message.Result, nil
}
