// Package localproxy hosts the app's loopback-only agent API.
package localproxy

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/fondoger/copilotchat/internal/agentviz"
	"github.com/fondoger/copilotchat/internal/provider"
)

const DefaultPort = 39321
const DefaultKey = "copilotchat"
const ClaudeDesktopKey = "copilotchat-claude-desktop"
const MaxBody = 32 << 20

type Target struct {
	Client provider.RawClient
}

type Profile struct {
	ID             string
	Models         []Model
	ClaudeDefaults map[string]Model
}

type profileEntry struct {
	Profile
	ctx    context.Context
	cancel context.CancelFunc
}

type entry struct {
	Target
	ctx                 context.Context
	cancel              context.CancelFunc
	countTokensNotFound atomic.Bool
	inputTokensNotFound atomic.Bool
}

type Server struct {
	mu          sync.RWMutex
	targets     map[string]*entry
	profiles    map[string]*profileEntry
	key         [32]byte
	http        *http.Server
	listener    net.Listener
	address     string
	err         error
	closed      bool
	inspection  atomic.Pointer[requestInspection]
	visualizer  atomic.Pointer[requestVisualizer]
	mcpErrorLog *log.Logger
}

type Option func(*Server)

// WithMCPErrorLog logs failed MCP requests without capturing tool traffic.
func WithMCPErrorLog(logger *log.Logger) Option {
	return func(s *Server) { s.mcpErrorLog = logger }
}

func New(key string, options ...Option) *Server {
	s := &Server{targets: make(map[string]*entry), profiles: make(map[string]*profileEntry), key: sha256.Sum256([]byte(key))}
	for _, option := range options {
		option(s)
	}
	return s
}

var profileNamePattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,63}$`)

func ValidProfileName(name string) bool { return profileNamePattern.MatchString(name) }

func BaseURL(port int, profile string) string {
	return fmt.Sprintf("http://127.0.0.1:%d/%s", port, url.PathEscape(profile))
}

func cloneForwardModel(model Model) Model {
	model.Model.Endpoints = slices.Clone(model.Model.Endpoints)
	model.Model.ThinkingEfforts = slices.Clone(model.Model.ThinkingEfforts)
	model.Model.ThinkingLabels = maps.Clone(model.Model.ThinkingLabels)
	model.Model.Capabilities = slices.Clone(model.Model.Capabilities)
	model.Routes = slices.Clone(model.Routes)
	return model
}

// Update receives UI-owned snapshots. Replacing, disabling, signing out or
// deleting an account cancels its in-flight requests as well as future access.
func (s *Server) Update(targets map[string]Target, profiles map[string]Profile) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	for id, old := range s.targets {
		if next, ok := targets[id]; !ok || next.Client != old.Client {
			old.cancel()
			delete(s.targets, id)
		}
	}
	for id, target := range targets {
		if s.targets[id] != nil {
			continue
		}
		ctx, cancel := context.WithCancel(context.Background())
		s.targets[id] = &entry{Target: target, ctx: ctx, cancel: cancel}
	}
	for name, old := range s.profiles {
		if next, ok := profiles[name]; !ok || next.ID != old.ID {
			old.cancel()
			delete(s.profiles, name)
		}
	}
	for name, profile := range profiles {
		if !ValidProfileName(name) || profile.ID == "" {
			continue
		}
		models := []Model{}
		for _, model := range profile.Models {
			if model.ID != "" && model.Model.ID != "" && s.targets[model.ProviderID] != nil {
				models = append(models, cloneForwardModel(model))
			}
		}
		// Keep caller's persisted provider order for ambiguous short IDs.
		profile.Models = models
		defaults := make(map[string]Model, len(profile.ClaudeDefaults))
		for key, model := range profile.ClaudeDefaults {
			defaults[key] = cloneForwardModel(model)
		}
		profile.ClaudeDefaults = defaults
		if old := s.profiles[name]; old != nil {
			old.Profile = profile
		} else {
			ctx, cancel := context.WithCancel(context.Background())
			s.profiles[name] = &profileEntry{Profile: profile, ctx: ctx, cancel: cancel}
		}
	}
}

// Start also accepts port zero for isolated tests; the UI persists a fixed port.
func (s *Server) Start(port int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.http != nil {
		return errors.New("forwarding service already started or closed")
	}
	if port < 0 || port > 65535 {
		return errors.New("invalid local port")
	}
	listener, err := net.Listen("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		return fmt.Errorf("could not listen on local port %d: %w", port, err)
	}
	s.address = listener.Addr().String()
	s.listener = listener
	s.http = &http.Server{Handler: s, ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 60 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 32 << 10}
	go func() {
		err := s.http.Serve(listener)
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			s.mu.Lock()
			s.err = err
			s.mu.Unlock()
		}
	}()
	return nil
}

func (s *Server) Address() string { s.mu.RLock(); defer s.mu.RUnlock(); return s.address }
func (s *Server) Err() error      { s.mu.RLock(); defer s.mu.RUnlock(); return s.err }

func (s *Server) Close() {
	s.mu.Lock()
	s.closed = true
	if visualizer := s.visualizer.Swap(nil); visualizer != nil {
		visualizer.store.Close()
	}
	if inspection := s.inspection.Swap(nil); inspection != nil {
		inspection.cancel()
	}
	for _, entry := range s.targets {
		entry.cancel()
	}
	s.targets = make(map[string]*entry)
	for _, profile := range s.profiles {
		profile.cancel()
	}
	s.profiles = make(map[string]*profileEntry)
	server, listener := s.http, s.listener
	s.mu.Unlock()
	if server != nil {
		_ = server.Close()
	}
	// Close the listener even if Serve has not registered it with http.Server yet.
	if listener != nil {
		_ = listener.Close()
	}
}

func apiError(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	kind := "invalid_request_error"
	if status >= 500 {
		kind = "api_error"
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"type": "error", "error": map[string]string{"type": kind, "message": message}})
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	host, _, err := net.SplitHostPort(r.Host)
	if err != nil || host != "127.0.0.1" || r.URL.IsAbs() {
		apiError(w, http.StatusForbidden, "This endpoint accepts local agent requests only.")
		return
	}
	if isVisualizerPath(r.URL.Path) {
		s.serveVisualizer(w, r)
		return
	}
	inspection := s.inspection.Load()
	if isInspectionPath(r.URL.Path) {
		if inspection == nil {
			apiError(w, http.StatusNotFound, "HTTP request inspection is disabled.")
			return
		}
		// GoVisual enforces loopback access and same-origin browser requests.
		// Cancel dashboard event streams when inspection is turned off, without
		// interrupting any inference requests that are already in flight.
		ctx, cancel := context.WithCancel(r.Context())
		defer cancel()
		stop := context.AfterFunc(inspection.ctx, cancel)
		defer stop()
		inspection.handler.ServeHTTP(w, r.WithContext(ctx))
		return
	}
	if r.Header.Get("Origin") != "" {
		apiError(w, http.StatusForbidden, "This endpoint accepts local agent requests only.")
		return
	}
	if inspection != nil {
		inspection.handler.ServeHTTP(w, r)
		return
	}
	s.serveAPI(w, r)
}

func (s *Server) serveAPI(w http.ResponseWriter, r *http.Request) {
	key := r.Header.Get("X-Api-Key")
	if auth := r.Header.Get("Authorization"); strings.HasPrefix(auth, "Bearer ") {
		key = strings.TrimPrefix(auth, "Bearer ")
	}
	hash := sha256.Sum256([]byte(key))
	desktopHash := sha256.Sum256([]byte(ClaudeDesktopKey))
	desktop := subtle.ConstantTimeCompare(hash[:], desktopHash[:]) == 1
	if key == "" || (!desktop && subtle.ConstantTimeCompare(hash[:], s.key[:]) != 1) {
		apiError(w, http.StatusUnauthorized, "Invalid local API key.")
		return
	}
	parts := strings.SplitN(strings.TrimPrefix(r.URL.Path, "/"), "/", 2)
	if len(parts) != 2 || !ValidProfileName(parts[0]) {
		apiError(w, 404, "Use the profile base URL from LLM Gateway.")
		return
	}
	profileName, endpoint := parts[0], "/"+parts[1]
	s.mu.RLock()
	profile := s.profiles[profileName]
	var models []Model
	var profileCtx context.Context
	var profileID string
	var webSearchProviders map[string]bool
	if profile != nil {
		models, profileCtx, profileID = slices.Clone(profile.Models), profile.ctx, profile.ID
		if endpoint == "/v1/models" {
			webSearchProviders = make(map[string]bool, len(s.targets))
			for id, t := range s.targets {
				if _, ok := t.Client.(provider.WebSearcher); ok {
					webSearchProviders[id] = true
				}
			}
		}
	}
	s.mu.RUnlock()
	if profile == nil {
		apiError(w, 404, "Profile does not exist. Check LLM Gateway in Copilot Chat.")
		return
	}
	if endpoint == "/models" || endpoint == "/v1/models" || endpoint == "/codex/models" {
		if r.Method != http.MethodGet {
			apiError(w, 405, "Use GET for models.")
			return
		}
		if endpoint == "/codex/models" {
			writeCodexModels(w, clientModelIDs(models, desktop))
		} else if endpoint == "/v1/models" {
			writeAnthropicModels(w, r, models, desktop, webSearchProviders)
		} else {
			writeModels(w, clientModelIDs(models, desktop))
		}
		return
	}
	if endpoint == "/v1/responses" || endpoint == "/v1/responses/compact" || endpoint == "/v1/responses/input_tokens" || endpoint == "/v1/chat/completions" {
		endpoint = strings.TrimPrefix(endpoint, "/v1")
	}
	if !provider.InferencePath(endpoint) {
		apiError(w, 404, "Unsupported API endpoint.")
		return
	}
	if r.Method != http.MethodPost {
		apiError(w, 405, "Use POST for inference.")
		return
	}
	if r.Header.Get("Content-Encoding") != "" {
		apiError(w, 415, "Compressed request bodies are not supported.")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxBody))
	if err != nil {
		apiError(w, 413, "Request body exceeds 32 MiB or could not be read.")
		return
	}
	var envelope apiEnvelope
	if json.Unmarshal(body, &envelope) != nil || envelope.Model == "" {
		apiError(w, 400, "A JSON request with a model ID is required.")
		return
	}
	var capture *agentviz.Capture
	if viz := s.visualizer.Load(); viz != nil && (endpoint == "/v1/messages" || endpoint == "/responses" || endpoint == "/chat/completions") {
		capture = viz.store.Begin(profileID, endpoint, r.Header, body, time.Now())
		if capture != nil {
			w = capture.Wrap(w)
			defer func() { capture.Finish(time.Now(), r.Context().Err()) }()
		}
	}
	protocol := strings.TrimSuffix(endpoint, "/count_tokens")
	if endpoint == "/responses/compact" || endpoint == "/responses/input_tokens" {
		protocol = "/responses"
	}
	// Claude client hints and the legacy Desktop discovery prefix are never upstream IDs.
	routeModelID := strings.TrimSuffix(envelope.Model, "[1m]")
	routeModelID = strings.TrimPrefix(routeModelID, "claude-desktop/")
	classifierRequest := desktop && endpoint == "/v1/messages" && isDesktopClassifierRequest(body)
	subagentRequest := desktop && endpoint == "/v1/messages" && isDesktopSubagentRequest(r.Header, body)
	s.mu.RLock()
	var route modelRoute
	// Re-read after receiving the body so a removed/renamed profile or model
	// cannot start a new request using an obsolete snapshot.
	if current := s.profiles[profileName]; current != nil && current.ID == profileID {
		route = s.routeModel(current, desktop, endpoint, protocol, routeModelID, classifierRequest, subagentRequest)
	}
	s.mu.RUnlock()
	model, target := route.model, route.target
	if route.reason != "" {
		logModelRoute(r.Context(), envelope.Model, route)
	}
	if target == nil {
		apiError(w, 400, unavailableModelMessage(desktop, routeModelID, classifierRequest, subagentRequest))
		return
	}
	capture.SetModel(model.Model.ID, model.Model.Name)
	if envelope.Model != model.Model.ID {
		// Only the routing field changes. RawMessage retains unknown fields,
		// numeric precision, cache markers, tool arguments and thinking signatures.
		var fields map[string]json.RawMessage
		_ = json.Unmarshal(body, &fields)
		fields["model"], _ = json.Marshal(model.Model.ID)
		body, _ = json.Marshal(fields)
	}
	if desktop && endpoint != "/v1/messages/count_tokens" {
		body = normalizeDesktopEffort(body, model.Model)
	}
	agent, vision := detectTurnFlags(endpoint, envelope)
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	stop := context.AfterFunc(target.ctx, cancel)
	defer stop()
	stopProfile := context.AfterFunc(profileCtx, cancel)
	defer stopProfile()
	// Remove the upload deadline before waiting on a long-running model stream.
	_ = http.NewResponseController(w).SetReadDeadline(time.Time{})

	call := apiCall{
		ctx:           ctx,
		profileID:     profileID,
		endpoint:      endpoint,
		reqHeader:     r.Header,
		rawQuery:      betaQueryString(r),
		envelopeModel: envelope.Model,
		model:         model,
		target:        target,
		body:          body,
		stream:        envelope.Stream,
		vision:        vision,
		agent:         agent,
		classifier:    route.classifier || classifierRequest,
	}
	switch protocol {
	case "/v1/messages":
		s.serveMessages(w, r, call)
	case "/responses":
		s.serveResponses(w, call)
	default:
		s.servePassthrough(w, call)
	}
}

type apiEnvelope struct {
	Model    string          `json:"model"`
	Stream   bool            `json:"stream"`
	Input    json.RawMessage `json:"input"`
	Messages []struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	} `json:"messages"`
}

type apiCall struct {
	ctx           context.Context
	profileID     string
	endpoint      string
	reqHeader     http.Header
	rawQuery      string
	envelopeModel string
	model         Model
	target        *entry
	body          []byte
	stream        bool
	vision        bool
	agent         bool
	classifier    bool
}

func detectTurnFlags(endpoint string, envelope apiEnvelope) (agent, vision bool) {
	vision = hasImages(envelope.Input)
	for _, message := range envelope.Messages {
		vision = vision || hasImages(message.Content)
	}
	for i := len(envelope.Messages) - 1; i >= 0; i-- {
		last := envelope.Messages[i]
		// Claude Code appends system messages for environment updates and
		// per-turn effort. These don't start a new turn or tool continuation.
		if last.Role == "system" || last.Role == "developer" {
			continue
		}
		agent = last.Role != "user"
		var blocks []struct {
			Type string `json:"type"`
		}
		_ = json.Unmarshal(last.Content, &blocks)
		for _, block := range blocks {
			if block.Type == "tool_result" {
				agent = true
			}
		}
		break
	}
	var input []struct {
		Type string `json:"type"`
		Role string `json:"role"`
	}
	if json.Unmarshal(envelope.Input, &input) == nil && len(input) > 0 {
		last := input[len(input)-1]
		agent = last.Type == "function_call_output" || last.Type == "custom_tool_call_output" || last.Type == "tool_search_output" || last.Role == "assistant" || last.Role == "tool"
	}
	if endpoint == "/responses/compact" {
		agent = true
	}
	return agent, vision
}

func betaQueryString(r *http.Request) string {
	if beta := r.URL.Query().Get("beta"); beta == "true" {
		query := url.Values{}
		query.Set("beta", beta)
		return query.Encode()
	}
	return ""
}

func stripBridgeHeaders(src http.Header, stripOpenAI bool) http.Header {
	header := src.Clone()
	header.Del("Anthropic-Version")
	header.Del("Anthropic-Beta")
	if stripOpenAI {
		header.Del("OpenAI-Beta")
	}
	return header
}

func (s *Server) serveMessages(w http.ResponseWriter, r *http.Request, call apiCall) {
	var fallbackSearcher provider.WebSearcher
	var fallbackPrep messagesWebSearchPrep
	if call.model.Model.Tools && !provider.SupportsNativeSearch(call.model.Model) {
		if searcher, ok := call.target.Client.(provider.WebSearcher); ok {
			var err error
			fallbackPrep, err = prepareMessagesWebSearchFallback(call.body)
			if err != nil {
				apiError(w, 400, err.Error())
				return
			}
			call.body = fallbackPrep.body
			if fallbackPrep.active {
				fallbackSearcher = searcher
			}
		}
	}
	if call.endpoint == "/v1/messages/count_tokens" {
		call.target.writeCountTokens(w, r, call.ctx, call.model.Model, provider.RawRequest{
			Body:           call.body,
			Header:         r.Header,
			ConversationID: conversationID(call.profileID+":"+call.model.ProviderID, r.Header),
			AgentInitiated: call.agent,
			Vision:         call.vision,
		})
		return
	}
	if fallbackPrep.active {
		s.serveMessagesWebSearchFallback(w, call, fallbackPrep, fallbackSearcher)
		return
	}
	s.executeSingleMessagesRound(w, call, call.body, call.stream)
}

func (s *Server) executeSingleMessagesRound(w http.ResponseWriter, call apiCall, body []byte, stream bool) {
	if supports(call.model.Model, "/v1/messages") {
		call.body, call.stream = body, stream
		s.servePassthrough(w, call)
		return
	}
	toInteractions := !supports(call.model.Model, "/responses")
	var (
		trampoline *deferredToolTrampoline
		search     *messagesSearchContext
		endpoint   string
		err        error
	)
	if toInteractions {
		body, stream, trampoline, err = messagesToInteractionsRequest(body, call.model.Model)
		endpoint = "/interactions"
	} else {
		body, stream, search, err = convertMessagesRequest(body, call.model.Model, call.classifier)
		endpoint = "/responses"
	}
	if err != nil {
		apiError(w, 400, err.Error())
		return
	}
	response := forwardUpstream(call.ctx, w, call.target, call.model.ProviderID, provider.RawRequest{
		Endpoint:       endpoint,
		Body:           body,
		Header:         stripBridgeHeaders(call.reqHeader, false),
		ConversationID: conversationID(call.profileID+":"+call.model.ProviderID, call.reqHeader),
		AgentInitiated: call.agent,
		Vision:         call.vision,
		Stream:         stream,
	}, apiError)
	if response == nil {
		return
	}
	defer response.Body.Close()
	if toInteractions {
		writeInteractionsMessagesResponse(w, response, call.envelopeModel, call.model.Model.ID, stream, trampoline)
		return
	}
	writeMessagesResponse(w, response, call.envelopeModel, stream, search)
}

func (s *Server) serveResponses(w http.ResponseWriter, call apiCall) {
	if call.endpoint == "/responses" && !provider.SupportsNativeSearch(call.model.Model) {
		if searcher, ok := call.target.Client.(provider.WebSearcher); ok {
			prep, err := prepareResponsesWebSearchFallback(call.body)
			if err != nil {
				writeResponsesError(w, 400, err.Error())
				return
			}
			call.body = prep.body
			if prep.active {
				s.serveResponsesWebSearchFallback(w, call, prep, searcher)
				return
			}
		}
	}
	s.executeSingleResponsesRound(w, call, call.body, call.stream)
}

func (s *Server) executeSingleResponsesRound(w http.ResponseWriter, call apiCall, body []byte, stream bool) {
	endpoint := call.endpoint
	if endpoint == "" {
		endpoint = "/responses"
	}
	reverse := endpoint == "/responses" && !supports(call.model.Model, "/responses")
	reverseToInteractions := reverse && !supports(call.model.Model, "/v1/messages")

	var bridge *responsesBridge
	var toolSearch *toolSearchContext
	var err error
	if reverse {
		if reverseToInteractions {
			body, stream, bridge, err = responsesToInteractionsRequest(body, call.model.Model)
			endpoint = "/interactions"
		} else {
			body, stream, bridge, err = responsesToMessages(body, call.model.Model)
			endpoint = "/v1/messages"
		}
		if err != nil {
			writeResponsesError(w, 400, err.Error())
			return
		}
	} else {
		fields, decodeErr := decodeObject(body)
		if decodeErr != nil {
			writeResponsesError(w, 400, decodeErr.Error())
			return
		}
		native := usesNativeToolSearch(call.model.Model.ID)
		toolSearch, err = normalizeResponsesTools(fields, toolSearchOptions{native: native, lowerCustom: !native})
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

	header, rawQuery := call.reqHeader, call.rawQuery
	if reverse {
		header = stripBridgeHeaders(call.reqHeader, true)
		rawQuery = ""
	}

	response := forwardUpstream(call.ctx, w, call.target, call.model.ProviderID, provider.RawRequest{
		Endpoint:       endpoint,
		RawQuery:       rawQuery,
		Body:           body,
		Header:         header,
		ConversationID: conversationID(call.profileID+":"+call.model.ProviderID, call.reqHeader),
		AgentInitiated: call.agent,
		Vision:         call.vision,
		Stream:         stream,
	}, writeResponsesError)
	if response == nil {
		return
	}
	defer response.Body.Close()

	if reverse {
		if reverseToInteractions {
			writeInteractionsResponsesResponse(w, response, call.envelopeModel, call.model.Model.ID, stream, bridge)
			return
		}
		writeResponsesResponse(w, response, call.envelopeModel, stream, bridge)
		return
	}
	if toolSearch != nil {
		writeToolSearchResponse(w, response, toolSearch)
		return
	}
	copyStreamingResponse(w, response)
}

func (s *Server) servePassthrough(w http.ResponseWriter, call apiCall) {
	response := forwardUpstream(call.ctx, w, call.target, call.model.ProviderID, provider.RawRequest{
		Endpoint:       call.endpoint,
		RawQuery:       call.rawQuery,
		Body:           call.body,
		Header:         call.reqHeader,
		ConversationID: conversationID(call.profileID+":"+call.model.ProviderID, call.reqHeader),
		AgentInitiated: call.agent,
		Vision:         call.vision,
		Stream:         call.stream,
	}, apiError)
	if response == nil {
		return
	}
	defer response.Body.Close()
	copyStreamingResponse(w, response)
}

func copyStreamingResponse(w http.ResponseWriter, response *http.Response) {
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(response.StatusCode)
	controller := http.NewResponseController(w)
	_ = controller.Flush()
	buffer := make([]byte, 32<<10)
	for {
		n, readErr := response.Body.Read(buffer)
		if n > 0 {
			if _, err := w.Write(buffer[:n]); err != nil {
				return
			}
			if err := controller.Flush(); err != nil {
				return
			}
		}
		if readErr != nil {
			return
		}
	}
}

func forwardUpstream(ctx context.Context, w http.ResponseWriter, target *entry, providerID string, req provider.RawRequest, writeErr func(http.ResponseWriter, int, string)) *http.Response {
	response, err := target.Client.Forward(ctx, req)
	if err != nil {
		status, kind := http.StatusBadGateway, "transport"
		message := "Upstream request failed. Check the selected provider's sign-in and connection in Copilot Chat."
		var networkError net.Error
		switch {
		case errors.Is(err, context.Canceled):
			kind, message = "canceled", "The upstream request was canceled."
		case errors.Is(err, context.DeadlineExceeded) || errors.As(err, &networkError) && networkError.Timeout():
			status, kind = http.StatusGatewayTimeout, "timeout"
			message = "The upstream request timed out. Retry the request."
		}
		logUpstreamFailure(ctx, providerID, req.Endpoint, kind, err)
		writeErr(w, status, message)
		return nil
	}
	if response.StatusCode >= 300 && response.StatusCode < 400 {
		response.Body.Close()
		writeErr(w, http.StatusBadGateway, "The provider returned an unsupported redirect.")
		return nil
	}
	for key, values := range response.Header {
		lower := strings.ToLower(key)
		if lower == "content-type" || lower == "retry-after" || lower == "request-id" || lower == "x-request-id" || strings.HasPrefix(lower, "anthropic-ratelimit-") || strings.HasPrefix(lower, "x-ratelimit-") {
			w.Header()[key] = slices.Clone(values)
		}
	}
	return response
}

func supports(m provider.Model, endpoint string) bool {
	if len(m.Endpoints) != 0 {
		return slices.Contains(m.Endpoints, endpoint)
	}
	return m.Endpoint == endpoint
}

func hasImages(content json.RawMessage) bool {
	var blocks []struct {
		Type    string          `json:"type"`
		Content json.RawMessage `json:"content"`
		Output  json.RawMessage `json:"output"`
	}
	if json.Unmarshal(content, &blocks) != nil {
		return false
	}
	for _, block := range blocks {
		if block.Type == "image" || block.Type == "image_url" || block.Type == "input_image" || hasImages(block.Content) || hasImages(block.Output) {
			return true
		}
	}
	return false
}

func conversationID(id string, h http.Header) string {
	// Current Codex sends thread-id and session-id; older releases used session_id.
	// Prefer the thread identity over its potentially shared cache-affinity ID.
	for _, key := range []string{"X-Claude-Code-Session-Id", "Thread-Id", "Session-Id", "Session_id", "X-ConversationId"} {
		if value := strings.TrimSpace(h.Get(key)); value != "" {
			return provider.ConversationID(id+":"+strings.ToLower(key), value)
		}
	}
	// No shared global fallback: clients without a session identifier represent
	// independent requests. Such clients can supply X-ConversationId explicitly.
	return provider.RequestID()
}

func writeModels(w http.ResponseWriter, models []Model) {
	data := []map[string]any{}
	for _, model := range models {
		data = append(data, map[string]any{"id": model.ID, "type": "model", "object": "model", "display_name": modelDisplayName(model), "name": model.ID, "owned_by": "copilot-chat"})
	}
	result := map[string]any{"data": data, "object": "list", "has_more": false, "first_id": nil, "last_id": nil}
	if len(data) > 0 {
		result["first_id"], result["last_id"] = data[0]["id"], data[len(data)-1]["id"]
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(result)
}
