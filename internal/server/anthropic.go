package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/ankraio/harness-wrapper/internal/backend"
	"github.com/ankraio/harness-wrapper/internal/conversation"
)

// MessagesRequest is the Anthropic Messages API request body.
type MessagesRequest struct {
	Model       string               `json:"model"`
	MaxTokens   int                  `json:"max_tokens,omitempty"`
	System      json.RawMessage      `json:"system,omitempty"`
	Messages    []AnthropicMessage   `json:"messages"`
	Tools       []AnthropicTool      `json:"tools,omitempty"`
	ToolChoice  *AnthropicToolChoice `json:"tool_choice,omitempty"`
	Stream      bool                 `json:"stream,omitempty"`
	Temperature *float64             `json:"temperature,omitempty"`
}

// AnthropicMessage is one message; Content is a string or an array of content blocks.
type AnthropicMessage struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

// AnthropicBlock is a content block of a request or response.
type AnthropicBlock struct {
	Type              string          `json:"type"`
	Text              string          `json:"text,omitempty"`
	Identifier        string          `json:"id,omitempty"`
	Name              string          `json:"name,omitempty"`
	Input             json.RawMessage `json:"input,omitempty"`
	ToolUseIdentifier string          `json:"tool_use_id,omitempty"`
	Content           json.RawMessage `json:"content,omitempty"`
	IsError           bool            `json:"is_error,omitempty"`
}

