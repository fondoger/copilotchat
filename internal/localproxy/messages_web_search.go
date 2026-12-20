package localproxy

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/fondoger/copilotchat/internal/provider"
)

type messagesWebSearchPrep struct {
	active        bool
	syntheticName string
	forcedSearch  bool
	maxRounds     int
	body          []byte
	src           object
}

// prepareMessagesWebSearchFallback inspects a /v1/messages request for a model
// without native hosted search. When an Anthropic web_search_* tool is declared,
// it replaces it with a collision-free synthetic function tool so the gateway
// can run searches via provider.WebSearcher and emit standard Anthropic
// server_tool_use + web_search_tool_result blocks.
func prepareMessagesWebSearchFallback(body []byte) (messagesWebSearchPrep, error) {
	src, err := decodeObject(body)
	if err != nil {
		return messagesWebSearchPrep{}, err
	}

	historyChanged := stripFallbackMessagesWebSearchHistory(src)

	tools := array(src["tools"])
	hasWebSearch := false
	maxRounds := maxWebSearchRounds
	usedNames := map[string]bool{}
	for _, raw := range tools {
		tool := obj(raw)
		if strings.HasPrefix(text(tool["type"]), "web_search_") {
			hasWebSearch = true
			if limit := number(tool["max_uses"]); limit > 0 {
				maxRounds = min(maxRounds, limit)
			}
			continue
		}
		if name := text(tool["name"]); name != "" {
			usedNames[name] = true
		}
	}

	if !hasWebSearch {
		if !historyChanged {
			return messagesWebSearchPrep{active: false, body: body}, nil
		}
		updated, err := json.Marshal(src)
		if err != nil {
			return messagesWebSearchPrep{}, err
		}
		return messagesWebSearchPrep{active: false, body: updated}, nil
	}

	syntheticName := defaultWebSearchToolName
	for i := 2; usedNames[syntheticName]; i++ {
		syntheticName = fmt.Sprintf("%s_%d", defaultWebSearchToolName, i)
	}

	syntheticTool := object{
		"name":        syntheticName,
		"description": "Search the web for up-to-date information, documentation, recent events, or verifiable facts. Returns web search results with titles, URLs, and snippets. Call this tool by itself when you need web search results.",
		"input_schema": object{
			"type": "object",
			"properties": object{
				"query": object{
					"type":        "string",
					"description": "A clear, specific natural-language question or search query to look up on the web.",
				},
			},
			"required":             []any{"query"},
			"additionalProperties": false,
		},
	}

	rewrittenTools := make([]any, 0, len(tools))
	injected := false
	for _, raw := range tools {
		tool := obj(raw)
		if strings.HasPrefix(text(tool["type"]), "web_search_") {
			if !injected {
				if cc, ok := tool["cache_control"]; ok && cc != nil {
					syntheticTool["cache_control"] = cc
				}
				rewrittenTools = append(rewrittenTools, syntheticTool)
				injected = true
			}
			continue
		}
		rewrittenTools = append(rewrittenTools, raw)
	}
	src["tools"] = rewrittenTools

	forcedSearch := rewriteMessagesWebSearchToolChoice(src, syntheticName)

	updated, err := json.Marshal(src)
	if err != nil {
		return messagesWebSearchPrep{}, err
	}
	return messagesWebSearchPrep{
		active:        true,
		syntheticName: syntheticName,
		forcedSearch:  forcedSearch,
		maxRounds:     maxRounds,
		body:          updated,
		src:           src,
	}, nil
}

// stripFallbackMessagesWebSearchHistory removes server_tool_use and
// web_search_tool_result blocks from assistant messages so follow-up turns on
// fallback-search models replay cleanly across /interactions and /v1/messages.
func stripFallbackMessagesWebSearchHistory(src object) bool {
	messages := array(src["messages"])
	if len(messages) == 0 {
		return false
	}
	changed := false
	keptMessages := make([]any, 0, len(messages))
	for _, rawMsg := range messages {
		msg := obj(rawMsg)
		if text(msg["role"]) != "assistant" {
			keptMessages = append(keptMessages, rawMsg)
			continue
		}
		blocks := array(msg["content"])
		if blocks == nil {
			keptMessages = append(keptMessages, rawMsg)
			continue
		}
		filtered := make([]any, 0, len(blocks))
		msgChanged := false
		for _, rawBlock := range blocks {
			block := obj(rawBlock)
			kind := text(block["type"])
			if (kind == "server_tool_use" && text(block["name"]) == "web_search") || kind == "web_search_tool_result" {
				msgChanged = true
				changed = true
				continue
			}
			filtered = append(filtered, rawBlock)
		}
		if msgChanged {
			if len(filtered) == 0 {
				continue
			}
			msg["content"] = filtered
		}
		keptMessages = append(keptMessages, msg)
	}
	if changed {
		src["messages"] = keptMessages
	}
	return changed
}

