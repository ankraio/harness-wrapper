package backend

import (
	"context"
	"errors"
	"sort"
	"strings"
	"time"

	"github.com/ankraio/harness-wrapper/internal/conversation"
)

// DefaultModelAlias is the model id that means "the harness's own default model".
const DefaultModelAlias = "default"

// Registry routes model ids to the configured backends and bounds their concurrency.
type Registry struct {
	backends       map[string]Backend
	order          []string
	defaultBackend string
}

// Limits bounds how many requests one backend runs at once.
type Limits struct {
	MaximumConcurrency int
	// QueueTimeout is how long a request waits for a free slot before failing with
	// KindOverloaded.
	QueueTimeout time.Duration
}

// NewRegistry builds a registry. Each backend is wrapped with its concurrency limit.
// defaultBackend names the backend for model ids without a known prefix; it must be one of
// the given backends when any are given.
func NewRegistry(backends []Backend, limits map[string]Limits, defaultBackend string) (*Registry, error) {
	registry := &Registry{backends: map[string]Backend{}, defaultBackend: defaultBackend}
	for _, candidate := range backends {
		name := candidate.Name()
		if _, duplicate := registry.backends[name]; duplicate {
			return nil, errors.New("backend registered twice: " + name)
		}
		registry.backends[name] = limit(candidate, limits[name])
		registry.order = append(registry.order, name)
	}
	if len(backends) > 0 {
		if _, found := registry.backends[defaultBackend]; !found {
			return nil, errors.New("default backend is not enabled: " + defaultBackend)
		}
	}
	return registry, nil
}

// Names lists the enabled backends in registration order.
func (registry *Registry) Names() []string {
	return append([]string(nil), registry.order...)
}

// Backend returns an enabled backend by name.
func (registry *Registry) Backend(name string) (Backend, bool) {
	found, ok := registry.backends[name]
	return found, ok
}

// Resolve splits a client model id into a backend and the backend-local model. A model id
// "<backend>/<model>" selects that backend; "<backend>" alone selects its default model; any
// other id goes to the default backend unchanged. The local model is empty when the
// backend's default model should be used.
func (registry *Registry) Resolve(modelIdentifier string) (Backend, string, error) {
	modelIdentifier = strings.TrimSpace(modelIdentifier)
	if modelIdentifier == "" {
		return nil, "", NewError(KindInvalidRequest, "model is required; use <backend>/<model>, for example claude-code/sonnet")
	}
	prefix, rest, hasSlash := strings.Cut(modelIdentifier, "/")
	if KnownBackend(prefix) {
		selected, enabled := registry.backends[prefix]
		if !enabled {
			return nil, "", NewError(KindInvalidRequest, "backend %q is not enabled on this server", prefix)
		}
		if !hasSlash {
			return selected, "", nil
		}
		return selected, localModel(rest), nil
	}
	selected, enabled := registry.backends[registry.defaultBackend]
	if !enabled {
		return nil, "", NewError(KindInvalidRequest, "no backend is enabled on this server")
	}
	return selected, localModel(modelIdentifier), nil
}

// ModelIdentifiers lists every "<backend>/<model>" id the enabled backends advertise.
func (registry *Registry) ModelIdentifiers(ctx context.Context) []string {
	var identifiers []string
	for _, name := range registry.order {
		models := registry.backends[name].Models(ctx)
		sort.Strings(models)
		for _, model := range models {
			identifiers = append(identifiers, name+"/"+model)
		}
	}
	return identifiers
}

func localModel(model string) string {
	if model == DefaultModelAlias {
		return ""
	}
	return model
}

// KnownBackends lists every backend name this server can host, in default-preference order.
var KnownBackends = []string{"claude-code", "codex", "antigravity", "grok", "ollama"}

// KnownBackend reports whether name is a backend prefix this server understands.
func KnownBackend(name string) bool {
	for _, known := range KnownBackends {
		if known == name {
			return true
		}
	}
	return false
}

type limitedBackend struct {
	Backend
	slots        chan struct{}
	queueTimeout time.Duration
}

type limitedStreamingBackend struct {
	*limitedBackend
	streaming StreamingBackend
}

func limit(inner Backend, limits Limits) Backend {
	concurrency := limits.MaximumConcurrency
	if concurrency <= 0 {
		concurrency = 1
	}
	limited := &limitedBackend{Backend: inner, slots: make(chan struct{}, concurrency), queueTimeout: limits.QueueTimeout}
	if streaming, ok := inner.(StreamingBackend); ok {
		return &limitedStreamingBackend{limitedBackend: limited, streaming: streaming}
	}
	return limited
}

func (limited *limitedBackend) acquire(ctx context.Context) (func(), error) {
	waitContext := ctx
	if limited.queueTimeout > 0 {
		var cancel context.CancelFunc
		waitContext, cancel = context.WithTimeout(ctx, limited.queueTimeout)
		defer cancel()
	}
	select {
	case limited.slots <- struct{}{}:
		return func() { <-limited.slots }, nil
	case <-waitContext.Done():
		if ctx.Err() != nil {
			return nil, AsError(ctx.Err())
		}
		return nil, NewError(KindOverloaded, "backend %q is at its concurrency limit; retry later", limited.Name())
	}
}

func (limited *limitedBackend) Complete(ctx context.Context, request conversation.Request) (conversation.Completion, error) {
	release, acquireError := limited.acquire(ctx)
	if acquireError != nil {
		return conversation.Completion{}, acquireError
	}
	defer release()
	return limited.Backend.Complete(ctx, request)
}

func (limited *limitedStreamingBackend) Stream(ctx context.Context, request conversation.Request, emit func(conversation.Delta) error) (conversation.Completion, error) {
	release, acquireError := limited.acquire(ctx)
	if acquireError != nil {
		return conversation.Completion{}, acquireError
	}
	defer release()
	return limited.streaming.Stream(ctx, request, emit)
}
