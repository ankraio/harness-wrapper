package server

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/ankraio/harness-wrapper/internal/backend"
	"github.com/ankraio/harness-wrapper/internal/conversation"
)

// ChatCompletionRequest is the OpenAI chat completions request body.
type ChatCompletionRequest struct {
	Model               string          `json:"model"`
	Messages            []ChatMessage   `json:"messages"`
	Tools               []ChatTool      `json:"tools,omitempty"`
	ToolChoice          json.RawMessage `json:"tool_choice,omitempty"`
	Stream              bool            `json:"stream,omitempty"`
	StreamOptions       *StreamOptions  `json:"stream_options,omitempty"`
	MaxTokens           *int            `json:"max_tokens,omitempty"`
	MaxCompletionTokens *int            `json:"max_completion_tokens,omitempty"`
	Temperature         *float64        `json:"temperature,omitempty"`
	ParallelToolCalls   *bool           `json:"parallel_tool_calls,omitempty"`
}

// StreamOptions are the OpenAI stream options.
type StreamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

// ChatMessage is one OpenAI message. Content is a string, an array of content parts, or
// null for an assistant message that only calls tools.
type ChatMessage struct {
	Role               string          `json:"role"`
	Content            json.RawMessage `json:"content,omitempty"`
	Name               string          `json:"name,omitempty"`
	ToolCalls          []ChatToolCall  `json:"tool_calls,omitempty"`
	ToolCallIdentifier string          `json:"tool_call_id,omitempty"`
}

// ChatToolCall is a tool call in an assistant message or a streamed delta.
type ChatToolCall struct {
	Index      *int         `json:"index,omitempty"`
	Identifier string       `json:"id,omitempty"`
	Type       string       `json:"type,omitempty"`
	Function   ChatFunction `json:"function"`
}

// ChatFunction names a function and carries its arguments as a JSON string.
type ChatFunction struct {
	Name      string `json:"name,omitempty"`
	Arguments string `json:"arguments"`
}

// ChatTool is a tool declaration.
type ChatTool struct {
	Type     string           `json:"type"`
	Function ChatToolFunction `json:"function"`
}

// ChatToolFunction is a function declaration.
type ChatToolFunction struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
}

// ChatCompletionResponse is the non-streaming response.
type ChatCompletionResponse struct {
	Identifier string       `json:"id"`
	Object     string       `json:"object"`
	Created    int64        `json:"created"`
	Model      string       `json:"model"`
	Choices    []ChatChoice `json:"choices"`
	Usage      ChatUsage    `json:"usage"`
}

// ChatChoice is one choice of a response.
type ChatChoice struct {
	Index        int                 `json:"index"`
	Message      ChatResponseMessage `json:"message"`
	FinishReason string              `json:"finish_reason"`
}

// ChatResponseMessage is the assistant message of a response.
type ChatResponseMessage struct {
	Role      string         `json:"role"`
	Content   *string        `json:"content"`
	ToolCalls []ChatToolCall `json:"tool_calls,omitempty"`
}

// ChatUsage counts tokens.
type ChatUsage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
}

// ChatCompletionChunk is one streamed chunk.
type ChatCompletionChunk struct {
	Identifier string            `json:"id"`
	Object     string            `json:"object"`
	Created    int64             `json:"created"`
	Model      string            `json:"model"`
	Choices    []ChatChunkChoice `json:"choices"`
	Usage      *ChatUsage        `json:"usage,omitempty"`
}

// ChatChunkChoice is one choice of a chunk.
type ChatChunkChoice struct {
	Index        int       `json:"index"`
	Delta        ChatDelta `json:"delta"`
	FinishReason *string   `json:"finish_reason"`
}

// ChatDelta is the incremental message of a chunk.
type ChatDelta struct {
	Role      string         `json:"role,omitempty"`
	Content   *string        `json:"content,omitempty"`
	ToolCalls []ChatToolCall `json:"tool_calls,omitempty"`
}

