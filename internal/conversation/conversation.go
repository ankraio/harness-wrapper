// Package conversation holds the API-neutral request and completion types that every
// backend consumes and produces. The OpenAI and Anthropic surfaces translate to and from
// these types, so a backend never sees either wire format.
package conversation

import "encoding/json"

// Role is the author of a message.
type Role string

// Roles a message can carry.
const (
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
	RoleTool      Role = "tool"
)

// Message is one turn of the conversation.
type Message struct {
	Role Role
	// Content is the text of the message. For a tool message it is the tool result.
	Content string
	// ToolCalls are the calls an assistant message requested.
	ToolCalls []ToolCall
	// ToolCallIdentifier links a tool message to the call it answers.
	ToolCallIdentifier string
	// ToolName is the name of the tool a tool message answers, when the client sent it.
	ToolName string
	// IsError marks a tool result the client reported as a failure.
	IsError bool
}

// ToolDefinition is a function the client declares and executes itself.
type ToolDefinition struct {
	Name        string
	Description string
	// Parameters is the JSON schema of the arguments object.
	Parameters json.RawMessage
}

// ToolChoiceMode says whether and which tools the model may call.
type ToolChoiceMode string

// Tool choice modes, normalised from both API surfaces.
const (
	ToolChoiceAuto     ToolChoiceMode = "auto"
	ToolChoiceNone     ToolChoiceMode = "none"
	ToolChoiceRequired ToolChoiceMode = "required"
	ToolChoiceFunction ToolChoiceMode = "function"
)

// ToolChoice constrains tool use for one request.
type ToolChoice struct {
	Mode ToolChoiceMode
	// FunctionName is set when Mode is ToolChoiceFunction.
	FunctionName string
}

// ToolCall is a call the model requested. The server never executes it.
type ToolCall struct {
	Identifier string
	Name       string
	// Arguments is a JSON object.
	Arguments json.RawMessage
}

// Request is a backend-neutral completion request.
type Request struct {
	// Model is the backend-local model id, without the backend prefix. Empty means the
	// backend's default.
	Model       string
	System      string
	Messages    []Message
	Tools       []ToolDefinition
	ToolChoice  ToolChoice
	MaxTokens   int
	Temperature *float64
}

// FinishReason says why the model stopped.
type FinishReason string

// Finish reasons, mapped to each API's vocabulary by the server.
const (
	FinishStop      FinishReason = "stop"
	FinishToolCalls FinishReason = "tool_calls"
	FinishLength    FinishReason = "length"
)

// Usage counts tokens when the backend reports them.
type Usage struct {
	InputTokens  int
	OutputTokens int
}

// Completion is the backend's answer.
type Completion struct {
	Content      string
	ToolCalls    []ToolCall
	FinishReason FinishReason
	Usage        Usage
}

// Delta is an incremental piece of a streamed completion.
type Delta struct {
	Content  string
	ToolCall *ToolCall
}

// ToolsActive reports whether the request lets the model call tools.
func (request Request) ToolsActive() bool {
	return len(request.Tools) > 0 && request.ToolChoice.Mode != ToolChoiceNone
}
