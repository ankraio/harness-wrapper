// Package openaicompat is a backend for upstreams that speak the OpenAI chat completions
// API with native function calling: Ollama's /v1 endpoint and the xAI API. Tools are passed
// through natively and the model's tool calls are returned to the client, never executed.
package openaicompat

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"

	"github.com/ankraio/harness-wrapper/internal/backend"
	"github.com/ankraio/harness-wrapper/internal/conversation"
	"github.com/ankraio/harness-wrapper/internal/upstreamerror"
)

// Config describes one OpenAI-compatible upstream.
type Config struct {
	// Name is the backend name and model prefix.
	Name string
	// ChatURL is the chat completions endpoint.
	ChatURL string
	// APIKey is sent as a bearer token when set.
	APIKey string
	// DefaultModel is used when the client asks for the default model.
	DefaultModel string
	// Models are advertised in addition to the default model and any discovered models.
	Models []string
	// SupportsToolChoice is false for upstreams that ignore tool_choice (Ollama).
	SupportsToolChoice bool
	// ReadyURL is fetched by Ready; empty means the backend is ready without a probe.
	ReadyURL string
	// TagsURL lists Ollama's local models; empty disables discovery.
	TagsURL string
	// Client is the HTTP client; nil means http.DefaultClient.
	Client *http.Client
}

// Backend is a backend.StreamingBackend over an OpenAI-compatible upstream.
type Backend struct {
	config Config
}

// New builds the backend.
func New(config Config) *Backend {
	if config.Client == nil {
		config.Client = http.DefaultClient
	}
	return &Backend{config: config}
}

// Name implements backend.Backend.
func (compatible *Backend) Name() string { return compatible.config.Name }

// Ready implements backend.Backend.
func (compatible *Backend) Ready(ctx context.Context) error {
	if compatible.config.ReadyURL == "" {
		return nil
	}
	request, buildError := http.NewRequestWithContext(ctx, http.MethodGet, compatible.config.ReadyURL, nil)
	if buildError != nil {
		return errors.New("invalid upstream address")
	}
	compatible.authorize(request)
	response, requestError := compatible.config.Client.Do(request)
	if requestError != nil {
		return errors.New("upstream unreachable")
	}
	defer func() { _ = response.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 64<<10))
	if response.StatusCode >= 300 {
		return fmt.Errorf("upstream answered HTTP %d", response.StatusCode)
	}
	return nil
}

// Models implements backend.Backend. Ollama's installed models are discovered from its
// tags endpoint.
func (compatible *Backend) Models(ctx context.Context) []string {
	seen := map[string]bool{}
	var models []string
	add := func(model string) {
		if model != "" && !seen[model] {
			seen[model] = true
			models = append(models, model)
		}
	}
	if compatible.config.DefaultModel != "" {
		add(backend.DefaultModelAlias)
	}
	add(compatible.config.DefaultModel)
	for _, model := range compatible.config.Models {
		add(model)
	}
	for _, model := range compatible.discover(ctx) {
		add(model)
	}
	return models
}

func (compatible *Backend) discover(ctx context.Context) []string {
	if compatible.config.TagsURL == "" {
		return nil
	}
	request, buildError := http.NewRequestWithContext(ctx, http.MethodGet, compatible.config.TagsURL, nil)
	if buildError != nil {
		return nil
	}
	compatible.authorize(request)
	response, requestError := compatible.config.Client.Do(request)
	if requestError != nil {
		return nil
	}
	defer func() { _ = response.Body.Close() }()
	var tags struct {
		Models []struct {
			Name string `json:"name"`
		} `json:"models"`
	}
	if response.StatusCode >= 300 || json.NewDecoder(io.LimitReader(response.Body, 4<<20)).Decode(&tags) != nil {
		return nil
	}
	var names []string
	for _, model := range tags.Models {
		names = append(names, model.Name)
	}
	sort.Strings(names)
	return names
}

func (compatible *Backend) authorize(request *http.Request) {
	if compatible.config.APIKey != "" {
		request.Header.Set("Authorization", "Bearer "+compatible.config.APIKey)
	}
}

