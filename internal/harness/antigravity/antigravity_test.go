package antigravity_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/ankraio/harness-wrapper/internal/backend"
	"github.com/ankraio/harness-wrapper/internal/clibackend"
	"github.com/ankraio/harness-wrapper/internal/clirunner"
	"github.com/ankraio/harness-wrapper/internal/conversation"
	"github.com/ankraio/harness-wrapper/internal/harness/antigravity"
	"github.com/ankraio/harness-wrapper/internal/harness/harnesstest"
)

func newBackend() *clibackend.Backend {
	return clibackend.New(antigravity.Harness{APIKey: "AIzaTestKey0123456789"}, clirunner.Runner{Executable: "agy"}, nil)
}

func request() conversation.Request {
	return conversation.Request{
		Messages: []conversation.Message{{Role: conversation.RoleUser, Content: "Weather in Oslo?"}},
		Tools: []conversation.ToolDefinition{{
			Name:       "get_weather",
			Parameters: json.RawMessage(`{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}`),
		}},
	}
}

func TestToolCallAndDeniedTools(t *testing.T) {
	fake := harnesstest.Install(t, "agy", harnesstest.Output{Fixture: "antigravity-tool-call.json"})
	completion, completeError := newBackend().Complete(context.Background(), request())
	if completeError != nil {
		t.Fatalf("Complete: %v", completeError)
	}
	if len(completion.ToolCalls) != 1 || completion.ToolCalls[0].Name != "get_weather" {
		t.Fatalf("unexpected completion: %+v", completion)
	}
	arguments := fake.Arguments(1)
	var settings struct {
		ModelProvider  string `json:"modelProvider"`
		ToolPermission string `json:"toolPermission"`
		Permissions    struct {
			Deny []string `json:"deny"`
		} `json:"permissions"`
	}
	if decodeError := json.Unmarshal([]byte(harnesstest.ArgumentFollowing(arguments, "--settings")), &settings); decodeError != nil {
		t.Fatalf("settings are not JSON: %v", decodeError)
	}
	if settings.ModelProvider != "gemini" || settings.ToolPermission != "strict" {
		t.Errorf("unexpected settings: %+v", settings)
	}
	for _, action := range []string{"command(*)", "write_file(*)", "read_file(*)", "read_url(*)", "mcp(*)"} {
		found := false
		for _, denied := range settings.Permissions.Deny {
			found = found || denied == action
		}
		if !found {
			t.Errorf("%s is not denied", action)
		}
	}
	joined := strings.Join(arguments, "\n")
	printIndex := strings.Index(joined, "--print=")
	if printIndex < 0 || !strings.Contains(joined[printIndex:], "Weather in Oslo?") {
		t.Errorf("the prompt must be attached to --print as the last argument: %q", arguments)
	}
	if fake.Environment(1)["GEMINI_API_KEY"] != "AIzaTestKey0123456789" {
		t.Errorf("GEMINI_API_KEY not passed")
	}
}

func TestErrorStatusIsAnAuthenticationError(t *testing.T) {
	harnesstest.Install(t, "agy", harnesstest.Output{Fixture: "antigravity-authentication-error.json", ExitCode: 3})
	_, completeError := newBackend().Complete(context.Background(), request())
	var failure *backend.Error
	if !errors.As(completeError, &failure) || failure.Kind != backend.KindUpstreamAuthentication {
		t.Fatalf("expected an authentication error, got %v", completeError)
	}
}

func TestPromptTooLongIsRejectedBeforeRunning(t *testing.T) {
	fake := harnesstest.Install(t, "agy")
	long := conversation.Request{Messages: []conversation.Message{{Role: conversation.RoleUser, Content: strings.Repeat("x", antigravity.MaximumPromptBytes+1)}}}
	_, completeError := newBackend().Complete(context.Background(), long)
	var failure *backend.Error
	if !errors.As(completeError, &failure) || failure.Kind != backend.KindInvalidRequest {
		t.Fatalf("expected an invalid request, got %v", completeError)
	}
	if fake.Runs() != 0 {
		t.Errorf("the harness must not run")
	}
}