func (server *Server) handleChatCompletions(writer http.ResponseWriter, request *http.Request) {
	var body ChatCompletionRequest
	if decodeError := json.NewDecoder(request.Body).Decode(&body); decodeError != nil {
		writeDecodeError(writer, surfaceOpenAI, decodeError)
		return
	}
	neutral, convertError := ConvertChatRequest(body)
	if convertError != nil {
		writeBackendError(writer, surfaceOpenAI, backend.AsError(convertError))
		return
	}
	selected, localModel, resolveError := server.registry.Resolve(body.Model)
	if resolveError != nil {
		writeBackendError(writer, surfaceOpenAI, backend.AsError(resolveError))
		return
	}
	neutral.Model = localModel

	ctx, cancel := context.WithTimeout(request.Context(), server.options.RequestTimeout)
	defer cancel()
	started := time.Now()
	identifier := "chatcmpl-" + randomHex(12)
	created := started.Unix()

	var outcome error
	if body.Stream {
		sink := &openAISink{events: newEventWriter(writer), identifier: identifier, created: created, model: body.Model,
			includeUsage: body.StreamOptions != nil && body.StreamOptions.IncludeUsage}
		outcome = server.runStream(ctx, selected, neutral, sink, func(failure *backend.Error) {
			writeBackendError(writer, surfaceOpenAI, failure)
		})
	} else {
		completion, completeError := selected.Complete(ctx, neutral)
		outcome = completeError
		if completeError != nil {
			writeBackendError(writer, surfaceOpenAI, backend.AsError(completeError))
		} else {
			writeJSON(writer, http.StatusOK, ChatResponse(identifier, created, body.Model, completion))
		}
	}
	server.logCompletion("openai", selected.Name(), localModel, body.Stream, len(neutral.Tools), started, outcome)
}

func (server *Server) logCompletion(api, backendName, model string, stream bool, toolCount int, started time.Time, outcome error) {
	attributes := []any{"api", api, "backend", backendName, "model", model, "stream", stream, "tools", toolCount,
		"duration_ms", time.Since(started).Milliseconds()}
	if outcome != nil {
		classified := backend.AsError(outcome)
		server.logger.Warn("completion failed", append(attributes, "error_kind", string(classified.Kind))...)
		return
	}
	server.logger.Info("completion", attributes...)
}

// ConvertChatRequest translates an OpenAI request into the neutral form. System and
// developer messages become the system prompt.
func ConvertChatRequest(body ChatCompletionRequest) (conversation.Request, error) {
	var neutral conversation.Request
	if len(body.Messages) == 0 {
		return neutral, backend.NewError(backend.KindInvalidRequest, "messages must not be empty")
	}
	var systemParts []string
	toolNames := map[string]string{}
	for index, message := range body.Messages {
		text, textError := chatContentText(message.Content)
		if textError != nil {
			return neutral, backend.NewError(backend.KindInvalidRequest, "messages[%d]: %v", index, textError)
		}
		switch message.Role {
		case "system", "developer":
			systemParts = append(systemParts, text)
		case "user":
			neutral.Messages = append(neutral.Messages, conversation.Message{Role: conversation.RoleUser, Content: text})
		case "assistant":
			converted := conversation.Message{Role: conversation.RoleAssistant, Content: text}
			for callIndex, call := range message.ToolCalls {
				arguments, argumentsError := argumentsObject(call.Function.Arguments)
				if argumentsError != nil {
					return neutral, backend.NewError(backend.KindInvalidRequest, "messages[%d].tool_calls[%d]: %v", index, callIndex, argumentsError)
				}
				converted.ToolCalls = append(converted.ToolCalls, conversation.ToolCall{Identifier: call.Identifier, Name: call.Function.Name, Arguments: arguments})
				toolNames[call.Identifier] = call.Function.Name
			}
			neutral.Messages = append(neutral.Messages, converted)
		case "tool":
			if message.ToolCallIdentifier == "" {
				return neutral, backend.NewError(backend.KindInvalidRequest, "messages[%d]: a tool message needs tool_call_id", index)
			}
			neutral.Messages = append(neutral.Messages, conversation.Message{
				Role: conversation.RoleTool, Content: text, ToolCallIdentifier: message.ToolCallIdentifier, ToolName: toolNames[message.ToolCallIdentifier],
			})
		default:
			return neutral, backend.NewError(backend.KindInvalidRequest, "messages[%d]: unsupported role %q", index, message.Role)
		}
	}
	if len(neutral.Messages) == 0 {
		return neutral, backend.NewError(backend.KindInvalidRequest, "messages must hold at least one user message")
	}
	neutral.System = strings.Join(systemParts, "\n\n")
	for index, tool := range body.Tools {
		if tool.Type != "" && tool.Type != "function" {
			return neutral, backend.NewError(backend.KindInvalidRequest, "tools[%d]: only function tools are supported", index)
		}
		neutral.Tools = append(neutral.Tools, conversation.ToolDefinition{
			Name: tool.Function.Name, Description: tool.Function.Description, Parameters: tool.Function.Parameters,
		})
	}
	choice, choiceError := chatToolChoice(body.ToolChoice, neutral.Tools)
	if choiceError != nil {
		return neutral, choiceError
	}
	neutral.ToolChoice = choice
	if body.MaxCompletionTokens != nil {
		neutral.MaxTokens = *body.MaxCompletionTokens
	} else if body.MaxTokens != nil {
		neutral.MaxTokens = *body.MaxTokens
	}
	neutral.Temperature = body.Temperature
	return neutral, nil
}