// Complete implements backend.Backend.
func (compatible *Backend) Complete(ctx context.Context, request conversation.Request) (conversation.Completion, error) {
	response, sendError := compatible.send(ctx, request, false)
	if sendError != nil {
		return conversation.Completion{}, sendError
	}
	defer func() { _ = response.Body.Close() }()
	var parsed chatResponse
	if decodeError := json.NewDecoder(io.LimitReader(response.Body, 32<<20)).Decode(&parsed); decodeError != nil {
		return conversation.Completion{}, backend.NewError(backend.KindUpstream, "%s returned an unreadable response", compatible.config.Name)
	}
	if len(parsed.Choices) == 0 {
		return conversation.Completion{}, backend.NewError(backend.KindUpstream, "%s returned no choices", compatible.config.Name)
	}
	choice := parsed.Choices[0]
	completion := conversation.Completion{
		Content: choice.Message.Content,
		Usage:   conversation.Usage{InputTokens: parsed.Usage.PromptTokens, OutputTokens: parsed.Usage.CompletionTokens},
	}
	for _, call := range choice.Message.ToolCalls {
		converted, convertError := convertCall(call.Identifier, call.Function.Name, call.Function.Arguments)
		if convertError != nil {
			return conversation.Completion{}, convertError
		}
		completion.ToolCalls = append(completion.ToolCalls, converted)
	}
	completion.FinishReason = finishReason(choice.FinishReason, len(completion.ToolCalls) > 0)
	return completion, nil
}

// Stream implements backend.StreamingBackend. Text arrives as it is generated; tool calls
// are emitted once each is complete.
func (compatible *Backend) Stream(ctx context.Context, request conversation.Request, emit func(conversation.Delta) error) (conversation.Completion, error) {
	response, sendError := compatible.send(ctx, request, true)
	if sendError != nil {
		return conversation.Completion{}, sendError
	}
	defer func() { _ = response.Body.Close() }()

	type pendingCall struct {
		identifier string
		name       string
		arguments  strings.Builder
	}
	pending := map[int]*pendingCall{}
	var completion conversation.Completion
	var upstreamFinish string
	scanner := bufio.NewScanner(response.Body)
	scanner.Buffer(make([]byte, 64<<10), 8<<20)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if payload == "[DONE]" {
			break
		}
		var chunk chatChunk
		if json.Unmarshal([]byte(payload), &chunk) != nil {
			continue
		}
		if chunk.Error != nil {
			return conversation.Completion{}, compatible.upstreamFailure(0, chunk.Error.Message)
		}
		if chunk.Usage != nil {
			completion.Usage = conversation.Usage{InputTokens: chunk.Usage.PromptTokens, OutputTokens: chunk.Usage.CompletionTokens}
		}
		for _, choice := range chunk.Choices {
			if choice.Delta.Content != "" {
				completion.Content += choice.Delta.Content
				if emitError := emit(conversation.Delta{Content: choice.Delta.Content}); emitError != nil {
					return conversation.Completion{}, emitError
				}
			}
			for position, call := range choice.Delta.ToolCalls {
				index := position
				if call.Index != nil {
					index = *call.Index
				}
				entry, exists := pending[index]
				if !exists {
					entry = &pendingCall{}
					pending[index] = entry
				}
				if call.Identifier != "" {
					entry.identifier = call.Identifier
				}
				if call.Function.Name != "" {
					entry.name = call.Function.Name
				}
				entry.arguments.WriteString(call.Function.Arguments)
			}
			if choice.FinishReason != "" {
				upstreamFinish = choice.FinishReason
			}
		}
	}
	if scanError := scanner.Err(); scanError != nil {
		if ctx.Err() != nil {
			return conversation.Completion{}, backend.AsError(ctx.Err())
		}
		return conversation.Completion{}, backend.NewError(backend.KindUpstream, "%s stream ended unexpectedly", compatible.config.Name)
	}
	indexes := make([]int, 0, len(pending))
	for index := range pending {
		indexes = append(indexes, index)
	}
	sort.Ints(indexes)
	for _, index := range indexes {
		entry := pending[index]
		converted, convertError := convertCall(entry.identifier, entry.name, entry.arguments.String())
		if convertError != nil {
			return conversation.Completion{}, convertError
		}
		completion.ToolCalls = append(completion.ToolCalls, converted)
		if emitError := emit(conversation.Delta{ToolCall: &converted}); emitError != nil {
			return conversation.Completion{}, emitError
		}
	}
	completion.FinishReason = finishReason(upstreamFinish, len(completion.ToolCalls) > 0)
	return completion, nil
}

