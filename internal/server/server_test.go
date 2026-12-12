package server_test

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ankraio/harness-wrapper/internal/backend"
	"github.com/ankraio/harness-wrapper/internal/conversation"
	"github.com/ankraio/harness-wrapper/internal/server"
)

const apiKey = "test-key-0123456789abcdef"

type fakeBackend struct {
	name       string
	completion conversation.Completion
	failure    error
	delay      time.Duration
	block      bool
	notReady   bool

	mutex    sync.Mutex
	requests []conversation.Request
}

func (fake *fakeBackend) Name() string { return fake.name }
func (fake *fakeBackend) Ready(context.Context) error {
	if fake.notReady {
		return errors.New("harness executable not found")
	}
	return nil
}
func (fake *fakeBackend) Models(context.Context) []string { return []string{"default", "model-a"} }

func (fake *fakeBackend) Complete(ctx context.Context, request conversation.Request) (conversation.Completion, error) {
	fake.mutex.Lock()
	fake.requests = append(fake.requests, request)
	fake.mutex.Unlock()
	if fake.block {
		<-ctx.Done()
		return conversation.Completion{}, ctx.Err()
	}
	if fake.delay > 0 {
		select {
		case <-time.After(fake.delay):
		case <-ctx.Done():
			return conversation.Completion{}, ctx.Err()
		}
	}
	return fake.completion, fake.failure
}

func (fake *fakeBackend) lastRequest(t *testing.T) conversation.Request {
	t.Helper()
	fake.mutex.Lock()
	defer fake.mutex.Unlock()
	if len(fake.requests) == 0 {
		t.Fatalf("the backend was not called")
	}
	return fake.requests[len(fake.requests)-1]
}

type streamingFake struct {
	*fakeBackend
	deltas []conversation.Delta
}

func (fake *streamingFake) Stream(ctx context.Context, request conversation.Request, emit func(conversation.Delta) error) (conversation.Completion, error) {
	for _, delta := range fake.deltas {
		if emitError := emit(delta); emitError != nil {
			return conversation.Completion{}, emitError
		}
	}
	return fake.completion, fake.failure
}