func rewriteMessagesWebSearchToolChoice(src object, syntheticName string) bool {
	choice := obj(src["tool_choice"])
	if choice == nil {
		return false
	}
	switch text(choice["type"]) {
	case "any":
		return true
	case "tool":
		if text(choice["name"]) == "web_search" {
			choice["name"] = syntheticName
			return true
		}
	}
	return false
}

func removeMessagesSyntheticTool(src object, syntheticName string) {
	tools := array(src["tools"])
	filtered := make([]any, 0, len(tools))
	for _, raw := range tools {
		if text(obj(raw)["name"]) == syntheticName {
			continue
		}
		filtered = append(filtered, raw)
	}
	if len(filtered) == 0 {
		// Keep src["tools"] intact so native /v1/messages accepts prior tool_use/tool_result history.
		src["tool_choice"] = object{"type": "none"}
		return
	}
	src["tools"] = filtered
	if c := obj(src["tool_choice"]); c != nil && text(c["type"]) == "tool" && text(c["name"]) == syntheticName {
		src["tool_choice"] = object{"type": "auto"}
	}
}

type messagesUsageTotals struct {
	inputTokens         int
	outputTokens        int
	cacheCreationTokens int
	cacheReadTokens     int
}

func (u *messagesUsageTotals) add(usage object) {
	if usage == nil {
		return
	}
	u.inputTokens += max(0, number(usage["input_tokens"]))
	u.outputTokens += max(0, number(usage["output_tokens"]))
	u.cacheCreationTokens += max(0, number(usage["cache_creation_input_tokens"]))
	u.cacheReadTokens += max(0, number(usage["cache_read_input_tokens"]))
}

func (u messagesUsageTotals) toObject(searchRequests int) object {
	out := object{
		"input_tokens":                u.inputTokens,
		"output_tokens":               u.outputTokens,
		"cache_creation_input_tokens": u.cacheCreationTokens,
		"cache_read_input_tokens":     u.cacheReadTokens,
	}
	if searchRequests > 0 {
		out["server_tool_use"] = object{"web_search_requests": searchRequests}
	}
	return out
}

func anthropicWebSearchResultBlock(srvToolID string, items []provider.WebSearchItem, err error) object {
	if err != nil {
		return object{
			"type":        "web_search_tool_result",
			"tool_use_id": srvToolID,
			"content": object{
				"type":       "web_search_tool_result_error",
				"error_code": "unavailable",
			},
		}
	}
	limit := min(len(items), maxWebSearchResultItems)
	results := make([]any, 0, limit)
	for _, item := range items[:limit] {
		entry := object{
			"type":              "web_search_result",
			"url":               item.URL,
			"title":             item.Title,
			"encrypted_content": "",
		}
		if item.LastUpdatedDate != "" {
			entry["page_age"] = item.LastUpdatedDate
		}
		results = append(results, entry)
	}
	return object{
		"type":        "web_search_tool_result",
		"tool_use_id": srvToolID,
		"content":     results,
	}
}

func ensureToolUseID(block object) string {
	id := text(block["id"])
	if id == "" {
		id = "toolu_" + provider.RequestID()
		block["id"] = id
	}
	return id
}

func extractMessagesSearchQuery(block object) string {
	input := obj(block["input"])
	if q := strings.TrimSpace(text(input["query"])); q != "" {
		return q
	}
	return strings.TrimSpace(text(input["q"]))
}

type messagesWebSearchState struct {
	w              http.ResponseWriter
	call           apiCall
	prep           messagesWebSearchPrep
	searcher       provider.WebSearcher
	clientContent  []any
	totals         messagesUsageTotals
	searchRequests int
	msgID          string
	started        bool
	nextIndex      int
}