func (compatible *Backend) send(ctx context.Context, request conversation.Request, stream bool) (*http.Response, error) {
	body, buildError := compatible.buildBody(request, stream)
	if buildError != nil {
		return nil, buildError
	}
	httpRequest, requestError := http.NewRequestWithContext(ctx, http.MethodPost, compatible.config.ChatURL, bytes.NewReader(body))
	if requestError != nil {
		return nil, backend.NewError(backend.KindUpstream, "invalid upstream address for %s", compatible.config.Name)
	}
	httpRequest.Header.Set("Content-Type", "application/json")
	if stream {
		httpRequest.Header.Set("Accept", "text/event-stream")
	}
	compatible.authorize(httpRequest)
	response, sendError := compatible.config.Client.Do(httpRequest)
	if sendError != nil {
		if ctx.Err() != nil {
			return nil, backend.AsError(ctx.Err())
		}
		return nil, backend.NewError(backend.KindUpstream, "%s is unreachable", compatible.config.Name)
	}
	if response.StatusCode >= 300 {
		defer func() { _ = response.Body.Close() }()
		excerpt, _ := io.ReadAll(io.LimitReader(response.Body, 8<<10))
		return nil, compatible.upstreamFailure(response.StatusCode, errorMessage(excerpt))
	}
	return response, nil
}

func (compatible *Backend) upstreamFailure(status int, message string) *backend.Error {
	message = upstreamerror.Redact(message, compatible.config.APIKey)
	kind := backend.KindUpstream
	switch {
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		kind = backend.KindUpstreamAuthentication
	case status == http.StatusTooManyRequests:
		kind = backend.KindOverloaded
	case status == http.StatusBadRequest || status == http.StatusNotFound:
		kind = backend.KindInvalidRequest
	case upstreamerror.Classify(message) == upstreamerror.CategoryAuthentication:
		kind = backend.KindUpstreamAuthentication
	}
	if status > 0 {
		return backend.NewError(kind, "%s answered HTTP %d: %s", compatible.config.Name, status, message)
	}
	return backend.NewError(kind, "%s reported an error: %s", compatible.config.Name, message)
}

func errorMessage(body []byte) string {
	var parsed struct {
		Error json.RawMessage `json:"error"`
	}
	if json.Unmarshal(body, &parsed) == nil && len(parsed.Error) > 0 {
		var text string
		if json.Unmarshal(parsed.Error, &text) == nil {
			return text
		}
		var structured struct {
			Message string `json:"message"`
		}
		if json.Unmarshal(parsed.Error, &structured) == nil && structured.Message != "" {
			return structured.Message
		}
	}
	return strings.TrimSpace(string(body))
}

func (compatible *Backend) buildBody(request conversation.Request, stream bool) ([]byte, error) {
	model := request.Model
	if model == "" {
		model = compatible.config.DefaultModel
	}
	if model == "" {
		return nil, backend.NewError(backend.KindInvalidRequest, "backend %q has no default model; name one, for example %s/<model>", compatible.config.Name, compatible.config.Name)
	}
	body := chatRequest{Model: model, Stream: stream, Temperature: request.Temperature}
	if request.MaxTokens > 0 {
		maximum := request.MaxTokens
		body.MaxTokens = &maximum
	}
	if stream {
		body.StreamOptions = &streamOptions{IncludeUsage: true}
	}
	if request.System != "" {
		body.Messages = append(body.Messages, chatMessage{Role: "system", Content: stringPointer(request.System)})
	}
	for _, message := range request.Messages {
		switch message.Role {
		case conversation.RoleUser:
			body.Messages = append(body.Messages, chatMessage{Role: "user", Content: stringPointer(message.Content)})
		case conversation.RoleAssistant:
			converted := chatMessage{Role: "assistant"}
			if message.Content != "" || len(message.ToolCalls) == 0 {
				converted.Content = stringPointer(message.Content)
			}
			for _, call := range message.ToolCalls {
				converted.ToolCalls = append(converted.ToolCalls, chatToolCall{
					Identifier: call.Identifier,
					Type:       "function",
					Function:   chatFunction{Name: call.Name, Arguments: string(call.Arguments)},
				})
			}
			body.Messages = append(body.Messages, converted)
		case conversation.RoleTool:
			body.Messages = append(body.Messages, chatMessage{Role: "tool", Content: stringPointer(message.Content), ToolCallIdentifier: message.ToolCallIdentifier})
		}
	}
	if request.ToolsActive() {
		for _, tool := range request.Tools {
			parameters := tool.Parameters
			if len(parameters) == 0 {
				parameters = json.RawMessage(`{"type":"object"}`)
			}
			body.Tools = append(body.Tools, chatTool{Type: "function", Function: chatToolFunction{Name: tool.Name, Description: tool.Description, Parameters: parameters}})
		}
		if compatible.config.SupportsToolChoice {
			body.ToolChoice = toolChoice(request.ToolChoice)
		}
	}
	return json.Marshal(body)
}