func chatContentText(raw json.RawMessage) (string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return "", nil
	}
	if trimmed[0] == '"' {
		var text string
		if decodeError := json.Unmarshal(trimmed, &text); decodeError != nil {
			return "", fmt.Errorf("content is not a valid string")
		}
		return text, nil
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if decodeError := json.Unmarshal(trimmed, &parts); decodeError != nil {
		return "", fmt.Errorf("content must be a string or an array of content parts")
	}
	var texts []string
	for _, part := range parts {
		if part.Type != "text" {
			return "", fmt.Errorf("content part type %q is not supported; only text is", part.Type)
		}
		texts = append(texts, part.Text)
	}
	return strings.Join(texts, "\n"), nil
}

func argumentsObject(arguments string) (json.RawMessage, error) {
	trimmed := strings.TrimSpace(arguments)
	if trimmed == "" {
		return json.RawMessage(`{}`), nil
	}
	var compacted bytes.Buffer
	if json.Compact(&compacted, []byte(trimmed)) != nil || !strings.HasPrefix(trimmed, "{") {
		return nil, fmt.Errorf("function arguments must be a JSON object encoded as a string")
	}
	return json.RawMessage(compacted.Bytes()), nil
}

func chatToolChoice(raw json.RawMessage, tools []conversation.ToolDefinition) (conversation.ToolChoice, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return conversation.ToolChoice{Mode: conversation.ToolChoiceAuto}, nil
	}
	var mode string
	if json.Unmarshal(trimmed, &mode) == nil {
		switch mode {
		case "auto":
			return conversation.ToolChoice{Mode: conversation.ToolChoiceAuto}, nil
		case "none":
			return conversation.ToolChoice{Mode: conversation.ToolChoiceNone}, nil
		case "required":
			if len(tools) == 0 {
				return conversation.ToolChoice{}, backend.NewError(backend.KindInvalidRequest, `tool_choice "required" needs at least one tool`)
			}
			return conversation.ToolChoice{Mode: conversation.ToolChoiceRequired}, nil
		default:
			return conversation.ToolChoice{}, backend.NewError(backend.KindInvalidRequest, "tool_choice %q is not supported", mode)
		}
	}
	var named struct {
		Type     string `json:"type"`
		Function struct {
			Name string `json:"name"`
		} `json:"function"`
	}
	if json.Unmarshal(trimmed, &named) != nil || named.Type != "function" || named.Function.Name == "" {
		return conversation.ToolChoice{}, backend.NewError(backend.KindInvalidRequest, `tool_choice must be "auto", "none", "required" or {"type":"function","function":{"name":...}}`)
	}
	return namedChoice(named.Function.Name, tools)
}

