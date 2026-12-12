package toolprotocol_test

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ankraio/harness-wrapper/internal/conversation"
	"github.com/ankraio/harness-wrapper/internal/toolprotocol"
)

var tools = []conversation.ToolDefinition{
	{
		Name:        "get_weather",
		Description: "Current weather for a city",
		Parameters:  json.RawMessage(`{"type":"object","properties":{"city":{"type":"string"},"unit":{"enum":["c","f"]}},"required":["city"],"additionalProperties":false}`),
	},
	{Name: "list_files"},
}

func toolRequest(choice conversation.ToolChoice) conversation.Request {
	return conversation.Request{
		System: "You are a weather bot.",
		Messages: []conversation.Message{
			{Role: conversation.RoleUser, Content: "Weather in Oslo?"},
			{Role: conversation.RoleAssistant, ToolCalls: []conversation.ToolCall{{Identifier: "call_1", Name: "get_weather", Arguments: json.RawMessage(`{"city":"Oslo"}`)}}},
			{Role: conversation.RoleTool, ToolCallIdentifier: "call_1", ToolName: "get_weather", Content: "12C and sunny"},
		},
		Tools:      tools,
		ToolChoice: choice,
	}
}

func compile(t *testing.T) *toolprotocol.Toolset {
	t.Helper()
	toolset, compileError := toolprotocol.CompileTools(tools)
	if compileError != nil {
		t.Fatalf("CompileTools: %v", compileError)
	}
	return toolset
}

func TestRenderSeparateSystemPrompt(t *testing.T) {
	request := toolRequest(conversation.ToolChoice{Mode: conversation.ToolChoiceAuto})
	rendered := toolprotocol.Render(request, compile(t), toolprotocol.RenderOptions{SeparateSystemPrompt: true})
	for _, expected := range []string{"You are a weather bot.", "### get_weather", "Current weather for a city", `"required":["city"]`, "### list_files", `"type":"tool_calls"`} {
		if !strings.Contains(rendered.SystemPrompt, expected) {
			t.Errorf("system prompt lacks %q", expected)
		}
	}
	for _, expected := range []string{"<user>\nWeather in Oslo?", `<assistant_tool_call id="call_1" name="get_weather">` + "\n" + `{"city":"Oslo"}`, `<tool_result id="call_1" name="get_weather">` + "\n12C and sunny"} {
		if !strings.Contains(rendered.Prompt, expected) {
			t.Errorf("prompt lacks %q:\n%s", expected, rendered.Prompt)
		}
	}
	var schema struct {
		Properties struct {
			Type  struct{ Enum []string } `json:"type"`
			Calls struct {
				Items struct {
					Properties struct {
						Name struct{ Enum []string } `json:"name"`
					} `json:"properties"`
				} `json:"items"`
			} `json:"calls"`
		} `json:"properties"`
	}
	if decodeError := json.Unmarshal(rendered.Schema, &schema); decodeError != nil {
		t.Fatalf("schema: %v", decodeError)
	}
	if strings.Join(schema.Properties.Type.Enum, ",") != "message,tool_calls" {
		t.Errorf("unexpected type enum %v", schema.Properties.Type.Enum)
	}
	if strings.Join(schema.Properties.Calls.Items.Properties.Name.Enum, ",") != "get_weather,list_files" {
		t.Errorf("unexpected name enum %v", schema.Properties.Calls.Items.Properties.Name.Enum)
	}
}

func TestRenderInlinesSystemPromptAndConstrainsChoice(t *testing.T) {
	request := toolRequest(conversation.ToolChoice{Mode: conversation.ToolChoiceFunction, FunctionName: "get_weather"})
	rendered := toolprotocol.Render(request, compile(t), toolprotocol.RenderOptions{})
	if rendered.SystemPrompt != "" || !strings.HasPrefix(rendered.Prompt, "<system>\n") {
		t.Fatalf("the system prompt must be inlined")
	}
	if !strings.Contains(rendered.Prompt, `every call must use the tool "get_weather"`) {
		t.Errorf("the forced tool is not stated")
	}
	if !strings.Contains(string(rendered.Schema), `"enum":["tool_calls"]`) || strings.Contains(string(rendered.Schema), "list_files") {
		t.Errorf("schema must only allow tool_calls of get_weather: %s", rendered.Schema)
	}
}