func toolChoice(choice conversation.ToolChoice) json.RawMessage {
	switch choice.Mode {
	case conversation.ToolChoiceRequired:
		return json.RawMessage(`"required"`)
	case conversation.ToolChoiceFunction:
		encoded, _ := json.Marshal(map[string]any{"type": "function", "function": map[string]string{"name": choice.FunctionName}})
		return encoded
	default:
		return nil
	}
}

func convertCall(identifier, name, arguments string) (conversation.ToolCall, error) {
	trimmed := strings.TrimSpace(arguments)
	if trimmed == "" {
		trimmed = "{}"
	}
	var compacted bytes.Buffer
	if json.Compact(&compacted, []byte(trimmed)) != nil || !strings.HasPrefix(trimmed, "{") {
		return conversation.ToolCall{}, backend.NewError(backend.KindInvalidOutput, "the model returned tool call %q with arguments that are not a JSON object", name)
	}
	if identifier == "" {
		identifier = "call_" + strings.ReplaceAll(name, ".", "_")
	}
	return conversation.ToolCall{Identifier: identifier, Name: name, Arguments: json.RawMessage(compacted.Bytes())}, nil
}

func finishReason(upstream string, hasToolCalls bool) conversation.FinishReason {
	if hasToolCalls {
		return conversation.FinishToolCalls
	}
	if upstream == "length" {
		return conversation.FinishLength
	}
	return conversation.FinishStop
}

func stringPointer(value string) *string { return &value }

type chatRequest struct {
	Model         string          `json:"model"`
	Messages      []chatMessage   `json:"messages"`
	Tools         []chatTool      `json:"tools,omitempty"`
	ToolChoice    json.RawMessage `json:"tool_choice,omitempty"`
	Stream        bool            `json:"stream"`
	StreamOptions *streamOptions  `json:"stream_options,omitempty"`
	MaxTokens     *int            `json:"max_tokens,omitempty"`
	Temperature   *float64        `json:"temperature,omitempty"`
}

type streamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

type chatMessage struct {
	Role               string         `json:"role"`
	Content            *string        `json:"content"`
	ToolCalls          []chatToolCall `json:"tool_calls,omitempty"`
	ToolCallIdentifier string         `json:"tool_call_id,omitempty"`
}

type chatToolCall struct {
	Index      *int         `json:"index,omitempty"`
	Identifier string       `json:"id,omitempty"`
	Type       string       `json:"type,omitempty"`
	Function   chatFunction `json:"function"`
}

type chatFunction struct {
	Name      string `json:"name,omitempty"`
	Arguments string `json:"arguments"`
}

type chatTool struct {
	Type     string           `json:"type"`
	Function chatToolFunction `json:"function"`
}

type chatToolFunction struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters"`
}

type chatUsage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
}

type chatResponse struct {
	Choices []struct {
		Message struct {
			Content   string         `json:"content"`
			ToolCalls []chatToolCall `json:"tool_calls"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage chatUsage `json:"usage"`
}

type chatChunk struct {
	Choices []struct {
		Delta struct {
			Content   string         `json:"content"`
			ToolCalls []chatToolCall `json:"tool_calls"`
		} `json:"delta"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage *chatUsage `json:"usage"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}
