package grok_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/ankraio/harness-wrapper/internal/backend"
	"github.com/ankraio/harness-wrapper/internal/clibackend"
	"github.com/ankraio/harness-wrapper/internal/clirunner"
	"github.com/ankraio/harness-wrapper/internal/conversation"
	"github.com/ankraio/harness-wrapper/internal/harness/grok"
	"github.com/ankraio/harness-wrapper/internal/harness/harnesstest"
)

func newBackend() *clibackend.Backend {
	return clibackend.New(grok.Harness{APIKey: "xai-test-key-0123456789"}, clirunner.Runner{Executable: "grok"}, nil)
}

func request() conversation.Request {
	return conversation.Request{
		System:   "Be brief.",
		Messages: []conversation.Message{{Role: conversation.RoleUser, Content: "Weather in Oslo?"}},
		Tools: []conversation.ToolDefinition{{
			Name:       "get_weather",
			Parameters: json.RawMessage(`{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}`),
		}},
	}
}

func TestMessageEnvelopeAndDenyAll(t *testing.T) {
	fake := harnesstest.Install(t, "grok", harnesstest.Output{Fixture: "grok-text.json"})
	completion, completeError := newBackend().Complete(context.Background(), request())
	if completeError != nil {
		t.Fatalf("Complete: %v", completeError)
	}
	if completion.Content != "It is sunny in Oslo." || completion.FinishReason != conversation.FinishStop {
		t.Fatalf("unexpected completion: %+v", completion)
	}
	arguments := fake.Arguments(1)
	if harnesstest.ArgumentFollowing(arguments, "--deny") != "*" {
		t.Errorf("every tool must be denied: %q", arguments)
	}
	if harnesstest.ArgumentFollowing(arguments, "--disallowed-tools") != grok.DisallowedTools {
		t.Errorf("built-in tools must be removed: %q", arguments)
	}
	for _, flag := range []string{"--disable-web-search", "--no-subagents", "--no-auto-update", "--verbatim"} {
		if !harnesstest.Contains(arguments, flag) {
			t.Errorf("missing %s", flag)
		}
	}
	if harnesstest.ArgumentFollowing(arguments, "--prompt-file") == "" {
		t.Errorf("the prompt must be passed as a file")
	}
	environment := fake.Environment(1)
	if environment["XAI_API_KEY"] != "xai-test-key-0123456789" || environment["GROK_MEMORY"] != "0" {
		t.Errorf("unexpected environment")
	}
}

func TestErrorObject(t *testing.T) {
	harnesstest.Install(t, "grok", harnesstest.Output{Fixture: "grok-error.json", ExitCode: 1})
	_, completeError := newBackend().Complete(context.Background(), request())
	var failure *backend.Error
	if !errors.As(completeError, &failure) || failure.Kind != backend.KindUpstreamAuthentication {
		t.Fatalf("expected an authentication error, got %v", completeError)
	}
}
