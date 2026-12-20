package localproxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"

	"github.com/fondoger/copilotchat/internal/provider"
)

const (
	defaultWebSearchToolName = "cc_web_search"
	maxWebSearchRounds       = 5
	maxWebSearchResultItems  = 10
	maxWebSearchSnippetRunes = 1500
)

type responsesWebSearchPrep struct {
	active        bool
	syntheticName string
	forcedSearch  bool
	body          []byte
	src           object
}

// prepareResponsesWebSearchFallback inspects a /responses request for a model
// that lacks native hosted search. When web_search is declared, it replaces it
// with a collision-free synthetic function tool so the gateway can run the
// search via provider.WebSearcher and feed results back to the model.
func prepareResponsesWebSearchFallback(body []byte) (responsesWebSearchPrep, error) {
	src, err := decodeObject(body)
	if err != nil {
		return responsesWebSearchPrep{}, err
	}

	inputChanged := stripFallbackWebSearchCalls(src)

	tools := array(src["tools"])
	hasLiveWebSearch := false
	usedNames := map[string]bool{}
	for _, raw := range tools {
		tool := obj(raw)
		switch text(tool["type"]) {
		case "web_search", "web_search_preview":
			if tool["external_web_access"] != false {
				hasLiveWebSearch = true
			}
		case "namespace":
			if ns := text(tool["name"]); ns != "" {
				usedNames[ns] = true
			}
			for _, nested := range array(tool["tools"]) {
				if n := text(obj(nested)["name"]); n != "" {
					usedNames[n] = true
				}
			}
		default:
			if n := text(tool["name"]); n != "" {
				usedNames[n] = true
			}
		}
	}

	if !hasLiveWebSearch {
		if !inputChanged {
			return responsesWebSearchPrep{active: false, body: body}, nil
		}
		updated, err := json.Marshal(src)
		if err != nil {
			return responsesWebSearchPrep{}, err
		}
		return responsesWebSearchPrep{active: false, body: updated}, nil
	}

	syntheticName := defaultWebSearchToolName
	for i := 2; usedNames[syntheticName]; i++ {
		syntheticName = fmt.Sprintf("%s_%d", defaultWebSearchToolName, i)
	}

	syntheticTool := object{
		"type":        "function",
		"name":        syntheticName,
		"description": "Search the web for up-to-date information, documentation, recent events, or verifiable facts. Returns web search results with titles, URLs, and snippets. Call this tool by itself when you need web search results.",
		"parameters": object{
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
		kind := text(tool["type"])
		if kind == "web_search" || kind == "web_search_preview" {
			if !injected && tool["external_web_access"] != false {
				rewrittenTools = append(rewrittenTools, syntheticTool)
				injected = true
			}
			continue
		}
		rewrittenTools = append(rewrittenTools, raw)
	}
	src["tools"] = rewrittenTools

	forcedSearch := rewriteWebSearchToolChoice(src, syntheticName)

	inputArr, err := responsesInputArray(src)
	if err != nil {
		return responsesWebSearchPrep{}, err
	}
	src["input"] = inputArr

	updated, err := json.Marshal(src)
	if err != nil {
		return responsesWebSearchPrep{}, err
	}
	return responsesWebSearchPrep{
		active:        true,
		syntheticName: syntheticName,
		forcedSearch:  forcedSearch,
		body:          updated,
		src:           src,
	}, nil
}

// stripFallbackWebSearchCalls removes web_search_call items from input so
// follow-up turns on fallback-search models replay cleanly across /interactions
// and /v1/messages.
func stripFallbackWebSearchCalls(src object) bool {
	items := array(src["input"])
	if len(items) == 0 {
		return false
	}
	changed := false
	filtered := make([]any, 0, len(items))
	for _, raw := range items {
		if text(obj(raw)["type"]) == "web_search_call" {
			changed = true
			continue
		}
		filtered = append(filtered, raw)
	}
	if changed {
		src["input"] = filtered
	}
	return changed
}

func rewriteWebSearchToolChoice(src object, syntheticName string) bool {
	choice := src["tool_choice"]
	if choice == nil {
		return false
	}
	if s, ok := choice.(string); ok {
		return s == "required"
	}
	c := obj(choice)
	if c == nil {
		return false
	}
	switch text(c["type"]) {
	case "web_search", "web_search_preview":
		src["tool_choice"] = object{"type": "function", "name": syntheticName}
		return true
	case "allowed_tools":
		allowed := array(c["tools"])
		rewritten := make([]any, 0, len(allowed))
		addedSynthetic := false
		for _, raw := range allowed {
			tk := text(obj(raw)["type"])
			if tk == "web_search" || tk == "web_search_preview" {
				if !addedSynthetic {
					rewritten = append(rewritten, object{"type": "function", "name": syntheticName})
					addedSynthetic = true
				}
				continue
			}
			rewritten = append(rewritten, raw)
		}
		c["tools"] = rewritten
		return text(c["mode"]) == "required" && addedSynthetic
	}
	return false
}

func removeSyntheticWebSearchTool(src object, syntheticName string) {
	tools := array(src["tools"])
	filtered := make([]any, 0, len(tools))
	for _, raw := range tools {
		t := obj(raw)
		if text(t["type"]) == "function" && text(t["name"]) == syntheticName {
			continue
		}
		filtered = append(filtered, raw)
	}
	if len(filtered) == 0 {
		delete(src, "tools")
		delete(src, "tool_choice")
		return
	}
	src["tools"] = filtered
	if c := obj(src["tool_choice"]); c != nil {
		switch text(c["type"]) {
		case "function":
			if text(c["name"]) == syntheticName {
				src["tool_choice"] = "auto"
			}
		case "allowed_tools":
			var kept []any
			for _, raw := range array(c["tools"]) {
				t := obj(raw)
				if text(t["type"]) == "function" && text(t["name"]) == syntheticName {
					continue
				}
				kept = append(kept, raw)
			}
			if len(kept) == 0 {
				src["tool_choice"] = "auto"
			} else {
				c["tools"] = kept
			}
		}
	}
}

func resetForcedWebSearchToolChoice(src object, syntheticName string) {
	choice := src["tool_choice"]
	if choice == nil {
		return
	}
	if s, ok := choice.(string); ok {
		if s == "required" {
			src["tool_choice"] = "auto"
		}
		return
	}
	if c := obj(choice); c != nil {
		if text(c["type"]) == "function" && text(c["name"]) == syntheticName {
			src["tool_choice"] = "auto"
		} else if text(c["type"]) == "allowed_tools" && text(c["mode"]) == "required" {
			c["mode"] = "auto"
		}
	}
}

type responsesRoundParams struct {
	ctx           context.Context
	reqHeader     http.Header
	rawQuery      string
	envelopeModel string
	model         Model
	target        *entry
	profileID     string
	vision        bool
	agent         bool
}

type responsesUsageTotals struct {
	inputTokens     int
	outputTokens    int
	cachedTokens    int
	reasoningTokens int
}

func (u *responsesUsageTotals) add(usage object) {
	if usage == nil {
		return
	}
	u.inputTokens += max(0, number(usage["input_tokens"]))
	u.outputTokens += max(0, number(usage["output_tokens"]))
	u.cachedTokens += max(0, number(obj(usage["input_tokens_details"])["cached_tokens"]))
	u.reasoningTokens += max(0, number(obj(usage["output_tokens_details"])["reasoning_tokens"]))
}

func (u responsesUsageTotals) toObject() object {
	return object{
		"input_tokens":  u.inputTokens,
		"output_tokens": u.outputTokens,
		"total_tokens":  u.inputTokens + u.outputTokens,
		"input_tokens_details": object{
			"cached_tokens": u.cachedTokens,
		},
		"output_tokens_details": object{
			"reasoning_tokens": u.reasoningTokens,
		},
	}
}

type searchCallRequest struct {
	callID      string
	wsID        string
	query       string
	outputIndex int
}

type searchCallOutcome struct {
	req   searchCallRequest
	items []provider.WebSearchItem
	err   error
}

type interceptedItemKind int

const (
	kindPassthrough interceptedItemKind = iota
	kindSearchCall
	kindClientTool
	kindAnthropicReplay
)

func classifyItem(item object, syntheticName string) interceptedItemKind {
	switch text(item["type"]) {
	case "function_call":
		if text(item["name"]) == syntheticName {
			return kindSearchCall
		}
		return kindClientTool
	case "custom_tool_call", "tool_search_call":
		return kindClientTool
	case "reasoning":
		if strings.HasPrefix(text(item["encrypted_content"]), anthropicReplayPrefix) {
			return kindAnthropicReplay
		}
		return kindPassthrough
	default:
		return kindPassthrough
	}
}

func ensureCallID(item object) string {
	id := text(item["call_id"])
	if id == "" {
		id = "call_" + provider.RequestID()
		item["call_id"] = id
	}
	return id
}

func parseWebSearchQuery(rawArgs string) string {
	parsed, err := decodeObject([]byte(rawArgs))
	if err != nil {
		return strings.TrimSpace(rawArgs)
	}
	if q := strings.TrimSpace(text(parsed["query"])); q != "" {
		return q
	}
	return strings.TrimSpace(text(parsed["q"]))
}

func truncateRunes(s string, maxRunes int) string {
	if len(s) <= maxRunes {
		return s
	}
	count := 0
	for i := range s {
		if count == maxRunes {
			return s[:i] + "..."
		}
		count++
	}
	return s
}

func formatWebSearchToolOutput(query string, items []provider.WebSearchItem, err error) string {
	if err != nil {
		data, _ := json.Marshal(object{"query": query, "error": err.Error()})
		return string(data)
	}
	if len(items) == 0 {
		data, _ := json.Marshal(object{"query": query, "results": []any{}, "message": "No web search results found."})
		return string(data)
	}
	limit := min(len(items), maxWebSearchResultItems)
	results := make([]object, 0, limit)
	for _, item := range items[:limit] {
		snippets := make([]string, 0, len(item.Snippets))
		for _, s := range item.Snippets {
			if s = strings.TrimSpace(s); s != "" {
				snippets = append(snippets, truncateRunes(s, maxWebSearchSnippetRunes))
			}
		}
		entry := object{
			"title":    item.Title,
			"url":      item.URL,
			"snippets": snippets,
		}
		if item.LastUpdatedDate != "" {
			entry["last_updated_date"] = item.LastUpdatedDate
		}
		results = append(results, entry)
	}
	data, _ := json.Marshal(object{"query": query, "results": results})
	return string(data)
}

func executeWebSearches(ctx context.Context, searcher provider.WebSearcher, calls []searchCallRequest) []searchCallOutcome {
	outcomes := make([]searchCallOutcome, len(calls))
	if len(calls) == 1 {
		items, err := searcher.WebSearch(ctx, calls[0].query)
		outcomes[0] = searchCallOutcome{req: calls[0], items: items, err: err}
		return outcomes
	}
	var wg sync.WaitGroup
	for i, call := range calls {
		wg.Add(1)
		go func(idx int, c searchCallRequest) {
			defer wg.Done()
			items, err := searcher.WebSearch(ctx, c.query)
			outcomes[idx] = searchCallOutcome{req: c, items: items, err: err}
		}(i, call)
	}
	wg.Wait()
	return outcomes
}

type webSearchFallbackState struct {
	w            http.ResponseWriter
	params       responsesRoundParams
	prep         responsesWebSearchPrep
	searcher     provider.WebSearcher
	emitter      *responsesEmitter
	clientOutput []any
	totals       responsesUsageTotals
	finalRespID  string
}

func (s *Server) serveResponsesWebSearchFallback(w http.ResponseWriter, params responsesRoundParams, prep responsesWebSearchPrep, searcher provider.WebSearcher, stream bool) {
	w.Header().Set("Cache-Control", "no-store")
	state := &webSearchFallbackState{
		w:            w,
		params:       params,
		prep:         prep,
		searcher:     searcher,
		emitter:      &responsesEmitter{w: w, model: params.envelopeModel, streaming: stream},
		clientOutput: []any{},
	}

	for round := 0; round <= maxWebSearchRounds; round++ {
		if round == maxWebSearchRounds {
			removeSyntheticWebSearchTool(state.prep.src, state.prep.syntheticName)
		}
		roundBody, err := json.Marshal(state.prep.src)
		if err != nil {
			failResponsesFallback(w, state.emitter, http.StatusInternalServerError, "Failed to encode fallback search request.")
			return
		}
		roundParams := params
		if round > 0 {
			roundParams.agent = true
		}

		var done bool
		if !stream {
			done = s.runNonStreamingSearchRound(state, round, roundParams, roundBody)
		} else {
			done = s.runStreamingSearchRound(state, round, roundParams, roundBody)
		}
		if done {
			return
		}
	}

	failResponsesFallback(w, state.emitter, http.StatusBadGateway, "Model exceeded maximum fallback web search rounds.")
}

func (s *Server) runNonStreamingSearchRound(st *webSearchFallbackState, round int, roundParams responsesRoundParams, roundBody []byte) bool {
	rec := newResponseRecorder()
	s.executeSingleResponsesRound(rec, roundParams, roundBody, false)
	if rec.status >= 400 {
		if round == 0 {
			rec.writeTo(st.w)
			return true
		}
		writeResponsesError(st.w, rec.status, extractBufferedError(rec.status, rec.body.Bytes()))
		return true
	}
	respObj, err := decodeObject(rec.body.Bytes())
	if err != nil {
		writeResponsesError(st.w, http.StatusBadGateway, "Upstream returned invalid Responses JSON.")
		return true
	}
	if st.finalRespID == "" {
		st.finalRespID = text(respObj["id"])
	}
	st.totals.add(obj(respObj["usage"]))
	rawOutput := array(respObj["output"])

	var searchCalls []searchCallRequest
	for _, raw := range rawOutput {
		item := obj(raw)
		if classifyItem(item, st.prep.syntheticName) == kindSearchCall {
			callID := ensureCallID(item)
			searchCalls = append(searchCalls, searchCallRequest{
				callID: callID,
				wsID:   "ws_" + callID,
				query:  parseWebSearchQuery(text(item["arguments"])),
			})
		}
	}

	if len(searchCalls) == 0 {
		st.clientOutput = append(st.clientOutput, rawOutput...)
		if st.finalRespID != "" {
			respObj["id"] = st.finalRespID
		}
		respObj["output"] = st.clientOutput
		respObj["usage"] = st.totals.toObject()
		writeJSON(st.w, respObj)
		return true
	}
	if round == maxWebSearchRounds {
		return false
	}

	outcomes := executeWebSearches(st.params.ctx, st.searcher, searchCalls)
	outcomeByCallID := make(map[string]searchCallOutcome, len(outcomes))
	for _, out := range outcomes {
		outcomeByCallID[out.req.callID] = out
	}

	for _, raw := range rawOutput {
		item := obj(raw)
		switch classifyItem(item, st.prep.syntheticName) {
		case kindSearchCall:
			out := outcomeByCallID[text(item["call_id"])]
			status := "completed"
			if out.err != nil {
				status = "failed"
			}
			st.clientOutput = append(st.clientOutput, object{
				"type":   "web_search_call",
				"id":     out.req.wsID,
				"status": status,
				"action": object{"type": "search", "query": out.req.query},
			})
		case kindPassthrough:
			st.clientOutput = append(st.clientOutput, item)
		}
	}

	appendContinuationInput(st.prep.src, rawOutput, st.prep.syntheticName, outcomeByCallID)
	if st.prep.forcedSearch {
		resetForcedWebSearchToolChoice(st.prep.src, st.prep.syntheticName)
	}
	return false
}

func (s *Server) runStreamingSearchRound(st *webSearchFallbackState, round int, roundParams responsesRoundParams, roundBody []byte) bool {
	interceptor := newSSERoundInterceptor(st.emitter, &st.clientOutput, &st.finalRespID, st.prep.syntheticName, round == 0)
	s.executeSingleResponsesRound(interceptor, roundParams, roundBody, true)
	interceptor.flushPending()

	if interceptor.status >= 400 {
		if round == 0 && !st.emitter.started {
			interceptor.writeErrorTo(st.w)
			return true
		}
		failResponsesFallback(st.w, st.emitter, interceptor.status, extractBufferedError(interceptor.status, interceptor.errBody.Bytes()))
		return true
	}
	if interceptor.roundErr != nil {
		failResponsesFallback(st.w, st.emitter, http.StatusBadGateway, interceptor.roundErr.Error())
		return true
	}
	if !interceptor.completed {
		failResponsesFallback(st.w, st.emitter, http.StatusBadGateway, "Upstream stream ended before response.completed")
		return true
	}
	st.totals.add(interceptor.usage)

	if len(interceptor.searchCalls) == 0 {
		if err := st.emitter.ensureStarted(st.finalRespID); err != nil {
			return true
		}
		for _, item := range interceptor.deferredItems {
			outIdx := len(st.clientOutput)
			st.clientOutput = append(st.clientOutput, item)
			if err := st.emitter.emitOutputItem(outIdx, item); err != nil {
				return true
			}
		}
		for _, item := range interceptor.anthropicReplays {
			outIdx := len(st.clientOutput)
			st.clientOutput = append(st.clientOutput, item)
			if err := st.emitter.emitOutputItem(outIdx, item); err != nil {
				return true
			}
		}
		status := interceptor.respStatus
		if status == "" {
			status = "completed"
		}
		eventType := "response.completed"
		if status == "incomplete" {
			eventType = "response.incomplete"
		}
		finalResp := object{
			"id":                 st.emitter.id,
			"object":             "response",
			"created_at":         0,
			"model":              st.params.envelopeModel,
			"status":             status,
			"output":             st.clientOutput,
			"error":              nil,
			"incomplete_details": interceptor.incomplete,
			"usage":              st.totals.toObject(),
		}
		_ = st.emitter.send(eventType, object{"response": finalResp})
		return true
	}
	if round == maxWebSearchRounds {
		return false
	}

	if err := st.emitter.ensureStarted(st.finalRespID); err != nil {
		return true
	}
	// Emit any non-tool passthrough items buffered after a parallel client tool call.
	for _, item := range interceptor.deferredItems {
		if classifyItem(item, st.prep.syntheticName) == kindPassthrough {
			outIdx := len(st.clientOutput)
			st.clientOutput = append(st.clientOutput, item)
			if err := st.emitter.emitOutputItem(outIdx, item); err != nil {
				return true
			}
		}
	}

	calls := make([]searchCallRequest, 0, len(interceptor.searchCalls))
	for _, item := range interceptor.searchCalls {
		callID := ensureCallID(item)
		wsID := "ws_" + callID
		query := parseWebSearchQuery(text(item["arguments"]))
		outIdx := len(st.clientOutput)
		wsItem := object{
			"type":   "web_search_call",
			"id":     wsID,
			"status": "in_progress",
			"action": object{"type": "search", "query": query},
		}
		st.clientOutput = append(st.clientOutput, wsItem)
		if err := st.emitter.send("response.output_item.added", object{"output_index": outIdx, "item": wsItem}); err != nil {
			return true
		}
		if err := st.emitter.send("response.web_search_call.in_progress", object{"item_id": wsID, "output_index": outIdx}); err != nil {
			return true
		}
		if err := st.emitter.send("response.web_search_call.searching", object{"item_id": wsID, "output_index": outIdx}); err != nil {
			return true
		}
		calls = append(calls, searchCallRequest{
			callID:      callID,
			wsID:        wsID,
			query:       query,
			outputIndex: outIdx,
		})
	}

	outcomes := executeWebSearches(st.params.ctx, st.searcher, calls)
	outcomeByCallID := make(map[string]searchCallOutcome, len(outcomes))
	for _, out := range outcomes {
		outcomeByCallID[out.req.callID] = out
		status := "completed"
		if out.err != nil {
			status = "failed"
		}
		doneItem := object{
			"type":   "web_search_call",
			"id":     out.req.wsID,
			"status": status,
			"action": object{"type": "search", "query": out.req.query},
		}
		st.clientOutput[out.req.outputIndex] = doneItem
		if err := st.emitter.send("response.web_search_call.completed", object{"item_id": out.req.wsID, "output_index": out.req.outputIndex}); err != nil {
			return true
		}
		if err := st.emitter.send("response.output_item.done", object{"output_index": out.req.outputIndex, "item": doneItem}); err != nil {
			return true
		}
	}

	appendContinuationInput(st.prep.src, interceptor.rawOutput, st.prep.syntheticName, outcomeByCallID)
	if st.prep.forcedSearch {
		resetForcedWebSearchToolChoice(st.prep.src, st.prep.syntheticName)
	}
	return false
}

func appendContinuationInput(src object, rawOutput []any, syntheticName string, outcomeByCallID map[string]searchCallOutcome) {
	input := array(src["input"])
	input = append(input, rawOutput...)
	for _, raw := range rawOutput {
		item := obj(raw)
		switch classifyItem(item, syntheticName) {
		case kindSearchCall:
			callID := text(item["call_id"])
			out := outcomeByCallID[callID]
			input = append(input, object{
				"type":    "function_call_output",
				"call_id": callID,
				"output":  formatWebSearchToolOutput(out.req.query, out.items, out.err),
			})
		case kindClientTool:
			callID := text(item["call_id"])
			if callID == "" {
				continue
			}
			switch text(item["type"]) {
			case "tool_search_call":
				input = append(input, object{
					"type":      "tool_search_output",
					"call_id":   callID,
					"execution": "client",
					"status":    "completed",
					"tools":     []any{},
				})
			case "custom_tool_call":
				input = append(input, object{
					"type":    "custom_tool_call_output",
					"call_id": callID,
					"output":  `{"error":"Tool execution was deferred while web_search completed. Please call this tool again if still needed."}`,
				})
			default:
				input = append(input, object{
					"type":    "function_call_output",
					"call_id": callID,
					"output":  `{"error":"Tool execution was deferred while web_search completed. Please call this tool again if still needed."}`,
				})
			}
		}
	}
	src["input"] = input
}

func failResponsesFallback(w http.ResponseWriter, emitter *responsesEmitter, status int, message string) {
	if emitter.streaming && emitter.started {
		_ = emitter.send("error", object{"error": object{"type": "api_error", "message": message, "code": nil, "param": nil}})
		return
	}
	writeResponsesError(w, status, message)
}

func extractBufferedError(status int, body []byte) string {
	if parsed, err := decodeObject(body); err == nil {
		if msg := text(obj(parsed["error"])["message"]); msg != "" {
			return msg
		}
	}
	if s := strings.TrimSpace(string(body)); s != "" {
		return s
	}
	return fmt.Sprintf("Upstream request failed (%d)", status)
}

type responseRecorder struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func newResponseRecorder() *responseRecorder {
	return &responseRecorder{header: make(http.Header), status: http.StatusOK}
}

func (r *responseRecorder) Header() http.Header         { return r.header }
func (r *responseRecorder) WriteHeader(code int)        { r.status = code }
func (r *responseRecorder) Write(p []byte) (int, error) { return r.body.Write(p) }
func (r *responseRecorder) Flush()                      {}

func (r *responseRecorder) writeTo(w http.ResponseWriter) {
	for k, vals := range r.header {
		w.Header()[k] = slices.Clone(vals)
	}
	w.WriteHeader(r.status)
	_, _ = w.Write(r.body.Bytes())
}

type sseRoundInterceptor struct {
	emitter       *responsesEmitter
	clientOutput  *[]any
	finalRespID   *string
	syntheticName string
	firstRound    bool

	header      http.Header
	status      int
	wroteHeader bool
	isSSE       bool

	buf          bytes.Buffer
	errBody      bytes.Buffer
	itemKinds    map[int]interceptedItemKind
	indexMap     map[int]int
	deferOrdered bool

	rawOutput        []any
	searchCalls      []object
	deferredItems    []object
	anthropicReplays []object

	completed  bool
	respStatus string
	incomplete any
	usage      object
	roundErr   error
}

func newSSERoundInterceptor(emitter *responsesEmitter, clientOutput *[]any, finalRespID *string, syntheticName string, firstRound bool) *sseRoundInterceptor {
	return &sseRoundInterceptor{
		emitter:       emitter,
		clientOutput:  clientOutput,
		finalRespID:   finalRespID,
		syntheticName: syntheticName,
		firstRound:    firstRound,
		header:        make(http.Header),
		status:        http.StatusOK,
		itemKinds:     map[int]interceptedItemKind{},
		indexMap:      map[int]int{},
	}
}

func (s *sseRoundInterceptor) Header() http.Header { return s.header }

func (s *sseRoundInterceptor) WriteHeader(code int) {
	if s.wroteHeader {
		return
	}
	s.wroteHeader = true
	s.status = code
	s.isSSE = strings.Contains(strings.ToLower(s.header.Get("Content-Type")), "text/event-stream")
}

func (s *sseRoundInterceptor) Flush() {}

func (s *sseRoundInterceptor) Write(p []byte) (int, error) {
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

func (s *sseRoundInterceptor) flushPending() {
	if s.status < 400 && !s.isSSE && s.errBody.Len() > 0 {
		respObj, err := decodeObject(s.errBody.Bytes())
		if err != nil {
			s.roundErr = errors.New("Upstream returned invalid Responses JSON")
			return
		}
		if *s.finalRespID == "" {
			*s.finalRespID = text(respObj["id"])
		}
		s.usage = obj(respObj["usage"])
		s.respStatus = text(respObj["status"])
		s.incomplete = respObj["incomplete_details"]
		for _, raw := range array(respObj["output"]) {
			item := obj(raw)
			s.rawOutput = append(s.rawOutput, item)
			switch classifyItem(item, s.syntheticName) {
			case kindSearchCall:
				s.searchCalls = append(s.searchCalls, item)
			case kindClientTool:
				s.deferOrdered = true
				s.deferredItems = append(s.deferredItems, item)
			case kindAnthropicReplay:
				s.anthropicReplays = append(s.anthropicReplays, item)
			default:
				if s.deferOrdered {
					s.deferredItems = append(s.deferredItems, item)
					continue
				}
				if err := s.emitter.ensureStarted(*s.finalRespID); err != nil {
					s.roundErr = err
					return
				}
				*s.finalRespID = s.emitter.id
				outIdx := len(*s.clientOutput)
				*s.clientOutput = append(*s.clientOutput, item)
				if err := s.emitter.emitOutputItem(outIdx, item); err != nil {
					s.roundErr = err
					return
				}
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

func (s *sseRoundInterceptor) writeErrorTo(w http.ResponseWriter) {
	for k, vals := range s.header {
		w.Header()[k] = slices.Clone(vals)
	}
	w.WriteHeader(s.status)
	_, _ = w.Write(s.errBody.Bytes())
}

func (s *sseRoundInterceptor) drainFrames() {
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

func findSSEFrameSeparator(b []byte) (int, int) {
	idxLF := bytes.Index(b, []byte("\n\n"))
	idxCRLF := bytes.Index(b, []byte("\r\n\r\n"))
	switch {
	case idxLF >= 0 && idxCRLF >= 0:
		if idxLF < idxCRLF {
			return idxLF, 2
		}
		return idxCRLF, 4
	case idxLF >= 0:
		return idxLF, 2
	case idxCRLF >= 0:
		return idxCRLF, 4
	default:
		return -1, 0
	}
}

func (s *sseRoundInterceptor) processFrame(frame []byte) {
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
		s.roundErr = fmt.Errorf("invalid Responses SSE JSON: %w", err)
		return
	}
	s.handleEvent(ev)
}

func (s *sseRoundInterceptor) handleEvent(ev object) {
	kind := text(ev["type"])
	switch kind {
	case "response.created":
		if resp := obj(ev["response"]); resp != nil {
			if id := text(resp["id"]); id != "" && *s.finalRespID == "" {
				*s.finalRespID = id
			}
		}
		if s.firstRound {
			if err := s.emitter.ensureStarted(*s.finalRespID); err != nil {
				s.roundErr = err
				return
			}
			*s.finalRespID = s.emitter.id
		}
	case "response.in_progress":
	case "response.output_item.added":
		localIdx := number(ev["output_index"])
		item := obj(ev["item"])
		itemKind := classifyItem(item, s.syntheticName)
		if itemKind == kindClientTool {
			s.deferOrdered = true
		}
		if itemKind == kindPassthrough && s.deferOrdered {
			// Preserve exact item order after a buffered client tool call.
			s.itemKinds[localIdx] = kindClientTool
			return
		}
		s.itemKinds[localIdx] = itemKind
		if itemKind != kindPassthrough {
			return
		}
		if err := s.emitter.ensureStarted(*s.finalRespID); err != nil {
			s.roundErr = err
			return
		}
		*s.finalRespID = s.emitter.id
		globalIdx := len(*s.clientOutput)
		*s.clientOutput = append(*s.clientOutput, item)
		s.indexMap[localIdx] = globalIdx
		ev["output_index"] = globalIdx
		delete(ev, "sequence_number")
		if err := s.emitter.send(kind, ev); err != nil {
			s.roundErr = err
		}
	case "response.output_item.done":
		localIdx := number(ev["output_index"])
		item := obj(ev["item"])
		if item != nil {
			s.rawOutput = append(s.rawOutput, item)
		}
		itemKind, known := s.itemKinds[localIdx]
		if !known && item != nil {
			itemKind = classifyItem(item, s.syntheticName)
			if itemKind == kindClientTool {
				s.deferOrdered = true
			} else if itemKind == kindPassthrough && s.deferOrdered {
				itemKind = kindClientTool
			}
		}
		switch itemKind {
		case kindSearchCall:
			if item != nil {
				s.searchCalls = append(s.searchCalls, item)
			}
		case kindClientTool:
			if item != nil {
				s.deferredItems = append(s.deferredItems, item)
			}
		case kindAnthropicReplay:
			if item != nil {
				s.anthropicReplays = append(s.anthropicReplays, item)
			}
		case kindPassthrough:
			globalIdx, ok := s.indexMap[localIdx]
			if !ok {
				if err := s.emitter.ensureStarted(*s.finalRespID); err != nil {
					s.roundErr = err
					return
				}
				*s.finalRespID = s.emitter.id
				globalIdx = len(*s.clientOutput)
				*s.clientOutput = append(*s.clientOutput, item)
				s.indexMap[localIdx] = globalIdx
			} else if item != nil {
				(*s.clientOutput)[globalIdx] = item
			}
			ev["output_index"] = globalIdx
			delete(ev, "sequence_number")
			if err := s.emitter.send(kind, ev); err != nil {
				s.roundErr = err
			}
		}
	case "response.completed", "response.incomplete":
		if resp := obj(ev["response"]); resp != nil {
			if id := text(resp["id"]); id != "" && *s.finalRespID == "" {
				*s.finalRespID = id
			}
			s.respStatus = text(resp["status"])
			s.incomplete = resp["incomplete_details"]
			s.usage = obj(resp["usage"])
		}
		s.completed = true
	case "response.failed":
		msg := text(obj(obj(ev["response"])["error"])["message"])
		if msg == "" {
			msg = "Upstream response failed."
		}
		s.roundErr = errors.New(msg)
	case "error":
		msg := text(obj(ev["error"])["message"])
		if msg == "" {
			msg = text(ev["message"])
		}
		if msg == "" {
			msg = "Upstream stream error."
		}
		s.roundErr = errors.New(msg)
	default:
		if _, hasIdx := ev["output_index"]; hasIdx {
			localIdx := number(ev["output_index"])
			if s.itemKinds[localIdx] != kindPassthrough {
				return
			}
			globalIdx, ok := s.indexMap[localIdx]
			if !ok {
				return
			}
			ev["output_index"] = globalIdx
			delete(ev, "sequence_number")
			if err := s.emitter.send(kind, ev); err != nil {
				s.roundErr = err
			}
		}
	}
}

func (s *Server) executeSingleResponsesRound(w http.ResponseWriter, params responsesRoundParams, body []byte, stream bool) {
	endpoint := "/responses"
	reverse := !supports(params.model.Model, "/responses")
	reverseToInteractions := reverse && !supports(params.model.Model, "/v1/messages")

	var bridge *responsesBridge
	var toolSearch *toolSearchContext
	var err error
	if reverse {
		if reverseToInteractions {
			body, stream, bridge, err = responsesToInteractionsRequest(body, params.model.Model)
			if err != nil {
				writeResponsesError(w, 400, err.Error())
				return
			}
			endpoint = "/interactions"
		} else {
			body, stream, bridge, err = responsesToMessages(body, params.model.Model)
			if err != nil {
				writeResponsesError(w, 400, err.Error())
				return
			}
			endpoint = "/v1/messages"
		}
	} else {
		fields, decodeErr := decodeObject(body)
		if decodeErr != nil {
			writeResponsesError(w, 400, decodeErr.Error())
			return
		}
		toolSearch, err = normalizeResponsesTools(fields, toolSearchOptions{native: usesNativeToolSearch(params.model.Model.ID)})
		if err != nil {
			writeResponsesError(w, 400, err.Error())
			return
		}
		if toolSearch != nil {
			body, err = json.Marshal(fields)
			if err != nil {
				writeResponsesError(w, 400, err.Error())
				return
			}
		}
	}

	header := params.reqHeader
	if reverse {
		header = params.reqHeader.Clone()
		header.Del("Anthropic-Version")
		header.Del("Anthropic-Beta")
		header.Del("OpenAI-Beta")
	}

	response := forwardUpstream(params.ctx, w, params.target, params.model.ProviderID, provider.RawRequest{
		Endpoint:       endpoint,
		RawQuery:       params.rawQuery,
		Body:           body,
		Header:         header,
		ConversationID: conversationID(params.profileID+":"+params.model.ProviderID, params.reqHeader),
		AgentInitiated: params.agent,
		Vision:         params.vision,
		Stream:         stream,
	}, writeResponsesError)
	if response == nil {
		return
	}
	defer response.Body.Close()

	if reverse {
		if reverseToInteractions {
			writeInteractionsResponsesResponse(w, response, params.envelopeModel, params.model.Model.ID, stream, bridge)
			return
		}
		writeResponsesResponse(w, response, params.envelopeModel, stream, bridge)
		return
	}
	if toolSearch != nil {
		writeToolSearchResponse(w, response, toolSearch)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(response.StatusCode)
	_, _ = io.Copy(w, response.Body)
}