func (st *messagesWebSearchState) ensureStarted() error {
	if st.started {
		return nil
	}
	if st.msgID == "" {
		st.msgID = "msg_" + provider.RequestID()
	}
	st.started = true
	return writeSSEEvent(st.w, "message_start", anthropicMessageStart(st.msgID, st.call.envelopeModel, nil))
}

func (st *messagesWebSearchState) emitCompleteBlock(block object) error {
	if err := st.ensureStarted(); err != nil {
		return err
	}
	idx := st.nextIndex
	st.nextIndex++
	kind := text(block["type"])
	switch kind {
	case "text":
		if err := writeSSEEvent(st.w, "content_block_start", object{"index": idx, "content_block": object{"type": "text", "text": ""}}); err != nil {
			return err
		}
		if s := text(block["text"]); s != "" {
			if err := writeSSEEvent(st.w, "content_block_delta", object{"index": idx, "delta": object{"type": "text_delta", "text": s}}); err != nil {
				return err
			}
		}
		return writeSSEEvent(st.w, "content_block_stop", object{"index": idx})
	case "thinking":
		if err := writeSSEEvent(st.w, "content_block_start", object{"index": idx, "content_block": object{"type": "thinking", "thinking": ""}}); err != nil {
			return err
		}
		if s := text(block["thinking"]); s != "" {
			if err := writeSSEEvent(st.w, "content_block_delta", object{"index": idx, "delta": object{"type": "thinking_delta", "thinking": s}}); err != nil {
				return err
			}
		}
		if sig := text(block["signature"]); sig != "" {
			if err := writeSSEEvent(st.w, "content_block_delta", object{"index": idx, "delta": object{"type": "signature_delta", "signature": sig}}); err != nil {
				return err
			}
		}
		return writeSSEEvent(st.w, "content_block_stop", object{"index": idx})
	case "tool_use", "server_tool_use":
		startBlock := object{"type": kind, "id": block["id"], "name": block["name"], "input": object{}}
		if err := writeSSEEvent(st.w, "content_block_start", object{"index": idx, "content_block": startBlock}); err != nil {
			return err
		}
		encoded, _ := json.Marshal(block["input"])
		if len(encoded) > 0 && string(encoded) != "{}" {
			if err := writeSSEEvent(st.w, "content_block_delta", object{"index": idx, "delta": object{"type": "input_json_delta", "partial_json": string(encoded)}}); err != nil {
				return err
			}
		}
		return writeSSEEvent(st.w, "content_block_stop", object{"index": idx})
	default:
		if err := writeSSEEvent(st.w, "content_block_start", object{"index": idx, "content_block": block}); err != nil {
			return err
		}
		return writeSSEEvent(st.w, "content_block_stop", object{"index": idx})
	}
}

func (s *Server) serveMessagesWebSearchFallback(w http.ResponseWriter, call apiCall, prep messagesWebSearchPrep, searcher provider.WebSearcher) {
	w.Header().Set("Cache-Control", "no-store")
	state := &messagesWebSearchState{
		w:             w,
		call:          call,
		prep:          prep,
		searcher:      searcher,
		clientContent: []any{},
	}

	for round := 0; round <= prep.maxRounds; round++ {
		if round == prep.maxRounds {
			removeMessagesSyntheticTool(state.prep.src, state.prep.syntheticName)
		}
		roundBody, err := json.Marshal(state.prep.src)
		if err != nil {
			failMessagesFallback(w, state, http.StatusInternalServerError, "Failed to encode fallback search request.")
			return
		}
		roundCall := call
		if round > 0 {
			roundCall.agent = true
		}

		var done bool
		if !call.stream {
			done = s.runNonStreamingMessagesSearchRound(state, round, roundCall, roundBody)
		} else {
			done = s.runStreamingMessagesSearchRound(state, round, roundCall, roundBody)
		}
		if done {
			return
		}
	}

	failMessagesFallback(w, state, http.StatusBadGateway, "Model exceeded maximum fallback web search rounds.")
}