func namedChoice(name string, tools []conversation.ToolDefinition) (conversation.ToolChoice, error) {
	for _, tool := range tools {
		if tool.Name == name {
			return conversation.ToolChoice{Mode: conversation.ToolChoiceFunction, FunctionName: name}, nil
		}
	}
	return conversation.ToolChoice{}, backend.NewError(backend.KindInvalidRequest, "tool_choice names %q, which is not in tools", name)
}

// ChatResponse builds the non-streaming OpenAI response.
func ChatResponse(identifier string, created int64, model string, completion conversation.Completion) ChatCompletionResponse {
	message := ChatResponseMessage{Role: "assistant"}
	if completion.Content != "" || len(completion.ToolCalls) == 0 {
		content := completion.Content
		message.Content = &content
	}
	for _, call := range completion.ToolCalls {
		message.ToolCalls = append(message.ToolCalls, ChatToolCall{
			Identifier: call.Identifier, Type: "function", Function: ChatFunction{Name: call.Name, Arguments: string(call.Arguments)},
		})
	}
	return ChatCompletionResponse{
		Identifier: identifier, Object: "chat.completion", Created: created, Model: model,
		Choices: []ChatChoice{{Index: 0, Message: message, FinishReason: string(completion.FinishReason)}},
		Usage:   chatUsage(completion.Usage),
	}
}

func chatUsage(usage conversation.Usage) ChatUsage {
	return ChatUsage{PromptTokens: usage.InputTokens, CompletionTokens: usage.OutputTokens, TotalTokens: usage.InputTokens + usage.OutputTokens}
}

type openAISink struct {
	events        *eventWriter
	identifier    string
	created       int64
	model         string
	includeUsage  bool
	toolCallCount int
}

func (sink *openAISink) chunk(delta ChatDelta, finishReason *string) error {
	encoded, _ := json.Marshal(ChatCompletionChunk{
		Identifier: sink.identifier, Object: "chat.completion.chunk", Created: sink.created, Model: sink.model,
		Choices: []ChatChunkChoice{{Index: 0, Delta: delta, FinishReason: finishReason}},
	})
	return sink.events.event("", encoded)
}

func (sink *openAISink) begin() error {
	sink.events.writeHeaders()
	empty := ""
	return sink.chunk(ChatDelta{Role: "assistant", Content: &empty}, nil)
}

func (sink *openAISink) content(text string) error {
	return sink.chunk(ChatDelta{Content: &text}, nil)
}

func (sink *openAISink) toolCall(call conversation.ToolCall) error {
	index := sink.toolCallCount
	sink.toolCallCount++
	return sink.chunk(ChatDelta{ToolCalls: []ChatToolCall{{
		Index: &index, Identifier: call.Identifier, Type: "function",
		Function: ChatFunction{Name: call.Name, Arguments: string(call.Arguments)},
	}}}, nil)
}

func (sink *openAISink) finish(completion conversation.Completion) error {
	reason := string(completion.FinishReason)
	if writeError := sink.chunk(ChatDelta{}, &reason); writeError != nil {
		return writeError
	}
	if sink.includeUsage {
		usage := chatUsage(completion.Usage)
		encoded, _ := json.Marshal(ChatCompletionChunk{
			Identifier: sink.identifier, Object: "chat.completion.chunk", Created: sink.created, Model: sink.model,
			Choices: []ChatChunkChoice{}, Usage: &usage,
		})
		if writeError := sink.events.event("", encoded); writeError != nil {
			return writeError
		}
	}
	return sink.events.event("", []byte("[DONE]"))
}

func (sink *openAISink) fail(failure *backend.Error) {
	encoded, _ := json.Marshal(map[string]any{"error": map[string]any{"message": failure.Message, "type": string(failure.Kind), "code": string(failure.Kind)}})
	_ = sink.events.event("", encoded)
	_ = sink.events.event("", []byte("[DONE]"))
}

func (sink *openAISink) keepalive() error {
	return sink.events.comment("keepalive")
}

func randomHex(length int) string {
	random := make([]byte, length)
	_, _ = rand.Read(random)
	return hex.EncodeToString(random)
}