// AnthropicTool is a client tool declaration.
type AnthropicTool struct {
	Type        string          `json:"type,omitempty"`
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"input_schema"`
}

// AnthropicToolChoice constrains tool use.
type AnthropicToolChoice struct {
	Type string `json:"type"`
	Name string `json:"name,omitempty"`
}

// MessagesResponse is the non-streaming response.
type MessagesResponse struct {
	Identifier   string           `json:"id"`
	Type         string           `json:"type"`
	Role         string           `json:"role"`
	Model        string           `json:"model"`
	Content      []AnthropicBlock `json:"content"`
	StopReason   string           `json:"stop_reason"`
	StopSequence *string          `json:"stop_sequence"`
	Usage        AnthropicUsage   `json:"usage"`
}

// AnthropicUsage counts tokens.
type AnthropicUsage struct {
	InputTokens  int `json:"input_tokens"`
	OutputTokens int `json:"output_tokens"`
}

func (server *Server) handleMessages(writer http.ResponseWriter, request *http.Request) {
	var body MessagesRequest
	if decodeError := json.NewDecoder(request.Body).Decode(&body); decodeError != nil {
		writeDecodeError(writer, surfaceAnthropic, decodeError)
		return
	}
	neutral, convertError := ConvertMessagesRequest(body)
	if convertError != nil {
		writeBackendError(writer, surfaceAnthropic, backend.AsError(convertError))
		return
	}
	selected, localModel, resolveError := server.registry.Resolve(body.Model)
	if resolveError != nil {
		writeBackendError(writer, surfaceAnthropic, backend.AsError(resolveError))
		return
	}
	neutral.Model = localModel

	ctx, cancel := context.WithTimeout(request.Context(), server.options.RequestTimeout)
	defer cancel()
	started := time.Now()
	identifier := "msg_" + randomHex(12)

	var outcome error
	if body.Stream {
		sink := &anthropicSink{events: newEventWriter(writer), identifier: identifier, model: body.Model}
		outcome = server.runStream(ctx, selected, neutral, sink, func(failure *backend.Error) {
			writeBackendError(writer, surfaceAnthropic, failure)
		})
	} else {
		completion, completeError := selected.Complete(ctx, neutral)
		outcome = completeError
		if completeError != nil {
			writeBackendError(writer, surfaceAnthropic, backend.AsError(completeError))
		} else {
			writeJSON(writer, http.StatusOK, MessagesResponseFor(identifier, body.Model, completion))
		}
	}
	server.logCompletion("anthropic", selected.Name(), localModel, body.Stream, len(neutral.Tools), started, outcome)
}

// ConvertMessagesRequest translates an Anthropic request into the neutral form. Each
// tool_result block becomes a tool message, in order with the text around it.
func ConvertMessagesRequest(body MessagesRequest) (conversation.Request, error) {
	var neutral conversation.Request
	if len(body.Messages) == 0 {
		return neutral, backend.NewError(backend.KindInvalidRequest, "messages must not be empty")
	}
	system, systemError := anthropicText(body.System)
	if systemError != nil {
		return neutral, backend.NewError(backend.KindInvalidRequest, "system: %v", systemError)
	}
	neutral.System = system
	toolNames := map[string]string{}
	for index, message := range body.Messages {
		blocks, blocksError := anthropicBlocks(message.Content)
		if blocksError != nil {
			return neutral, backend.NewError(backend.KindInvalidRequest, "messages[%d]: %v", index, blocksError)
		}
		switch message.Role {
		case "user":
			var pendingText []string
			flush := func() {
				if len(pendingText) > 0 {
					neutral.Messages = append(neutral.Messages, conversation.Message{Role: conversation.RoleUser, Content: strings.Join(pendingText, "\n")})
					pendingText = nil
				}
			}
			for blockIndex, block := range blocks {
				switch block.Type {
				case "text":
					pendingText = append(pendingText, block.Text)
				case "tool_result":
					flush()
					result, resultError := anthropicText(block.Content)
					if resultError != nil {
						return neutral, backend.NewError(backend.KindInvalidRequest, "messages[%d].content[%d]: %v", index, blockIndex, resultError)
					}
					neutral.Messages = append(neutral.Messages, conversation.Message{
						Role: conversation.RoleTool, Content: result, ToolCallIdentifier: block.ToolUseIdentifier,
						ToolName: toolNames[block.ToolUseIdentifier], IsError: block.IsError,
					})
				default:
					return neutral, backend.NewError(backend.KindInvalidRequest, "messages[%d].content[%d]: block type %q is not supported", index, blockIndex, block.Type)
				}
			}
			flush()
		case "assistant":
			converted := conversation.Message{Role: conversation.RoleAssistant}
			var texts []string
			for blockIndex, block := range blocks {
				switch block.Type {
				case "text":
					texts = append(texts, block.Text)
				case "tool_use":
					input := bytes.TrimSpace(block.Input)
					if len(input) == 0 || bytes.Equal(input, []byte("null")) {
						input = []byte("{}")
					}
					if input[0] != '{' || !json.Valid(input) {
						return neutral, backend.NewError(backend.KindInvalidRequest, "messages[%d].content[%d]: tool_use input must be a JSON object", index, blockIndex)
					}
					converted.ToolCalls = append(converted.ToolCalls, conversation.ToolCall{Identifier: block.Identifier, Name: block.Name, Arguments: json.RawMessage(input)})
					toolNames[block.Identifier] = block.Name
				case "thinking", "redacted_thinking":
				default:
					return neutral, backend.NewError(backend.KindInvalidRequest, "messages[%d].content[%d]: block type %q is not supported", index, blockIndex, block.Type)
				}
			}
			converted.Content = strings.Join(texts, "\n")
			neutral.Messages = append(neutral.Messages, converted)
		default:
			return neutral, backend.NewError(backend.KindInvalidRequest, "messages[%d]: role must be user or assistant", index)
		}
	}
	for index, tool := range body.Tools {
		if tool.Type != "" && tool.Type != "custom" {
			return neutral, backend.NewError(backend.KindInvalidRequest, "tools[%d]: server tool %q is not supported; only client tools are", index, tool.Type)
		}
		neutral.Tools = append(neutral.Tools, conversation.ToolDefinition{Name: tool.Name, Description: tool.Description, Parameters: tool.InputSchema})
	}
	neutral.ToolChoice = conversation.ToolChoice{Mode: conversation.ToolChoiceAuto}
	if body.ToolChoice != nil {
		switch body.ToolChoice.Type {
		case "auto", "":
		case "none":
			neutral.ToolChoice = conversation.ToolChoice{Mode: conversation.ToolChoiceNone}
		case "any":
			if len(neutral.Tools) == 0 {
				return neutral, backend.NewError(backend.KindInvalidRequest, `tool_choice "any" needs at least one tool`)
			}
			neutral.ToolChoice = conversation.ToolChoice{Mode: conversation.ToolChoiceRequired}
		case "tool":
			choice, choiceError := namedChoice(body.ToolChoice.Name, neutral.Tools)
			if choiceError != nil {
				return neutral, choiceError
			}
			neutral.ToolChoice = choice
		default:
			return neutral, backend.NewError(backend.KindInvalidRequest, "tool_choice type %q is not supported", body.ToolChoice.Type)
		}
	}
	neutral.MaxTokens = body.MaxTokens
	neutral.Temperature = body.Temperature
	return neutral, nil
}

func anthropicBlocks(raw json.RawMessage) ([]AnthropicBlock, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, fmt.Errorf("content is required")
	}
	if trimmed[0] == '"' {
		var text string
		if json.Unmarshal(trimmed, &text) != nil {
			return nil, fmt.Errorf("content is not a valid string")
		}
		return []AnthropicBlock{{Type: "text", Text: text}}, nil
	}
	var blocks []AnthropicBlock
	if json.Unmarshal(trimmed, &blocks) != nil {
		return nil, fmt.Errorf("content must be a string or an array of content blocks")
	}
	return blocks, nil
}

// anthropicText reads a string or an array of text blocks, as used by system prompts and
// tool results.
func anthropicText(raw json.RawMessage) (string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return "", nil
	}
	blocks, blocksError := anthropicBlocks(trimmed)
	if blocksError != nil {
		return "", blocksError
	}
	var texts []string
	for _, block := range blocks {
		if block.Type != "text" {
			return "", fmt.Errorf("block type %q is not supported here; only text is", block.Type)
		}
		texts = append(texts, block.Text)
	}
	return strings.Join(texts, "\n"), nil
}

func stopReason(reason conversation.FinishReason) string {
	switch reason {
	case conversation.FinishToolCalls:
		return "tool_use"
	case conversation.FinishLength:
		return "max_tokens"
	default:
		return "end_turn"
	}
}

// MessagesResponseFor builds the non-streaming Anthropic response.
func MessagesResponseFor(identifier, model string, completion conversation.Completion) MessagesResponse {
	content := []AnthropicBlock{}
	if completion.Content != "" {
		content = append(content, AnthropicBlock{Type: "text", Text: completion.Content})
	}
	for _, call := range completion.ToolCalls {
		content = append(content, AnthropicBlock{Type: "tool_use", Identifier: call.Identifier, Name: call.Name, Input: call.Arguments})
	}
	return MessagesResponse{
		Identifier: identifier, Type: "message", Role: "assistant", Model: model, Content: content,
		StopReason: stopReason(completion.FinishReason),
		Usage:      AnthropicUsage{InputTokens: completion.Usage.InputTokens, OutputTokens: completion.Usage.OutputTokens},
	}
}

type anthropicSink struct {
	events     *eventWriter
	identifier string
	model      string
	blockIndex int
	textOpen   bool
}

func (sink *anthropicSink) send(name string, payload map[string]any) error {
	payload["type"] = name
	encoded, _ := json.Marshal(payload)
	return sink.events.event(name, encoded)
}

func (sink *anthropicSink) begin() error {
	sink.events.writeHeaders()
	if writeError := sink.send("message_start", map[string]any{"message": map[string]any{
		"id": sink.identifier, "type": "message", "role": "assistant", "model": sink.model,
		"content": []any{}, "stop_reason": nil, "stop_sequence": nil,
		"usage": map[string]int{"input_tokens": 0, "output_tokens": 0},
	}}); writeError != nil {
		return writeError
	}
	return sink.send("ping", map[string]any{})
}

func (sink *anthropicSink) closeText() error {
	if !sink.textOpen {
		return nil
	}
	sink.textOpen = false
	writeError := sink.send("content_block_stop", map[string]any{"index": sink.blockIndex})
	sink.blockIndex++
	return writeError
}

func (sink *anthropicSink) content(text string) error {
	if !sink.textOpen {
		if writeError := sink.send("content_block_start", map[string]any{
			"index": sink.blockIndex, "content_block": map[string]string{"type": "text", "text": ""},
		}); writeError != nil {
			return writeError
		}
		sink.textOpen = true
	}
	return sink.send("content_block_delta", map[string]any{
		"index": sink.blockIndex, "delta": map[string]string{"type": "text_delta", "text": text},
	})
}

func (sink *anthropicSink) toolCall(call conversation.ToolCall) error {
	if writeError := sink.closeText(); writeError != nil {
		return writeError
	}
	if writeError := sink.send("content_block_start", map[string]any{
		"index":         sink.blockIndex,
		"content_block": map[string]any{"type": "tool_use", "id": call.Identifier, "name": call.Name, "input": map[string]any{}},
	}); writeError != nil {
		return writeError
	}
	if writeError := sink.send("content_block_delta", map[string]any{
		"index": sink.blockIndex, "delta": map[string]string{"type": "input_json_delta", "partial_json": string(call.Arguments)},
	}); writeError != nil {
		return writeError
	}
	writeError := sink.send("content_block_stop", map[string]any{"index": sink.blockIndex})
	sink.blockIndex++
	return writeError
}

func (sink *anthropicSink) finish(completion conversation.Completion) error {
	if writeError := sink.closeText(); writeError != nil {
		return writeError
	}
	if writeError := sink.send("message_delta", map[string]any{
		"delta": map[string]any{"stop_reason": stopReason(completion.FinishReason), "stop_sequence": nil},
		"usage": map[string]int{"input_tokens": completion.Usage.InputTokens, "output_tokens": completion.Usage.OutputTokens},
	}); writeError != nil {
		return writeError
	}
	return sink.send("message_stop", map[string]any{})
}

func (sink *anthropicSink) fail(failure *backend.Error) {
	_ = sink.send("error", map[string]any{"error": map[string]string{"type": anthropicErrorType(string(failure.Kind)), "message": failure.Message}})
}

func (sink *anthropicSink) keepalive() error {
	return sink.send("ping", map[string]any{})
}