func (s *Server) runNonStreamingMessagesSearchRound(st *messagesWebSearchState, round int, roundCall apiCall, roundBody []byte) bool {
	rec := newResponseRecorder()
	s.executeSingleMessagesRound(rec, roundCall, roundBody, false)
	if rec.status >= 400 {
		if round == 0 {
			rec.writeTo(st.w)
			return true
		}
		apiError(st.w, rec.status, extractBufferedError(rec.status, rec.body.Bytes()))
		return true
	}
	msgObj, err := decodeObject(rec.body.Bytes())
	if err != nil {
		apiError(st.w, http.StatusBadGateway, "Upstream returned invalid Messages JSON.")
		return true
	}
	if st.msgID == "" {
		st.msgID = text(msgObj["id"])
	}
	st.totals.add(obj(msgObj["usage"]))
	rawContent := array(msgObj["content"])

	var searchCalls []searchCallRequest
	for _, raw := range rawContent {
		block := obj(raw)
		if text(block["type"]) == "tool_use" && text(block["name"]) == st.prep.syntheticName {
			callID := ensureToolUseID(block)
			searchCalls = append(searchCalls, searchCallRequest{
				callID: callID,
				wsID:   "srvtoolu_" + callID,
				query:  extractMessagesSearchQuery(block),
			})
		}
	}

	if len(searchCalls) == 0 {
		st.clientContent = append(st.clientContent, rawContent...)
		if st.msgID != "" {
			msgObj["id"] = st.msgID
		}
		msgObj["content"] = st.clientContent
		msgObj["usage"] = st.totals.toObject(st.searchRequests)
		writeJSON(st.w, msgObj)
		return true
	}
	if round == st.prep.maxRounds {
		return false
	}

	outcomes := executeWebSearches(st.call.ctx, st.searcher, searchCalls)
	st.searchRequests += len(outcomes)
	outcomeByCallID := make(map[string]searchCallOutcome, len(outcomes))
	for _, out := range outcomes {
		outcomeByCallID[out.req.callID] = out
	}

	for _, raw := range rawContent {
		block := obj(raw)
		if text(block["type"]) == "tool_use" {
			if text(block["name"]) == st.prep.syntheticName {
				out := outcomeByCallID[text(block["id"])]
				st.clientContent = append(st.clientContent,
					object{
						"type":  "server_tool_use",
						"id":    out.req.wsID,
						"name":  "web_search",
						"input": object{"query": out.req.query},
					},
					anthropicWebSearchResultBlock(out.req.wsID, out.items, out.err),
				)
			}
			continue
		}
		st.clientContent = append(st.clientContent, block)
	}

	appendMessagesContinuation(st.prep.src, rawContent, st.prep.syntheticName, outcomeByCallID)
	if st.prep.forcedSearch {
		st.prep.src["tool_choice"] = object{"type": "auto"}
	}
	return false
}

