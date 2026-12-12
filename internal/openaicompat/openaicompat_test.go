package openaicompat_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ankraio/harness-wrapper/internal/backend"
	"github.com/ankraio/harness-wrapper/internal/conversation"
	"github.com/ankraio/harness-wrapper/internal/openaicompat"
)

type fakeOllama struct {
	lastBody map[string]any
	handler  func(writer http.ResponseWriter, body map[string]any)
}

func (fake *fakeOllama) start(t *testing.T) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/api/version":
			_, _ = io.WriteString(writer, `{"version":"0.13.0"}`)
		case "/api/tags":
			_, _ = io.WriteString(writer, `{"models":[{"name":"qwen3:8b"},{"name":"llama3.2:latest"}]}`)
		case "/v1/chat/completions":
			var body map[string]any
			_ = json.NewDecoder(request.Body).Decode(&body)
			fake.lastBody = body
			fake.handler(writer, body)
		default:
			http.NotFound(writer, request)
		}
	}))
	t.Cleanup(server.Close)
	return server
}

func newBackend(server *httptest.Server) *openaicompat.Backend {
	return openaicompat.New(openaicompat.Config{
		Name: "ollama", ChatURL: server.URL + "/v1/chat/completions", DefaultModel: "qwen3:8b",
		ReadyURL: server.URL + "/api/version", TagsURL: server.URL + "/api/tags",
	})
}

func toolRequest() conversation.Request {
	return conversation.Request{
		System: "Be brief.",
		Messages: []conversation.Message{
			{Role: conversation.RoleUser, Content: "Weather in Oslo?"},
			{Role: conversation.RoleAssistant, ToolCalls: []conversation.ToolCall{{Identifier: "call_1", Name: "get_weather", Arguments: json.RawMessage(`{"city":"Oslo"}`)}}},
			{Role: conversation.RoleTool, ToolCallIdentifier: "call_1", Content: "12C"},
		},
		Tools:      []conversation.ToolDefinition{{Name: "get_weather", Parameters: json.RawMessage(`{"type":"object"}`)}},
		ToolChoice: conversation.ToolChoice{Mode: conversation.ToolChoiceRequired},
	}
}

func TestCompleteWithToolCalls(t *testing.T) {
	fake := &fakeOllama{handler: func(writer http.ResponseWriter, _ map[string]any) {
		_, _ = io.WriteString(writer, `{"choices":[{"message":{"role":"assistant","content":"","tool_calls":[{"id":"call_9","type":"function","function":{"name":"get_weather","arguments":"{\"city\": \"Bergen\"}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":40,"completion_tokens":8}}`)
	}}
	server := fake.start(t)
	completion, completeError := newBackend(server).Complete(context.Background(), toolRequest())
	if completeError != nil {
		t.Fatalf("Complete: %v", completeError)
	}
	if completion.FinishReason != conversation.FinishToolCalls || len(completion.ToolCalls) != 1 || string(completion.ToolCalls[0].Arguments) != `{"city":"Bergen"}` {
		t.Fatalf("unexpected completion %+v", completion)
	}
	if completion.Usage.InputTokens != 40 {
		t.Errorf("usage not read")
	}
	if fake.lastBody["model"] != "qwen3:8b" {
		t.Errorf("default model not used: %v", fake.lastBody["model"])
	}
	if _, present := fake.lastBody["tool_choice"]; present {
		t.Errorf("tool_choice must not be sent to Ollama, which does not support it")
	}
	messages := fake.lastBody["messages"].([]any)
	if len(messages) != 4 || messages[0].(map[string]any)["role"] != "system" || messages[3].(map[string]any)["tool_call_id"] != "call_1" {
		t.Errorf("unexpected messages %v", messages)
	}
	if len(fake.lastBody["tools"].([]any)) != 1 {
		t.Errorf("tools must be passed natively")
	}
}

