package config_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ankraio/harness-wrapper/internal/config"
)

func lookup(variables map[string]string) config.Lookup {
	return func(name string) (string, bool) {
		value, present := variables[name]
		return value, present
	}
}

const key = "0123456789abcdef0123"

func TestRefusesToStartWithoutAPIKey(t *testing.T) {
	_, loadError := config.Load(lookup(map[string]string{"ANTHROPIC_API_KEY": "x"}))
	if !errors.Is(loadError, config.ErrMissingAPIKey) {
		t.Fatalf("expected ErrMissingAPIKey, got %v", loadError)
	}
	if _, loadError := config.Load(lookup(map[string]string{"HARNESS_WRAPPER_ALLOW_UNAUTHENTICATED": "false"})); !errors.Is(loadError, config.ErrMissingAPIKey) {
		t.Fatalf("an explicit false must still refuse, got %v", loadError)
	}
	configuration, loadError := config.Load(lookup(map[string]string{"HARNESS_WRAPPER_ALLOW_UNAUTHENTICATED": "true"}))
	if loadError != nil || !configuration.AllowUnauthenticated {
		t.Fatalf("explicit unauthenticated mode must start: %v", loadError)
	}
}

func TestRejectsShortAPIKey(t *testing.T) {
	_, loadError := config.Load(lookup(map[string]string{"HARNESS_WRAPPER_API_KEY": "short"}))
	if loadError == nil || !strings.Contains(loadError.Error(), "at least 16") {
		t.Fatalf("expected a length error, got %v", loadError)
	}
}

func TestBackendsFollowCredentials(t *testing.T) {
	configuration, loadError := config.Load(lookup(map[string]string{
		"HARNESS_WRAPPER_API_KEY":               key,
		"OPENAI_API_KEY":                        "sk-openai",
		"OLLAMA_BASE_URL":                       "http://ollama:11434/",
		"HARNESS_WRAPPER_OLLAMA_DEFAULT_MODEL":  "qwen3:8b",
		"HARNESS_WRAPPER_CODEX_MAX_CONCURRENCY": "2",
		"HARNESS_WRAPPER_REQUEST_TIMEOUT":       "90s",
		"HARNESS_WRAPPER_CORS_ALLOWED_ORIGINS":  "https://a.example, https://b.example",
		"HARNESS_WRAPPER_CLAUDE_CODE_MODELS":    "claude-sonnet-x, claude-opus-y",
	}))
	if loadError != nil {
		t.Fatalf("Load: %v", loadError)
	}
	var names []string
	for _, enabled := range configuration.Enabled() {
		names = append(names, enabled.Name)
	}
	if strings.Join(names, ",") != "codex,ollama" {
		t.Fatalf("unexpected enabled backends %v", names)
	}
	if configuration.DefaultBackend != "codex" {
		t.Errorf("default backend should be the first enabled one, got %s", configuration.DefaultBackend)
	}
	enabled := configuration.Enabled()
	if enabled[0].APIKey != "sk-openai" || enabled[0].MaximumConcurrency != 2 {
		t.Errorf("unexpected codex configuration %+v", enabled[0])
	}
	if enabled[1].BaseURL != "http://ollama:11434" || enabled[1].DefaultModel != "qwen3:8b" {
		t.Errorf("unexpected ollama configuration %+v", enabled[1])
	}
	if configuration.RequestTimeout != 90*time.Second || len(configuration.CORSAllowedOrigins) != 2 {
		t.Errorf("unexpected general configuration %+v", configuration)
	}
}

func TestInvalidConfiguration(t *testing.T) {
	cases := map[string]map[string]string{
		"enabled without credential": {"HARNESS_WRAPPER_GROK_ENABLED": "true"},
		"default not enabled":        {"ANTHROPIC_API_KEY": "x", "HARNESS_WRAPPER_DEFAULT_BACKEND": "codex"},
		"unknown default":            {"ANTHROPIC_API_KEY": "x", "HARNESS_WRAPPER_DEFAULT_BACKEND": "gpt"},
		"bad duration":               {"HARNESS_WRAPPER_REQUEST_TIMEOUT": "soon"},
		"bad boolean":                {"HARNESS_WRAPPER_CODEX_ENABLED": "maybe"},
		"bad grok mode":              {"HARNESS_WRAPPER_GROK_MODE": "tui"},
		"bad log level":              {"HARNESS_WRAPPER_LOG_LEVEL": "loud"},
	}
	for name, variables := range cases {
		variables["HARNESS_WRAPPER_API_KEY"] = key
		if _, loadError := config.Load(lookup(variables)); loadError == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
}

func TestGrokAPIMode(t *testing.T) {
	configuration, loadError := config.Load(lookup(map[string]string{
		"HARNESS_WRAPPER_API_KEY": key, "XAI_API_KEY": "xai-x", "HARNESS_WRAPPER_GROK_MODE": "api",
	}))
	if loadError != nil {
		t.Fatalf("Load: %v", loadError)
	}
	grok := configuration.Enabled()[0]
	if grok.Mode != "api" || grok.BaseURL != "https://api.x.ai/v1" {
		t.Fatalf("unexpected grok configuration %+v", grok)
	}
}
