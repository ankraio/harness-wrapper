package backend_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/ankraio/harness-wrapper/internal/backend"
	"github.com/ankraio/harness-wrapper/internal/conversation"
)

type stubBackend struct {
	name    string
	release chan struct{}
}

func (stub *stubBackend) Name() string                    { return stub.name }
func (stub *stubBackend) Ready(context.Context) error     { return nil }
func (stub *stubBackend) Models(context.Context) []string { return []string{"b", "a"} }
func (stub *stubBackend) Complete(ctx context.Context, request conversation.Request) (conversation.Completion, error) {
	if stub.release != nil {
		select {
		case <-stub.release:
		case <-ctx.Done():
			return conversation.Completion{}, ctx.Err()
		}
	}
	return conversation.Completion{Content: request.Model}, nil
}

func newRegistry(t *testing.T, limits map[string]backend.Limits, backends ...backend.Backend) *backend.Registry {
	t.Helper()
	registry, registryError := backend.NewRegistry(backends, limits, backends[0].Name())
	if registryError != nil {
		t.Fatalf("NewRegistry: %v", registryError)
	}
	return registry
}

func TestResolve(t *testing.T) {
	registry := newRegistry(t, nil, &stubBackend{name: "claude-code"}, &stubBackend{name: "ollama"})
	cases := []struct {
		model, wantBackend, wantModel string
	}{
		{"claude-code/sonnet", "claude-code", "sonnet"},
		{"claude-code", "claude-code", ""},
		{"claude-code/default", "claude-code", ""},
		{"ollama/hf.co/org/model:q4", "ollama", "hf.co/org/model:q4"},
		{"opus", "claude-code", "opus"},
		{"someone/else", "claude-code", "someone/else"},
	}
	for _, testCase := range cases {
		selected, model, resolveError := registry.Resolve(testCase.model)
		if resolveError != nil {
			t.Fatalf("Resolve(%q): %v", testCase.model, resolveError)
		}
		if selected.Name() != testCase.wantBackend || model != testCase.wantModel {
			t.Errorf("Resolve(%q) = %s, %q", testCase.model, selected.Name(), model)
		}
	}
	for _, model := range []string{"", "codex/gpt", "grok"} {
		_, _, resolveError := registry.Resolve(model)
		var failure *backend.Error
		if !errors.As(resolveError, &failure) || failure.Kind != backend.KindInvalidRequest {
			t.Errorf("Resolve(%q) should be an invalid request, got %v", model, resolveError)
		}
	}
	identifiers := registry.ModelIdentifiers(context.Background())
	if len(identifiers) != 4 || identifiers[0] != "claude-code/a" || identifiers[3] != "ollama/b" {
		t.Errorf("unexpected identifiers %v", identifiers)
	}
}

func TestRegistryRejectsBadConfiguration(t *testing.T) {
	if _, registryError := backend.NewRegistry([]backend.Backend{&stubBackend{name: "codex"}}, nil, "ollama"); registryError == nil {
		t.Errorf("a default backend that is not enabled must be rejected")
	}
	if _, registryError := backend.NewRegistry([]backend.Backend{&stubBackend{name: "codex"}, &stubBackend{name: "codex"}}, nil, "codex"); registryError == nil {
		t.Errorf("duplicate backends must be rejected")
	}
}

func TestConcurrencyLimit(t *testing.T) {
	release := make(chan struct{})
	registry := newRegistry(t, map[string]backend.Limits{"codex": {MaximumConcurrency: 1, QueueTimeout: 50 * time.Millisecond}},
		&stubBackend{name: "codex", release: release})
	selected, _, _ := registry.Resolve("codex/x")
	done := make(chan error, 1)
	go func() {
		_, completeError := selected.Complete(context.Background(), conversation.Request{})
		done <- completeError
	}()
	time.Sleep(20 * time.Millisecond)
	_, completeError := selected.Complete(context.Background(), conversation.Request{})
	var failure *backend.Error
	if !errors.As(completeError, &failure) || failure.Kind != backend.KindOverloaded {
		t.Fatalf("expected overloaded while the slot is taken, got %v", completeError)
	}
	close(release)
	if firstError := <-done; firstError != nil {
		t.Fatalf("first request: %v", firstError)
	}
	if _, completeError := selected.Complete(context.Background(), conversation.Request{}); completeError != nil {
		t.Fatalf("the slot must be released: %v", completeError)
	}
}

func TestAsError(t *testing.T) {
	if backend.AsError(context.DeadlineExceeded).Kind != backend.KindTimeout {
		t.Errorf("deadline must map to timeout")
	}
	if backend.AsError(errors.New("boom")).Kind != backend.KindUpstream {
		t.Errorf("unknown errors map to upstream")
	}
}