func (s *Server) runStreamingMessagesSearchRound(st *messagesWebSearchState, round int, roundCall apiCall, roundBody []byte) bool {
	interceptor := newMessagesSSERoundInterceptor(st, st.prep.syntheticName, round == 0)
	s.executeSingleMessagesRound(interceptor, roundCall, roundBody, true)
	interceptor.flushPending()

	if interceptor.status >= 400 {
		if round == 0 && !st.started {
			interceptor.writeErrorTo(st.w)
			return true
		}
		failMessagesFallback(st.w, st, interceptor.status, extractBufferedError(interceptor.status, interceptor.errBody.Bytes()))
		return true
	}
	if interceptor.roundErr != nil {
		failMessagesFallback(st.w, st, http.StatusBadGateway, interceptor.roundErr.Error())
		return true
	}
	if !interceptor.completed {
		failMessagesFallback(st.w, st, http.StatusBadGateway, "Upstream stream ended before message_stop")
		return true
	}
	st.totals.add(interceptor.usage)

	if len(interceptor.searchCalls) == 0 {
		if err := st.ensureStarted(); err != nil {
			return true
		}
		for _, block := range interceptor.deferredBlocks {
			if err := st.emitCompleteBlock(block); err != nil {
				return true
			}
		}
		stopReason := interceptor.stopReason
		if stopReason == "" {
			stopReason = "end_turn"
		}
		if err := writeSSEEvent(st.w, "message_delta", anthropicMessageDelta(stopReason, st.totals.toObject(st.searchRequests))); err != nil {
			return true
		}
		_ = writeSSEEvent(st.w, "message_stop", object{})
		return true
	}
	if round == st.prep.maxRounds {
		return false
	}

	if err := st.ensureStarted(); err != nil {
		return true
	}
	for _, block := range interceptor.deferredBlocks {
		if text(block["type"]) != "tool_use" {
			if err := st.emitCompleteBlock(block); err != nil {
				return true
			}
		}
	}

	calls := make([]searchCallRequest, 0, len(interceptor.searchCalls))
	for _, block := range interceptor.searchCalls {
		callID := ensureToolUseID(block)
		srvID := "srvtoolu_" + callID
		query := extractMessagesSearchQuery(block)
		if err := st.emitCompleteBlock(object{
			"type":  "server_tool_use",
			"id":    srvID,
			"name":  "web_search",
			"input": object{"query": query},
		}); err != nil {
			return true
		}
		calls = append(calls, searchCallRequest{
			callID: callID,
			wsID:   srvID,
			query:  query,
		})
	}

	outcomes := executeWebSearches(st.call.ctx, st.searcher, calls)
	st.searchRequests += len(outcomes)
	outcomeByCallID := make(map[string]searchCallOutcome, len(outcomes))
	for _, out := range outcomes {
		outcomeByCallID[out.req.callID] = out
		if err := st.emitCompleteBlock(anthropicWebSearchResultBlock(out.req.wsID, out.items, out.err)); err != nil {
			return true
		}
	}

	appendMessagesContinuation(st.prep.src, interceptor.rawContent, st.prep.syntheticName, outcomeByCallID)
	if st.prep.forcedSearch {
		st.prep.src["tool_choice"] = object{"type": "auto"}
	}
	return false
}

func appendMessagesContinuation(src object, rawContent []any, syntheticName string, outcomeByCallID map[string]searchCallOutcome) {
	messages := array(src["messages"])
	messages = append(messages, object{"role": "assistant", "content": rawContent})
	results := []any{}
	for _, raw := range rawContent {
		block := obj(raw)
		if text(block["type"]) != "tool_use" {
			continue
		}
		callID := text(block["id"])
		if callID == "" {
			continue
		}
		if text(block["name"]) == syntheticName {
			out := outcomeByCallID[callID]
			results = append(results, object{
				"type":        "tool_result",
				"tool_use_id": callID,
				"content":     formatWebSearchToolOutput(out.req.query, out.items, out.err),
			})
			continue
		}
		results = append(results, object{
			"type":        "tool_result",
			"tool_use_id": callID,
			"is_error":    true,
			"content":     `{"error":"Tool execution was deferred while web_search completed. Please call this tool again if still needed."}`,
		})
	}
	messages = append(messages, object{"role": "user", "content": results})
	src["messages"] = messages
}

func failMessagesFallback(w http.ResponseWriter, st *messagesWebSearchState, status int, message string) {
	if st.call.stream && st.started {
		_ = writeSSEEvent(w, "error", object{"error": object{"type": "api_error", "message": message}})
		return
	}
	apiError(w, status, message)
}

type messagesBlockKind int

const (
	msgBlockPassthrough messagesBlockKind = iota
	msgBlockSearchCall
	msgBlockClientTool
)

type capturedMessagesBlock struct {
	kind        messagesBlockKind
	globalIndex int
	block       object
	text        strings.Builder
	thinking    strings.Builder
	signature   strings.Builder
	partialJSON strings.Builder
}

func (b *capturedMessagesBlock) finalize() object {
	out := object{}
	for k, v := range b.block {
		out[k] = v
	}
	switch text(out["type"]) {
	case "text":
		if b.text.Len() > 0 {
			out["text"] = text(out["text"]) + b.text.String()
		}
	case "thinking":
		if b.thinking.Len() > 0 {
			out["thinking"] = text(out["thinking"]) + b.thinking.String()
		}
		if b.signature.Len() > 0 {
			out["signature"] = text(out["signature"]) + b.signature.String()
		}
	case "tool_use":
		if raw := strings.TrimSpace(b.partialJSON.String()); raw != "" {
			if parsed, err := decodeObject([]byte(raw)); err == nil {
				out["input"] = parsed
			}
		}
		if out["input"] == nil {
			out["input"] = object{}
		}
	}
	return out
}

