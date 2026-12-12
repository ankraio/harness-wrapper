package toolprotocol

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/ankraio/harness-wrapper/internal/conversation"
)

// Output is what a harness produced for one run.
type Output struct {
	// Text is the harness's final text answer.
	Text string
	// Structured is the harness's native structured output, when it has one.
	Structured json.RawMessage
}

// ProtocolError is a reply that broke the envelope protocol. Its reason is sent back to
// the harness on the retry, and to the client when the retry fails as well.
type ProtocolError struct {
	Reason string
}

func (failure *ProtocolError) Error() string {
	return "the harness reply broke the tool-call protocol: " + failure.Reason
}

func protocolError(format string, arguments ...any) *ProtocolError {
	return &ProtocolError{Reason: fmt.Sprintf(format, arguments...)}
}

type envelope struct {
	Type    string         `json:"type"`
	Content *string        `json:"content"`
	Calls   []envelopeCall `json:"calls"`
}

type envelopeCall struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

// Parse turns a harness output into a completion. Without active tools the text is the
// answer. With active tools the output must be one valid envelope whose calls name
// declared tools, respect the tool choice, and carry arguments that satisfy the tools'
// schemas; anything else is a *ProtocolError.
func Parse(output Output, request conversation.Request, toolset *Toolset) (conversation.Completion, error) {
	if !request.ToolsActive() || toolset == nil {
		return conversation.Completion{Content: output.Text, FinishReason: conversation.FinishStop}, nil
	}
	raw := bytes.TrimSpace(output.Structured)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		extracted, found := extractObject(output.Text)
		if !found {
			return conversation.Completion{}, protocolError("the reply was not a JSON object")
		}
		raw = extracted
	}
	var reply envelope
	if decodeError := json.Unmarshal(raw, &reply); decodeError != nil {
		return conversation.Completion{}, protocolError("the reply was not a valid envelope: %v", decodeError)
	}
	switch reply.Type {
	case "message":
		if request.ToolChoice.Mode == conversation.ToolChoiceRequired || request.ToolChoice.Mode == conversation.ToolChoiceFunction {
			return conversation.Completion{}, protocolError(`"type" must be "tool_calls" because the client requires a tool call`)
		}
		if reply.Content == nil {
			return conversation.Completion{}, protocolError(`"content" must be a string when "type" is "message"`)
		}
		if len(reply.Calls) > 0 {
			return conversation.Completion{}, protocolError(`"calls" must be empty when "type" is "message"`)
		}
		return conversation.Completion{Content: *reply.Content, FinishReason: conversation.FinishStop}, nil
	case "tool_calls":
		return parseCalls(reply, request, toolset)
	default:
		return conversation.Completion{}, protocolError(`"type" must be "message" or "tool_calls", got %q`, reply.Type)
	}
}

func parseCalls(reply envelope, request conversation.Request, toolset *Toolset) (conversation.Completion, error) {
	if len(reply.Calls) == 0 {
		return conversation.Completion{}, protocolError(`"calls" must hold at least one call when "type" is "tool_calls"`)
	}
	completion := conversation.Completion{FinishReason: conversation.FinishToolCalls}
	if reply.Content != nil {
		completion.Content = *reply.Content
	}
	for index, call := range reply.Calls {
		if !toolset.Has(call.Name) {
			return conversation.Completion{}, protocolError("calls[%d]: %q is not one of the client's tools", index, call.Name)
		}
		if request.ToolChoice.Mode == conversation.ToolChoiceFunction && call.Name != request.ToolChoice.FunctionName {
			return conversation.Completion{}, protocolError("calls[%d]: the client requires the tool %q, not %q", index, request.ToolChoice.FunctionName, call.Name)
		}
		arguments, argumentsError := normaliseArguments(call.Arguments)
		if argumentsError != nil {
			return conversation.Completion{}, protocolError("calls[%d] (%s): %v", index, call.Name, argumentsError)
		}
		if validationError := toolset.ValidateArguments(call.Name, arguments); validationError != nil {
			return conversation.Completion{}, protocolError("calls[%d] (%s): arguments do not match the parameters schema: %v", index, call.Name, validationError)
		}
		completion.ToolCalls = append(completion.ToolCalls, conversation.ToolCall{
			Identifier: NewCallIdentifier(),
			Name:       call.Name,
			Arguments:  arguments,
		})
	}
	return completion, nil
}

// normaliseArguments accepts the arguments as an object or as a JSON-encoded string of an
// object, and returns the compact object.
func normaliseArguments(raw json.RawMessage) (json.RawMessage, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return json.RawMessage(`{}`), nil
	}
	if trimmed[0] == '"' {
		var encoded string
		if decodeError := json.Unmarshal(trimmed, &encoded); decodeError != nil {
			return nil, fmt.Errorf(`"arguments" is not a valid JSON string: %v`, decodeError)
		}
		trimmed = bytes.TrimSpace([]byte(encoded))
		if len(trimmed) == 0 {
			return json.RawMessage(`{}`), nil
		}
	}
	if trimmed[0] != '{' {
		return nil, fmt.Errorf(`"arguments" must be a JSON object`)
	}
	var compacted bytes.Buffer
	if compactError := json.Compact(&compacted, trimmed); compactError != nil {
		return nil, fmt.Errorf(`"arguments" is not valid JSON: %v`, compactError)
	}
	return json.RawMessage(compacted.Bytes()), nil
}

// extractObject finds the JSON object in a text reply, tolerating code fences and
// surrounding prose.
func extractObject(text string) (json.RawMessage, bool) {
	trimmed := strings.TrimSpace(text)
	if strings.HasPrefix(trimmed, "```") {
		trimmed = strings.TrimPrefix(trimmed, "```json")
		trimmed = strings.TrimPrefix(trimmed, "```")
		trimmed = strings.TrimSuffix(strings.TrimSpace(trimmed), "```")
		trimmed = strings.TrimSpace(trimmed)
	}
	if json.Valid([]byte(trimmed)) && strings.HasPrefix(trimmed, "{") {
		return json.RawMessage(trimmed), true
	}
	start := strings.Index(trimmed, "{")
	end := strings.LastIndex(trimmed, "}")
	if start < 0 || end <= start {
		return nil, false
	}
	candidate := trimmed[start : end+1]
	if !json.Valid([]byte(candidate)) {
		return nil, false
	}
	return json.RawMessage(candidate), true
}

// RetryPrompt is the prompt for the single retry after a protocol error.
func RetryPrompt(rendered Rendered, failure *ProtocolError) string {
	return rendered.Prompt + "\n\nYour previous reply was rejected: " + failure.Reason +
		"\nReply again with exactly one JSON object in the required format."
}

// NewCallIdentifier returns a random tool call id.
func NewCallIdentifier() string {
	random := make([]byte, 12)
	_, _ = rand.Read(random)
	return "call_" + hex.EncodeToString(random)
}