func TestRenderPlainSingleMessage(t *testing.T) {
	request := conversation.Request{Messages: []conversation.Message{{Role: conversation.RoleUser, Content: "Hi"}}}
	rendered := toolprotocol.Render(request, nil, toolprotocol.RenderOptions{SeparateSystemPrompt: true})
	if rendered.Prompt != "Hi" || rendered.Schema != nil {
		t.Fatalf("a single plain message is sent as is: %+v", rendered)
	}
	request.ToolChoice = conversation.ToolChoice{Mode: conversation.ToolChoiceNone}
	request.Tools = tools
	if rendered := toolprotocol.Render(request, nil, toolprotocol.RenderOptions{}); rendered.Schema != nil {
		t.Fatalf("tool_choice none renders no schema")
	}
}

func TestParse(t *testing.T) {
	toolset := compile(t)
	auto := toolRequest(conversation.ToolChoice{Mode: conversation.ToolChoiceAuto})
	cases := []struct {
		name        string
		output      toolprotocol.Output
		request     conversation.Request
		wantCalls   int
		wantContent string
		wantReason  string
	}{
		{name: "message", output: toolprotocol.Output{Text: `{"type":"message","content":"Sunny.","calls":[]}`}, request: auto, wantContent: "Sunny."},
		{name: "string arguments", output: toolprotocol.Output{Text: `{"type":"tool_calls","content":null,"calls":[{"name":"get_weather","arguments":"{\"city\":\"Bergen\"}"}]}`}, request: auto, wantCalls: 1},
		{name: "object arguments", output: toolprotocol.Output{Structured: json.RawMessage(`{"type":"tool_calls","calls":[{"name":"get_weather","arguments":{"city":"Bergen","unit":"c"}},{"name":"list_files","arguments":""}]}`)}, request: auto, wantCalls: 2},
		{name: "code fence and prose", output: toolprotocol.Output{Text: "Here you go:\n```json\n{\"type\":\"message\",\"content\":\"ok\",\"calls\":[]}\n```"}, request: auto, wantContent: "ok"},
		{name: "not json", output: toolprotocol.Output{Text: "Sunny today"}, request: auto, wantReason: "not a JSON object"},
		{name: "bad type", output: toolprotocol.Output{Text: `{"type":"answer","content":"x","calls":[]}`}, request: auto, wantReason: `"type" must be`},
		{name: "unknown tool", output: toolprotocol.Output{Text: `{"type":"tool_calls","content":null,"calls":[{"name":"rm_rf","arguments":"{}"}]}`}, request: auto, wantReason: "not one of the client's tools"},
		{name: "schema violation", output: toolprotocol.Output{Text: `{"type":"tool_calls","content":null,"calls":[{"name":"get_weather","arguments":"{\"city\":5}"}]}`}, request: auto, wantReason: "do not match the parameters schema"},
		{name: "missing required", output: toolprotocol.Output{Text: `{"type":"tool_calls","content":null,"calls":[{"name":"get_weather","arguments":"{}"}]}`}, request: auto, wantReason: "city"},
		{name: "extra property", output: toolprotocol.Output{Text: `{"type":"tool_calls","content":null,"calls":[{"name":"get_weather","arguments":"{\"city\":\"Oslo\",\"rm\":true}"}]}`}, request: auto, wantReason: "do not match"},
		{name: "arguments not object", output: toolprotocol.Output{Text: `{"type":"tool_calls","content":null,"calls":[{"name":"get_weather","arguments":"[1]"}]}`}, request: auto, wantReason: "must be a JSON object"},
		{name: "empty calls", output: toolprotocol.Output{Text: `{"type":"tool_calls","content":null,"calls":[]}`}, request: auto, wantReason: "at least one call"},
		{name: "message without content", output: toolprotocol.Output{Text: `{"type":"message","content":null,"calls":[]}`}, request: auto, wantReason: `"content" must be a string`},
		{name: "required but message", output: toolprotocol.Output{Text: `{"type":"message","content":"no","calls":[]}`}, request: toolRequest(conversation.ToolChoice{Mode: conversation.ToolChoiceRequired}), wantReason: "requires a tool call"},
		{name: "forced other tool", output: toolprotocol.Output{Text: `{"type":"tool_calls","content":null,"calls":[{"name":"list_files","arguments":"{}"}]}`}, request: toolRequest(conversation.ToolChoice{Mode: conversation.ToolChoiceFunction, FunctionName: "get_weather"}), wantReason: "requires the tool"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			completion, parseError := toolprotocol.Parse(testCase.output, testCase.request, toolset)
			if testCase.wantReason != "" {
				var protocolFailure *toolprotocol.ProtocolError
				if !errors.As(parseError, &protocolFailure) || !strings.Contains(protocolFailure.Reason, testCase.wantReason) {
					t.Fatalf("want protocol error containing %q, got %v", testCase.wantReason, parseError)
				}
				return
			}
			if parseError != nil {
				t.Fatalf("Parse: %v", parseError)
			}
			if len(completion.ToolCalls) != testCase.wantCalls || completion.Content != testCase.wantContent {
				t.Fatalf("unexpected completion %+v", completion)
			}
			if testCase.wantCalls > 0 {
				if completion.FinishReason != conversation.FinishToolCalls {
					t.Errorf("finish reason %s", completion.FinishReason)
				}
				if completion.ToolCalls[0].Identifier == completion.ToolCalls[len(completion.ToolCalls)-1].Identifier && testCase.wantCalls > 1 {
					t.Errorf("call ids must be unique")
				}
				var arguments map[string]any
				if json.Unmarshal(completion.ToolCalls[0].Arguments, &arguments) != nil {
					t.Errorf("arguments must be a JSON object: %s", completion.ToolCalls[0].Arguments)
				}
			}
		})
	}
}