type messagesSSERoundInterceptor struct {
	state         *messagesWebSearchState
	syntheticName string
	firstRound    bool

	header      http.Header
	status      int
	wroteHeader bool
	isSSE       bool

	buf          bytes.Buffer
	errBody      bytes.Buffer
	blocks       map[int]*capturedMessagesBlock
	deferOrdered bool

	rawContent     []any
	searchCalls    []object
	deferredBlocks []object

	completed  bool
	stopReason string
	usage      object
	roundErr   error
}

func newMessagesSSERoundInterceptor(state *messagesWebSearchState, syntheticName string, firstRound bool) *messagesSSERoundInterceptor {
	return &messagesSSERoundInterceptor{
		state:         state,
		syntheticName: syntheticName,
		firstRound:    firstRound,
		header:        make(http.Header),
		status:        http.StatusOK,
		blocks:        map[int]*capturedMessagesBlock{},
	}
}

func (s *messagesSSERoundInterceptor) Header() http.Header { return s.header }

func (s *messagesSSERoundInterceptor) WriteHeader(code int) {
	if s.wroteHeader {
		return
	}
	s.wroteHeader = true
	s.status = code
	s.isSSE = strings.Contains(strings.ToLower(s.header.Get("Content-Type")), "text/event-stream")
}

func (s *messagesSSERoundInterceptor) Flush() {}

func (s *messagesSSERoundInterceptor) Write(p []byte) (int, error) {
	if !s.wroteHeader {
		s.WriteHeader(http.StatusOK)
	}
	if s.status >= 400 || !s.isSSE {
		return s.errBody.Write(p)
	}
	s.buf.Write(p)
	s.drainFrames()
	return len(p), nil
}

func (s *messagesSSERoundInterceptor) writeErrorTo(w http.ResponseWriter) {
	for k, vals := range s.header {
		w.Header()[k] = slices.Clone(vals)
	}
	w.WriteHeader(s.status)
	_, _ = w.Write(s.errBody.Bytes())
}

func (s *messagesSSERoundInterceptor) flushPending() {
	if s.status < 400 && !s.isSSE && s.errBody.Len() > 0 {
		msgObj, err := decodeObject(s.errBody.Bytes())
		if err != nil {
			s.roundErr = errors.New("Upstream returned invalid Messages JSON")
			return
		}
		if s.state.msgID == "" {
			s.state.msgID = text(msgObj["id"])
		}
		s.usage = obj(msgObj["usage"])
		s.stopReason = text(msgObj["stop_reason"])
		for _, raw := range array(msgObj["content"]) {
			block := obj(raw)
			s.rawContent = append(s.rawContent, block)
			if text(block["type"]) == "tool_use" {
				if text(block["name"]) == s.syntheticName {
					s.searchCalls = append(s.searchCalls, block)
				} else {
					s.deferOrdered = true
					s.deferredBlocks = append(s.deferredBlocks, block)
				}
				continue
			}
			if s.deferOrdered {
				s.deferredBlocks = append(s.deferredBlocks, block)
				continue
			}
			if err := s.state.emitCompleteBlock(block); err != nil {
				s.roundErr = err
				return
			}
		}
		s.completed = true
		return
	}
	if s.buf.Len() > 0 {
		s.processFrame(s.buf.Bytes())
		s.buf.Reset()
	}
}

func (s *messagesSSERoundInterceptor) drainFrames() {
	for {
		data := s.buf.Bytes()
		idx, sepLen := findSSEFrameSeparator(data)
		if idx < 0 {
			return
		}
		frame := append([]byte(nil), data[:idx]...)
		s.buf.Next(idx + sepLen)
		s.processFrame(frame)
	}
}

func (s *messagesSSERoundInterceptor) processFrame(frame []byte) {
	if s.roundErr != nil {
		return
	}
	var dataLines []string
	for _, rawLine := range bytes.Split(frame, []byte("\n")) {
		line := strings.TrimSuffix(string(rawLine), "\r")
		if strings.HasPrefix(line, "data:") {
			dataLines = append(dataLines, strings.TrimSpace(strings.TrimPrefix(line, "data:")))
		}
	}
	if len(dataLines) == 0 {
		return
	}
	payload := strings.TrimSpace(strings.Join(dataLines, "\n"))
	if payload == "" || payload == "[DONE]" {
		return
	}
	ev, err := decodeObject([]byte(payload))
	if err != nil {
		s.roundErr = fmt.Errorf("invalid Messages SSE JSON: %w", err)
		return
	}
	s.handleEvent(ev)
}