func TestStreamTextAndToolCallFragments(t *testing.T) {
	fake := &fakeOllama{handler: func(writer http.ResponseWriter, _ map[string]any) {
		writer.Header().Set("Content-Type", "text/event-stream")
		chunks := []string{
			`{"choices":[{"delta":{"role":"assistant","content":"Let me "}}]}`,
			`{"choices":[{"delta":{"content":"check."}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_7","type":"function","function":{"name":"get_weather","arguments":"{\"ci"}}]}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"ty\":\"Oslo\"}"}}]}}]}`,
			`{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`,
			`{"choices":[],"usage":{"prompt_tokens":11,"completion_tokens":7}}`,
		}
		for _, chunk := range chunks {
			_, _ = fmt.Fprintf(writer, "data: %s\n\n", chunk)
		}
		_, _ = io.WriteString(writer, "data: [DONE]\n\n")
	}}
	server := fake.start(t)
	var deltas []conversation.Delta
	completion, streamError := newBackend(server).Stream(context.Background(), toolRequest(), func(delta conversation.Delta) error {
		deltas = append(deltas, delta)
		return nil
	})
	if streamError != nil {
		t.Fatalf("Stream: %v", streamError)
	}
	if len(deltas) != 3 || deltas[0].Content != "Let me " || deltas[2].ToolCall == nil || string(deltas[2].ToolCall.Arguments) != `{"city":"Oslo"}` {
		t.Fatalf("unexpected deltas %+v", deltas)
	}
	if completion.Content != "Let me check." || completion.FinishReason != conversation.FinishToolCalls || completion.Usage.OutputTokens != 7 {
		t.Fatalf("unexpected completion %+v", completion)
	}
	if fake.lastBody["stream"] != true {
		t.Errorf("stream flag not sent")
	}
}

func TestUpstreamErrors(t *testing.T) {
	cases := []struct {
		status int
		kind   backend.ErrorKind
	}{
		{http.StatusUnauthorized, backend.KindUpstreamAuthentication},
		{http.StatusTooManyRequests, backend.KindOverloaded},
		{http.StatusNotFound, backend.KindInvalidRequest},
		{http.StatusInternalServerError, backend.KindUpstream},
	}
	for _, testCase := range cases {
		fake := &fakeOllama{handler: func(writer http.ResponseWriter, _ map[string]any) {
			writer.WriteHeader(testCase.status)
			_, _ = io.WriteString(writer, `{"error":{"message":"model \"nope\" not found, key sk-abcdefghijkl"}}`)
		}}
		server := fake.start(t)
		_, completeError := newBackend(server).Complete(context.Background(), conversation.Request{Messages: []conversation.Message{{Role: conversation.RoleUser, Content: "hi"}}})
		var failure *backend.Error
		if !errors.As(completeError, &failure) || failure.Kind != testCase.kind {
			t.Errorf("HTTP %d: expected %s, got %v", testCase.status, testCase.kind, completeError)
			continue
		}
		if strings.Contains(failure.Message, "sk-abcdefghijkl") {
			t.Errorf("credential not redacted: %s", failure.Message)
		}
	}
}

func TestReadyAndModels(t *testing.T) {
	server := (&fakeOllama{}).start(t)
	compatible := newBackend(server)
	if readyError := compatible.Ready(context.Background()); readyError != nil {
		t.Fatalf("Ready: %v", readyError)
	}
	models := strings.Join(compatible.Models(context.Background()), ",")
	if models != "default,qwen3:8b,llama3.2:latest" {
		t.Fatalf("unexpected models %s", models)
	}
	server.Close()
	if compatible.Ready(context.Background()) == nil {
		t.Fatalf("an unreachable upstream must not be ready")
	}
}

func TestToolChoiceForwardedWhenSupported(t *testing.T) {
	fake := &fakeOllama{handler: func(writer http.ResponseWriter, _ map[string]any) {
		_, _ = io.WriteString(writer, `{"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}]}`)
	}}
	server := fake.start(t)
	xai := openaicompat.New(openaicompat.Config{Name: "grok", ChatURL: server.URL + "/v1/chat/completions", APIKey: "xai-key", SupportsToolChoice: true})
	request := toolRequest()
	request.Model = "grok-test"
	if _, completeError := xai.Complete(context.Background(), request); completeError != nil {
		t.Fatalf("Complete: %v", completeError)
	}
	if fake.lastBody["tool_choice"] != "required" {
		t.Errorf("tool_choice not forwarded: %v", fake.lastBody["tool_choice"])
	}
	request.Model = ""
	_, completeError := xai.Complete(context.Background(), request)
	var failure *backend.Error
	if !errors.As(completeError, &failure) || failure.Kind != backend.KindInvalidRequest {
		t.Errorf("a backend without a default model needs a model, got %v", completeError)
	}
}