func newHandler(t *testing.T, options server.Options, backends ...backend.Backend) http.Handler {
	t.Helper()
	registry, registryError := backend.NewRegistry(backends, nil, backends[0].Name())
	if registryError != nil {
		t.Fatalf("NewRegistry: %v", registryError)
	}
	if options.Logger == nil {
		options.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if options.APIKey == "" && !options.AllowUnauthenticated {
		options.APIKey = apiKey
	}
	api, serverError := server.New(registry, options)
	if serverError != nil {
		t.Fatalf("New: %v", serverError)
	}
	return api.Handler()
}

func call(handler http.Handler, method, path, body string, headers map[string]string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	for name, value := range headers {
		request.Header.Set(name, value)
	}
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	return recorder
}

func bearer() map[string]string { return map[string]string{"Authorization": "Bearer " + apiKey} }

func decode(t *testing.T, recorder *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var body map[string]any
	if decodeError := json.Unmarshal(recorder.Body.Bytes(), &body); decodeError != nil {
		t.Fatalf("response is not JSON: %v: %s", decodeError, recorder.Body.String())
	}
	return body
}

func toolCallCompletion() conversation.Completion {
	return conversation.Completion{
		FinishReason: conversation.FinishToolCalls,
		ToolCalls:    []conversation.ToolCall{{Identifier: "call_abc", Name: "get_weather", Arguments: json.RawMessage(`{"city":"Oslo"}`)}},
		Usage:        conversation.Usage{InputTokens: 10, OutputTokens: 5},
	}
}

func TestNewRefusesMissingAPIKey(t *testing.T) {
	registry, _ := backend.NewRegistry(nil, nil, "")
	if _, serverError := server.New(registry, server.Options{}); serverError == nil {
		t.Fatalf("the server must refuse to start without an API key")
	}
	if _, serverError := server.New(registry, server.Options{AllowUnauthenticated: true}); serverError != nil {
		t.Fatalf("explicit unauthenticated mode must be allowed: %v", serverError)
	}
}

func TestAuthentication(t *testing.T) {
	handler := newHandler(t, server.Options{}, &fakeBackend{name: "claude-code"})
	cases := []struct {
		name    string
		path    string
		method  string
		headers map[string]string
		status  int
	}{
		{"no credentials", "/v1/models", http.MethodGet, nil, http.StatusUnauthorized},
		{"wrong bearer", "/v1/models", http.MethodGet, map[string]string{"Authorization": "Bearer wrong-key-0123456789abcd"}, http.StatusUnauthorized},
		{"prefix of the key", "/v1/models", http.MethodGet, map[string]string{"Authorization": "Bearer " + apiKey[:10]}, http.StatusUnauthorized},
		{"basic scheme", "/v1/models", http.MethodGet, map[string]string{"Authorization": "Basic " + apiKey}, http.StatusUnauthorized},
		{"right bearer", "/v1/models", http.MethodGet, bearer(), http.StatusOK},
		{"right x-api-key", "/v1/models", http.MethodGet, map[string]string{"x-api-key": apiKey}, http.StatusOK},
		{"chat without key", "/v1/chat/completions", http.MethodPost, nil, http.StatusUnauthorized},
		{"messages without key", "/v1/messages", http.MethodPost, nil, http.StatusUnauthorized},
		{"health needs no key", "/healthz", http.MethodGet, nil, http.StatusOK},
	}
	for _, testCase := range cases {
		recorder := call(handler, testCase.method, testCase.path, `{}`, testCase.headers)
		if recorder.Code != testCase.status {
			t.Errorf("%s: status %d, want %d", testCase.name, recorder.Code, testCase.status)
		}
	}
	anthropic := decode(t, call(handler, http.MethodPost, "/v1/messages", `{}`, nil))
	if anthropic["type"] != "error" || anthropic["error"].(map[string]any)["type"] != "authentication_error" {
		t.Errorf("Anthropic routes answer in the Anthropic error shape: %v", anthropic)
	}
	openAI := call(handler, http.MethodGet, "/v1/models", "", nil)
	if openAI.Header().Get("WWW-Authenticate") == "" || decode(t, openAI)["error"] == nil {
		t.Errorf("OpenAI routes answer in the OpenAI error shape with a challenge")
	}
}

func TestUnauthenticatedModeNeedsNoKey(t *testing.T) {
	handler := newHandler(t, server.Options{AllowUnauthenticated: true}, &fakeBackend{name: "claude-code"})
	if recorder := call(handler, http.MethodGet, "/v1/models", "", nil); recorder.Code != http.StatusOK {
		t.Fatalf("status %d", recorder.Code)
	}
}

func TestChatCompletionReturnsToolCalls(t *testing.T) {
	fake := &fakeBackend{name: "claude-code", completion: toolCallCompletion()}
	handler := newHandler(t, server.Options{}, fake)
	body := `{
		"model": "claude-code/sonnet",
		"messages": [
			{"role": "system", "content": "You are helpful."},
			{"role": "developer", "content": [{"type": "text", "text": "Use tools."}]},
			{"role": "user", "content": "Weather in Oslo and Bergen?"},
			{"role": "assistant", "content": null, "tool_calls": [{"id": "call_1", "type": "function", "function": {"name": "get_weather", "arguments": "{\"city\":\"Oslo\"}"}}]},
			{"role": "tool", "tool_call_id": "call_1", "content": "12C"}
		],
		"tools": [{"type": "function", "function": {"name": "get_weather", "parameters": {"type": "object", "properties": {"city": {"type": "string"}}}}}],
		"tool_choice": {"type": "function", "function": {"name": "get_weather"}}
	}`
	recorder := call(handler, http.MethodPost, "/v1/chat/completions", body, bearer())
	if recorder.Code != http.StatusOK {
		t.Fatalf("status %d: %s", recorder.Code, recorder.Body.String())
	}
	var response server.ChatCompletionResponse
	if decodeError := json.Unmarshal(recorder.Body.Bytes(), &response); decodeError != nil {
		t.Fatal(decodeError)
	}
	choice := response.Choices[0]
	if response.Object != "chat.completion" || response.Model != "claude-code/sonnet" || choice.FinishReason != "tool_calls" {
		t.Fatalf("unexpected response %+v", response)
	}
	if choice.Message.Content != nil || len(choice.Message.ToolCalls) != 1 || choice.Message.ToolCalls[0].Function.Arguments != `{"city":"Oslo"}` || choice.Message.ToolCalls[0].Type != "function" {
		t.Fatalf("unexpected message %+v", choice.Message)
	}
	if response.Usage.TotalTokens != 15 {
		t.Errorf("unexpected usage %+v", response.Usage)
	}
	neutral := fake.lastRequest(t)
	if neutral.Model != "sonnet" || neutral.System != "You are helpful.\n\nUse tools." {
		t.Errorf("unexpected neutral request %+v", neutral)
	}
	if len(neutral.Messages) != 3 || neutral.Messages[2].Role != conversation.RoleTool || neutral.Messages[2].ToolName != "get_weather" {
		t.Errorf("tool messages must be linked to their call: %+v", neutral.Messages)
	}
	if neutral.ToolChoice.Mode != conversation.ToolChoiceFunction || neutral.ToolChoice.FunctionName != "get_weather" {
		t.Errorf("unexpected tool choice %+v", neutral.ToolChoice)
	}
}

func TestChatCompletionRejectsBadRequests(t *testing.T) {
	handler := newHandler(t, server.Options{MaximumRequestBytes: 2048}, &fakeBackend{name: "claude-code"})
	cases := map[string]struct {
		body   string
		status int
	}{
		"not json":           {`{"model":`, http.StatusBadRequest},
		"no messages":        {`{"model":"claude-code","messages":[]}`, http.StatusBadRequest},
		"image content":      {`{"model":"claude-code","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"x"}}]}]}`, http.StatusBadRequest},
		"unknown tool name":  {`{"model":"claude-code","messages":[{"role":"user","content":"hi"}],"tools":[],"tool_choice":{"type":"function","function":{"name":"x"}}}`, http.StatusBadRequest},
		"bad arguments":      {`{"model":"claude-code","messages":[{"role":"assistant","tool_calls":[{"id":"1","function":{"name":"x","arguments":"[1]"}}]}]}`, http.StatusBadRequest},
		"tool without id":    {`{"model":"claude-code","messages":[{"role":"tool","content":"x"}]}`, http.StatusBadRequest},
		"disabled backend":   {`{"model":"codex/gpt","messages":[{"role":"user","content":"hi"}]}`, http.StatusBadRequest},
		"body too large":     {`{"model":"claude-code","messages":[{"role":"user","content":"` + strings.Repeat("x", 4096) + `"}]}`, http.StatusRequestEntityTooLarge},
		"unknown route":      {`{}`, http.StatusNotFound},
		"function role":      {`{"model":"claude-code","messages":[{"role":"function","content":"x"}]}`, http.StatusBadRequest},
		"non-function tools": {`{"model":"claude-code","messages":[{"role":"user","content":"hi"}],"tools":[{"type":"web_search"}]}`, http.StatusBadRequest},
	}
	for name, testCase := range cases {
		path := "/v1/chat/completions"
		if name == "unknown route" {
			path = "/v1/embeddings"
		}
		recorder := call(handler, http.MethodPost, path, testCase.body, bearer())
		if recorder.Code != testCase.status {
			t.Errorf("%s: status %d, want %d: %s", name, recorder.Code, testCase.status, recorder.Body.String())
		}
	}
}

func TestBackendErrorsMapToStatusCodes(t *testing.T) {
	cases := []struct {
		failure error
		status  int
		kind    string
	}{
		{backend.NewError(backend.KindUpstreamAuthentication, "claude-code reported an error: Invalid API key"), http.StatusBadGateway, "upstream_authentication_error"},
		{backend.NewError(backend.KindInvalidOutput, "bad envelope"), http.StatusBadGateway, "invalid_upstream_output"},
		{backend.NewError(backend.KindOverloaded, "busy"), http.StatusServiceUnavailable, "overloaded_error"},
		{backend.NewError(backend.KindInvalidRequest, "too long"), http.StatusBadRequest, "invalid_request_error"},
		{errors.New("unclassified"), http.StatusBadGateway, "upstream_error"},
	}
	for _, testCase := range cases {
		handler := newHandler(t, server.Options{}, &fakeBackend{name: "claude-code", failure: testCase.failure})
		recorder := call(handler, http.MethodPost, "/v1/chat/completions", `{"model":"claude-code","messages":[{"role":"user","content":"hi"}]}`, bearer())
		if recorder.Code != testCase.status {
			t.Errorf("%v: status %d, want %d", testCase.failure, recorder.Code, testCase.status)
			continue
		}
		if kind := decode(t, recorder)["error"].(map[string]any)["type"]; kind != testCase.kind {
			t.Errorf("%v: type %v, want %s", testCase.failure, kind, testCase.kind)
		}
	}
}

func TestRequestTimeoutCancelsTheBackend(t *testing.T) {
	handler := newHandler(t, server.Options{RequestTimeout: 50 * time.Millisecond}, &fakeBackend{name: "claude-code", block: true})
	started := time.Now()
	recorder := call(handler, http.MethodPost, "/v1/chat/completions", `{"model":"claude-code","messages":[{"role":"user","content":"hi"}]}`, bearer())
	if recorder.Code != http.StatusGatewayTimeout {
		t.Fatalf("status %d, want 504", recorder.Code)
	}
	if time.Since(started) > 2*time.Second {
		t.Fatalf("the timeout was not enforced")
	}
}

type sseEvent struct {
	name string
	data string
}

func readEvents(t *testing.T, body io.Reader) ([]sseEvent, []string) {
	t.Helper()
	var events []sseEvent
	var comments []string
	scanner := bufio.NewScanner(body)
	current := sseEvent{}
	for scanner.Scan() {
		line := scanner.Text()
		switch {
		case line == "":
			if current.data != "" || current.name != "" {
				events = append(events, current)
			}
			current = sseEvent{}
		case strings.HasPrefix(line, ":"):
			comments = append(comments, line)
		case strings.HasPrefix(line, "event: "):
			current.name = strings.TrimPrefix(line, "event: ")
		case strings.HasPrefix(line, "data: "):
			current.data = strings.TrimPrefix(line, "data: ")
		default:
			t.Fatalf("unexpected SSE line %q", line)
		}
	}
	return events, comments
}

func TestOpenAIStreamFraming(t *testing.T) {
	completion := toolCallCompletion()
	completion.Content = "Checking."
	handler := newHandler(t, server.Options{}, &fakeBackend{name: "claude-code", completion: completion})
	recorder := call(handler, http.MethodPost, "/v1/chat/completions",
		`{"model":"claude-code","stream":true,"stream_options":{"include_usage":true},"messages":[{"role":"user","content":"hi"}],"tools":[{"type":"function","function":{"name":"get_weather"}}]}`, bearer())
	if recorder.Code != http.StatusOK || recorder.Header().Get("Content-Type") != "text/event-stream" {
		t.Fatalf("status %d, content type %s", recorder.Code, recorder.Header().Get("Content-Type"))
	}
	events, _ := readEvents(t, recorder.Body)
	if len(events) != 6 || events[5].data != "[DONE]" {
		t.Fatalf("expected role, content, tool call, finish, usage and [DONE]: %+v", events)
	}
	var chunks []server.ChatCompletionChunk
	for _, event := range events[:5] {
		var chunk server.ChatCompletionChunk
		if decodeError := json.Unmarshal([]byte(event.data), &chunk); decodeError != nil {
			t.Fatalf("chunk is not JSON: %s", event.data)
		}
		if chunk.Object != "chat.completion.chunk" || chunk.Identifier != chunks0Identifier(chunks, chunk) {
			t.Fatalf("chunks must share one id and the chunk object type: %+v", chunk)
		}
		chunks = append(chunks, chunk)
	}
	if chunks[0].Choices[0].Delta.Role != "assistant" {
		t.Errorf("first chunk must carry the role")
	}
	if *chunks[1].Choices[0].Delta.Content != "Checking." {
		t.Errorf("second chunk must carry the content")
	}
	toolCall := chunks[2].Choices[0].Delta.ToolCalls[0]
	if *toolCall.Index != 0 || toolCall.Identifier != "call_abc" || toolCall.Function.Name != "get_weather" || toolCall.Function.Arguments != `{"city":"Oslo"}` {
		t.Errorf("unexpected tool call delta %+v", toolCall)
	}
	if *chunks[3].Choices[0].FinishReason != "tool_calls" {
		t.Errorf("unexpected finish chunk %+v", chunks[3])
	}
	if len(chunks[4].Choices) != 0 || chunks[4].Usage == nil || chunks[4].Usage.TotalTokens != 15 {
		t.Errorf("unexpected usage chunk %+v", chunks[4])
	}
}

func chunks0Identifier(chunks []server.ChatCompletionChunk, current server.ChatCompletionChunk) string {
	if len(chunks) == 0 {
		return current.Identifier
	}
	return chunks[0].Identifier
}

func TestStreamSendsKeepalivesWhileTheHarnessWorks(t *testing.T) {
	handler := newHandler(t, server.Options{KeepaliveInterval: 10 * time.Millisecond},
		&fakeBackend{name: "claude-code", delay: 80 * time.Millisecond, completion: conversation.Completion{Content: "done", FinishReason: conversation.FinishStop}})
	recorder := call(handler, http.MethodPost, "/v1/chat/completions", `{"model":"claude-code","stream":true,"messages":[{"role":"user","content":"hi"}]}`, bearer())
	raw := recorder.Body.String()
	events, comments := readEvents(t, strings.NewReader(raw))
	if len(comments) == 0 {
		t.Errorf("expected keepalive comments")
	}
	if events[len(events)-1].data != "[DONE]" || !strings.Contains(raw, `"content":"done"`) {
		t.Errorf("the completion must follow the keepalives: %s", raw)
	}
}

func TestStreamErrorBeforeAnyOutputIsAnHTTPError(t *testing.T) {
	handler := newHandler(t, server.Options{}, &fakeBackend{name: "claude-code", failure: backend.NewError(backend.KindUpstreamAuthentication, "Invalid API key")})
	recorder := call(handler, http.MethodPost, "/v1/chat/completions", `{"model":"claude-code","stream":true,"messages":[{"role":"user","content":"hi"}]}`, bearer())
	if recorder.Code != http.StatusBadGateway || strings.HasPrefix(recorder.Header().Get("Content-Type"), "text/event-stream") {
		t.Fatalf("expected a JSON 502, got %d %s", recorder.Code, recorder.Header().Get("Content-Type"))
	}
}

func TestStreamErrorAfterKeepaliveIsAnErrorEvent(t *testing.T) {
	handler := newHandler(t, server.Options{KeepaliveInterval: 5 * time.Millisecond},
		&fakeBackend{name: "claude-code", delay: 40 * time.Millisecond, failure: backend.NewError(backend.KindInvalidOutput, "bad envelope")})
	recorder := call(handler, http.MethodPost, "/v1/messages", `{"model":"claude-code","max_tokens":10,"stream":true,"messages":[{"role":"user","content":"hi"}]}`, bearer())
	events, _ := readEvents(t, recorder.Body)
	last := events[len(events)-1]
	if last.name != "error" || !strings.Contains(last.data, "bad envelope") || !strings.Contains(last.data, `"api_error"`) {
		t.Fatalf("expected an Anthropic error event, got %+v", events)
	}
}

func TestMessagesToolUseRoundTrip(t *testing.T) {
	fake := &fakeBackend{name: "claude-code", completion: toolCallCompletion()}
	handler := newHandler(t, server.Options{}, fake)
	body := `{
		"model": "claude-code/opus",
		"max_tokens": 512,
		"system": [{"type": "text", "text": "You are helpful."}],
		"messages": [
			{"role": "user", "content": "Weather in Oslo?"},
			{"role": "assistant", "content": [{"type": "text", "text": "Let me check."}, {"type": "tool_use", "id": "toolu_1", "name": "get_weather", "input": {"city": "Oslo"}}]},
			{"role": "user", "content": [{"type": "tool_result", "tool_use_id": "toolu_1", "content": [{"type": "text", "text": "12C"}]}, {"type": "text", "text": "And Bergen?"}]}
		],
		"tools": [{"name": "get_weather", "description": "Weather", "input_schema": {"type": "object"}}],
		"tool_choice": {"type": "any"}
	}`
	recorder := call(handler, http.MethodPost, "/v1/messages", body, map[string]string{"x-api-key": apiKey, "anthropic-version": "2023-06-01"})
	if recorder.Code != http.StatusOK {
		t.Fatalf("status %d: %s", recorder.Code, recorder.Body.String())
	}
	var response server.MessagesResponse
	if decodeError := json.Unmarshal(recorder.Body.Bytes(), &response); decodeError != nil {
		t.Fatal(decodeError)
	}
	if response.Type != "message" || response.StopReason != "tool_use" || len(response.Content) != 1 {
		t.Fatalf("unexpected response %+v", response)
	}
	block := response.Content[0]
	if block.Type != "tool_use" || block.Identifier != "call_abc" || string(block.Input) != `{"city":"Oslo"}` {
		t.Fatalf("unexpected block %+v", block)
	}
	neutral := fake.lastRequest(t)
	if neutral.System != "You are helpful." || neutral.ToolChoice.Mode != conversation.ToolChoiceRequired {
		t.Errorf("unexpected neutral request %+v", neutral)
	}
	if len(neutral.Messages) != 4 {
		t.Fatalf("expected user, assistant, tool, user: %+v", neutral.Messages)
	}
	assistant, tool, user := neutral.Messages[1], neutral.Messages[2], neutral.Messages[3]
	if assistant.Content != "Let me check." || assistant.ToolCalls[0].Identifier != "toolu_1" {
		t.Errorf("unexpected assistant message %+v", assistant)
	}
	if tool.Role != conversation.RoleTool || tool.ToolCallIdentifier != "toolu_1" || tool.ToolName != "get_weather" || tool.Content != "12C" {
		t.Errorf("unexpected tool message %+v", tool)
	}
	if user.Role != conversation.RoleUser || user.Content != "And Bergen?" {
		t.Errorf("unexpected trailing user message %+v", user)
	}
}

func TestMessagesRejectsServerTools(t *testing.T) {
	handler := newHandler(t, server.Options{}, &fakeBackend{name: "claude-code"})
	recorder := call(handler, http.MethodPost, "/v1/messages",
		`{"model":"claude-code","max_tokens":5,"messages":[{"role":"user","content":"hi"}],"tools":[{"type":"web_search_20250305","name":"web_search"}]}`, bearer())
	if recorder.Code != http.StatusBadRequest || decode(t, recorder)["error"].(map[string]any)["type"] != "invalid_request_error" {
		t.Fatalf("server tools must be rejected: %d %s", recorder.Code, recorder.Body.String())
	}
}

func TestAnthropicStreamFraming(t *testing.T) {
	completion := toolCallCompletion()
	completion.Content = "Let me check."
	fake := &streamingFake{
		fakeBackend: &fakeBackend{name: "ollama", completion: completion},
		deltas: []conversation.Delta{
			{Content: "Let me "},
			{Content: "check."},
			{ToolCall: &completion.ToolCalls[0]},
		},
	}
	handler := newHandler(t, server.Options{}, fake)
	recorder := call(handler, http.MethodPost, "/v1/messages", `{"model":"ollama/qwen3","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hi"}]}`, bearer())
	events, _ := readEvents(t, recorder.Body)
	var names []string
	for _, event := range events {
		names = append(names, event.name)
		var payload map[string]any
		if json.Unmarshal([]byte(event.data), &payload) != nil || payload["type"] != event.name {
			t.Fatalf("event %s must carry a matching type: %s", event.name, event.data)
		}
	}
	want := "message_start,ping,content_block_start,content_block_delta,content_block_delta,content_block_stop,content_block_start,content_block_delta,content_block_stop,message_delta,message_stop"
	if strings.Join(names, ",") != want {
		t.Fatalf("unexpected event order:\n got %s\nwant %s", strings.Join(names, ","), want)
	}
	if !strings.Contains(events[7].data, `"partial_json":"{\"city\":\"Oslo\"}"`) || !strings.Contains(events[6].data, `"index":1`) {
		t.Errorf("unexpected tool block events: %s %s", events[6].data, events[7].data)
	}
	if !strings.Contains(events[9].data, `"stop_reason":"tool_use"`) {
		t.Errorf("unexpected message_delta: %s", events[9].data)
	}
}

func TestModelsListings(t *testing.T) {
	handler := newHandler(t, server.Options{}, &fakeBackend{name: "claude-code"}, &fakeBackend{name: "ollama"})
	openAI := decode(t, call(handler, http.MethodGet, "/v1/models", "", bearer()))
	data := openAI["data"].([]any)
	if openAI["object"] != "list" || len(data) != 4 || data[0].(map[string]any)["id"] != "claude-code/default" || data[3].(map[string]any)["owned_by"] != "ollama" {
		t.Fatalf("unexpected OpenAI listing %v", openAI)
	}
	headers := bearer()
	headers["anthropic-version"] = "2023-06-01"
	anthropic := decode(t, call(handler, http.MethodGet, "/v1/models", "", headers))
	if anthropic["first_id"] != "claude-code/default" || anthropic["has_more"] != false || anthropic["data"].([]any)[0].(map[string]any)["type"] != "model" {
		t.Fatalf("unexpected Anthropic listing %v", anthropic)
	}
}

func TestReadiness(t *testing.T) {
	ready := newHandler(t, server.Options{}, &fakeBackend{name: "claude-code"})
	if recorder := call(ready, http.MethodGet, "/readyz", "", nil); recorder.Code != http.StatusOK {
		t.Fatalf("status %d", recorder.Code)
	}
	notReady := newHandler(t, server.Options{}, &fakeBackend{name: "claude-code"}, &fakeBackend{name: "codex", notReady: true})
	recorder := call(notReady, http.MethodGet, "/readyz", "", nil)
	body := decode(t, recorder)
	if recorder.Code != http.StatusServiceUnavailable || body["backends"].(map[string]any)["codex"] != "not ready: harness executable not found" {
		t.Fatalf("unexpected readiness %d %v", recorder.Code, body)
	}
}

func TestCORSIsOffByDefault(t *testing.T) {
	handler := newHandler(t, server.Options{}, &fakeBackend{name: "claude-code"})
	headers := bearer()
	headers["Origin"] = "https://evil.example"
	if recorder := call(handler, http.MethodGet, "/v1/models", "", headers); recorder.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Fatalf("CORS must be off by default")
	}
	allowed := newHandler(t, server.Options{CORSAllowedOrigins: []string{"https://app.example"}}, &fakeBackend{name: "claude-code"})
	preflight := call(allowed, http.MethodOptions, "/v1/chat/completions", "", map[string]string{"Origin": "https://app.example", "Access-Control-Request-Method": "POST"})
	if preflight.Code != http.StatusNoContent || preflight.Header().Get("Access-Control-Allow-Origin") != "https://app.example" {
		t.Fatalf("unexpected preflight %d %v", preflight.Code, preflight.Header())
	}
	other := call(allowed, http.MethodOptions, "/v1/chat/completions", "", map[string]string{"Origin": "https://evil.example", "Access-Control-Request-Method": "POST"})
	if other.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Fatalf("other origins must not be allowed")
	}
}