func (s *messagesSSERoundInterceptor) mergeUsage(u object) {
	if u == nil {
		return
	}
	if s.usage == nil {
		s.usage = object{}
	}
	for _, key := range []string{"input_tokens", "output_tokens", "cache_creation_input_tokens", "cache_read_input_tokens"} {
		if _, ok := u[key]; ok {
			s.usage[key] = u[key]
		}
	}
}

func (s *messagesSSERoundInterceptor) handleEvent(ev object) {
	kind := text(ev["type"])
	switch kind {
	case "message_start":
		if msg := obj(ev["message"]); msg != nil {
			if id := text(msg["id"]); id != "" && s.state.msgID == "" {
				s.state.msgID = id
			}
			s.mergeUsage(obj(msg["usage"]))
		}
		if s.firstRound {
			if err := s.state.ensureStarted(); err != nil {
				s.roundErr = err
			}
		}
	case "content_block_start":
		localIdx := number(ev["index"])
		block := obj(ev["content_block"])
		if block == nil {
			block = object{}
		}
		capBlock := &capturedMessagesBlock{block: block, globalIndex: -1}
		if text(block["type"]) == "tool_use" {
			if text(block["name"]) == s.syntheticName {
				capBlock.kind = msgBlockSearchCall
			} else {
				capBlock.kind = msgBlockClientTool
				s.deferOrdered = true
			}
		} else if s.deferOrdered {
			capBlock.kind = msgBlockClientTool
		} else {
			capBlock.kind = msgBlockPassthrough
			if err := s.state.ensureStarted(); err != nil {
				s.roundErr = err
				return
			}
			capBlock.globalIndex = s.state.nextIndex
			s.state.nextIndex++
			ev["index"] = capBlock.globalIndex
			if err := writeSSEEvent(s.state.w, kind, ev); err != nil {
				s.roundErr = err
				return
			}
		}
		s.blocks[localIdx] = capBlock
	case "content_block_delta":
		localIdx := number(ev["index"])
		capBlock := s.blocks[localIdx]
		if capBlock == nil {
			return
		}
		if delta := obj(ev["delta"]); delta != nil {
			switch text(delta["type"]) {
			case "text_delta":
				capBlock.text.WriteString(text(delta["text"]))
			case "thinking_delta":
				capBlock.thinking.WriteString(text(delta["thinking"]))
			case "signature_delta":
				capBlock.signature.WriteString(text(delta["signature"]))
			case "input_json_delta":
				capBlock.partialJSON.WriteString(text(delta["partial_json"]))
			}
		}
		if capBlock.kind == msgBlockPassthrough {
			ev["index"] = capBlock.globalIndex
			if err := writeSSEEvent(s.state.w, kind, ev); err != nil {
				s.roundErr = err
			}
		}
	case "content_block_stop":
		localIdx := number(ev["index"])
		capBlock := s.blocks[localIdx]
		if capBlock == nil {
			return
		}
		finalBlock := capBlock.finalize()
		s.rawContent = append(s.rawContent, finalBlock)
		switch capBlock.kind {
		case msgBlockSearchCall:
			s.searchCalls = append(s.searchCalls, finalBlock)
		case msgBlockClientTool:
			s.deferredBlocks = append(s.deferredBlocks, finalBlock)
		case msgBlockPassthrough:
			ev["index"] = capBlock.globalIndex
			if err := writeSSEEvent(s.state.w, kind, ev); err != nil {
				s.roundErr = err
			}
		}
	case "message_delta":
		if delta := obj(ev["delta"]); delta != nil {
			if sr := text(delta["stop_reason"]); sr != "" {
				s.stopReason = sr
			}
		}
		s.mergeUsage(obj(ev["usage"]))
	case "message_stop":
		s.completed = true
	case "error":
		msg := text(obj(ev["error"])["message"])
		if msg == "" {
			msg = "Upstream stream error."
		}
		s.roundErr = errors.New(msg)
	}
}