func TestParsePlainPassesTextThrough(t *testing.T) {
	completion, parseError := toolprotocol.Parse(toolprotocol.Output{Text: "{not json} just text"}, conversation.Request{}, nil)
	if parseError != nil || completion.Content != "{not json} just text" {
		t.Fatalf("plain text must pass through: %+v %v", completion, parseError)
	}
}

func TestRetryPromptCarriesTheReason(t *testing.T) {
	retry := toolprotocol.RetryPrompt(toolprotocol.Rendered{Prompt: "original"}, &toolprotocol.ProtocolError{Reason: "bad arguments"})
	if !strings.HasPrefix(retry, "original") || !strings.Contains(retry, "bad arguments") {
		t.Fatalf("unexpected retry prompt %q", retry)
	}
}

func TestCompileToolsRejectsBadDeclarations(t *testing.T) {
	secret := filepath.Join(t.TempDir(), "secret.json")
	if writeError := os.WriteFile(secret, []byte(`{"type":"string"}`), 0o600); writeError != nil {
		t.Fatal(writeError)
	}
	cases := map[string][]conversation.ToolDefinition{
		"bad name":       {{Name: "has space"}},
		"duplicate":      {{Name: "a"}, {Name: "a"}},
		"invalid schema": {{Name: "a", Parameters: json.RawMessage(`{"type":12}`)}},
		"not an object":  {{Name: "a", Parameters: json.RawMessage(`"string"`)}},
		"file reference": {{Name: "a", Parameters: json.RawMessage(`{"$ref":"file://` + secret + `"}`)}},
		"url reference":  {{Name: "a", Parameters: json.RawMessage(`{"$ref":"https://example.com/schema.json"}`)}},
	}
	for name, definitions := range cases {
		_, compileError := toolprotocol.CompileTools(definitions)
		if compileError == nil {
			t.Errorf("%s: expected an error", name)
			continue
		}
		if strings.HasSuffix(name, "reference") && !strings.Contains(compileError.Error(), "external schema references are not allowed") {
			t.Errorf("%s: the reference must be refused by the loader, got %v", name, compileError)
		}
	}
}
