package toolprotocol

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/ankraio/harness-wrapper/internal/conversation"
)

// RenderOptions describes what the harness accepts.
type RenderOptions struct {
	// SeparateSystemPrompt is true when the harness takes a system prompt flag. When false
	// the system prompt is placed at the top of the prompt.
	SeparateSystemPrompt bool
}

// Rendered is what a harness receives for one run.
type Rendered struct {
	// SystemPrompt is the system prompt for the harness's flag; empty when it was inlined.
	SystemPrompt string
	// Prompt is the user prompt.
	Prompt string
	// Schema is the JSON schema of the envelope, or nil when the request has no active
	// tools and the harness should answer in plain text.
	Schema json.RawMessage
}

const harnessPreamble = "You are the model behind a chat completion API. You have no tools of your own in this session: " +
	"do not try to run commands, read or write files, search, or browse. Answer from the conversation alone."

const envelopeInstructions = `Answer with exactly one JSON object and nothing else: no prose and no code fences. It has three fields:
- "type": "message" to answer in text, or "tool_calls" to ask the client to run one or more of its tools.
- "content": your answer as a string when "type" is "message"; null when "type" is "tool_calls".
- "calls": [] when "type" is "message"; otherwise a list of {"name": <tool name>, "arguments": <the arguments object, encoded as a JSON string>}.

Examples:
{"type":"message","content":"Hello! How can I help?","calls":[]}
{"type":"tool_calls","content":null,"calls":[{"name":"get_weather","arguments":"{\"city\":\"Oslo\"}"}]}

The client runs the tools and sends their results back to you in a later turn. Arguments must satisfy the tool's parameters schema. Call a tool only when you need its result; when the conversation already holds the result you need, answer with a message.`

// Render turns a request into the prompt, system prompt and envelope schema for one
// harness run.
func Render(request conversation.Request, toolset *Toolset, options RenderOptions) Rendered {
	var system strings.Builder
	system.WriteString(harnessPreamble)
	if strings.TrimSpace(request.System) != "" {
		system.WriteString("\n\nInstructions from the client:\n")
		system.WriteString(strings.TrimSpace(request.System))
	}

	var schema json.RawMessage
	if request.ToolsActive() && toolset != nil {
		system.WriteString("\n\n")
		system.WriteString(envelopeInstructions)
		if constraint := choiceConstraint(request.ToolChoice); constraint != "" {
			system.WriteString("\n")
			system.WriteString(constraint)
		}
		system.WriteString("\n\nThe client's tools:")
		for _, definition := range toolset.Definitions() {
			system.WriteString("\n\n### ")
			system.WriteString(definition.Name)
			if description := strings.TrimSpace(definition.Description); description != "" {
				system.WriteString("\n")
				system.WriteString(description)
			}
			system.WriteString("\nParameters schema: ")
			system.Write(compactJSON(definition.Parameters))
		}
		schema = EnvelopeSchema(toolset, request.ToolChoice)
	}

	prompt := renderConversation(request.Messages, schema != nil)
	rendered := Rendered{Prompt: prompt, Schema: schema}
	if options.SeparateSystemPrompt {
		rendered.SystemPrompt = system.String()
	} else {
		rendered.Prompt = "<system>\n" + system.String() + "\n</system>\n\n" + prompt
	}
	return rendered
}

func choiceConstraint(choice conversation.ToolChoice) string {
	switch choice.Mode {
	case conversation.ToolChoiceRequired:
		return `For this reply "type" must be "tool_calls".`
	case conversation.ToolChoiceFunction:
		return fmt.Sprintf(`For this reply "type" must be "tool_calls" and every call must use the tool %q.`, choice.FunctionName)
	default:
		return ""
	}
}

func renderConversation(messages []conversation.Message, structured bool) string {
	if len(messages) == 1 && messages[0].Role == conversation.RoleUser && !structured {
		return messages[0].Content
	}
	var builder strings.Builder
	builder.WriteString("<conversation>\n")
	for _, message := range messages {
		switch message.Role {
		case conversation.RoleUser:
			writeBlock(&builder, "<user>", "</user>", message.Content)
		case conversation.RoleAssistant:
			if strings.TrimSpace(message.Content) != "" {
				writeBlock(&builder, "<assistant>", "</assistant>", message.Content)
			}
			for _, call := range message.ToolCalls {
				opening := fmt.Sprintf("<assistant_tool_call id=%q name=%q>", call.Identifier, call.Name)
				writeBlock(&builder, opening, "</assistant_tool_call>", string(compactJSON(call.Arguments)))
			}
		case conversation.RoleTool:
			attributes := fmt.Sprintf("id=%q", message.ToolCallIdentifier)
			if message.ToolName != "" {
				attributes += fmt.Sprintf(" name=%q", message.ToolName)
			}
			if message.IsError {
				attributes += ` is_error="true"`
			}
			writeBlock(&builder, "<tool_result "+attributes+">", "</tool_result>", message.Content)
		}
	}
	builder.WriteString("</conversation>\n\n")
	if structured {
		builder.WriteString("Write the assistant's next reply as one JSON object in the format described in the system instructions.")
	} else {
		builder.WriteString("Write the assistant's next reply as plain text.")
	}
	return builder.String()
}

func writeBlock(builder *strings.Builder, opening, closing, body string) {
	builder.WriteString(opening)
	builder.WriteString("\n")
	builder.WriteString(body)
	builder.WriteString("\n")
	builder.WriteString(closing)
	builder.WriteString("\n")
}

func compactJSON(raw json.RawMessage) []byte {
	if len(raw) == 0 {
		return []byte("{}")
	}
	var buffer strings.Builder
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	var value any
	if json.Unmarshal(raw, &value) != nil || encoder.Encode(value) != nil {
		return raw
	}
	return []byte(strings.TrimSpace(buffer.String()))
}

// EnvelopeSchema is the JSON schema of the reply envelope. It is written to be accepted by
// strict structured-output modes: every property is required, no additional properties are
// allowed, and tool arguments travel as a JSON-encoded string.
func EnvelopeSchema(toolset *Toolset, choice conversation.ToolChoice) json.RawMessage {
	types := []string{"message", "tool_calls"}
	if choice.Mode == conversation.ToolChoiceRequired || choice.Mode == conversation.ToolChoiceFunction {
		types = []string{"tool_calls"}
	}
	var names []string
	if choice.Mode == conversation.ToolChoiceFunction {
		names = []string{choice.FunctionName}
	} else {
		for _, definition := range toolset.Definitions() {
			names = append(names, definition.Name)
		}
	}
	schema := map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"required":             []string{"type", "content", "calls"},
		"properties": map[string]any{
			"type":    map[string]any{"type": "string", "enum": types},
			"content": map[string]any{"type": []string{"string", "null"}},
			"calls": map[string]any{
				"type": "array",
				"items": map[string]any{
					"type":                 "object",
					"additionalProperties": false,
					"required":             []string{"name", "arguments"},
					"properties": map[string]any{
						"name":      map[string]any{"type": "string", "enum": names},
						"arguments": map[string]any{"type": "string", "description": "The arguments object encoded as a JSON string."},
					},
				},
			},
		},
	}
	encoded, _ := json.Marshal(schema)
	return encoded
}
