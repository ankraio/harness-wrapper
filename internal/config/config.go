// Package config reads the server configuration from environment variables.
package config

import (
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/ankraio/harness-wrapper/internal/backend"
)

// MinimumAPIKeyLength is the shortest HARNESS_WRAPPER_API_KEY the server accepts.
const MinimumAPIKeyLength = 16

// ErrMissingAPIKey is returned when no API key is set and unauthenticated mode was not
// requested explicitly.
var ErrMissingAPIKey = errors.New("HARNESS_WRAPPER_API_KEY is not set: set it to a random secret of at least 16 characters, " +
	"or set HARNESS_WRAPPER_ALLOW_UNAUTHENTICATED=true to run without authentication on a network only you can reach")

// Config is the server configuration.
type Config struct {
	ListenAddress        string
	APIKey               string
	AllowUnauthenticated bool
	DefaultBackend       string
	RequestTimeout       time.Duration
	QueueTimeout         time.Duration
	ShutdownTimeout      time.Duration
	MaximumRequestBytes  int64
	CORSAllowedOrigins   []string
	LogLevel             slog.Level
	WorkDirectory        string
	Backends             []Backend
}

// Backend configures one backend.
type Backend struct {
	Name               string
	Enabled            bool
	APIKey             string
	BaseURL            string
	Executable         string
	DefaultModel       string
	Models             []string
	MaximumConcurrency int
	// Mode is "cli" or "api"; only the grok backend has an API mode.
	Mode string
}

// Lookup reads one environment variable.
type Lookup func(name string) (string, bool)

type reader struct {
	lookup   Lookup
	problems []string
}

func (read *reader) text(name, fallback string) string {
	if value, present := read.lookup(name); present && strings.TrimSpace(value) != "" {
		return strings.TrimSpace(value)
	}
	return fallback
}

func (read *reader) boolean(name string, fallback bool) bool {
	value := read.text(name, "")
	if value == "" {
		return fallback
	}
	parsed, parseError := strconv.ParseBool(value)
	if parseError != nil {
		read.problems = append(read.problems, fmt.Sprintf("%s must be true or false", name))
		return fallback
	}
	return parsed
}

func (read *reader) duration(name string, fallback time.Duration) time.Duration {
	value := read.text(name, "")
	if value == "" {
		return fallback
	}
	parsed, parseError := time.ParseDuration(value)
	if parseError != nil || parsed <= 0 {
		read.problems = append(read.problems, fmt.Sprintf("%s must be a positive duration such as 30s or 5m", name))
		return fallback
	}
	return parsed
}

func (read *reader) integer(name string, fallback int64) int64 {
	value := read.text(name, "")
	if value == "" {
		return fallback
	}
	parsed, parseError := strconv.ParseInt(value, 10, 64)
	if parseError != nil || parsed <= 0 {
		read.problems = append(read.problems, fmt.Sprintf("%s must be a positive integer", name))
		return fallback
	}
	return parsed
}

func (read *reader) list(name string) []string {
	var items []string
	for _, item := range strings.Split(read.text(name, ""), ",") {
		if trimmed := strings.TrimSpace(item); trimmed != "" {
			items = append(items, trimmed)
		}
	}
	return items
}

// Load reads and validates the configuration.
func Load(lookup Lookup) (Config, error) {
	read := &reader{lookup: lookup}
	configuration := Config{
		ListenAddress:        read.text("HARNESS_WRAPPER_LISTEN_ADDRESS", ":8080"),
		APIKey:               read.text("HARNESS_WRAPPER_API_KEY", ""),
		AllowUnauthenticated: read.boolean("HARNESS_WRAPPER_ALLOW_UNAUTHENTICATED", false),
		RequestTimeout:       read.duration("HARNESS_WRAPPER_REQUEST_TIMEOUT", 5*time.Minute),
		QueueTimeout:         read.duration("HARNESS_WRAPPER_QUEUE_TIMEOUT", 30*time.Second),
		ShutdownTimeout:      read.duration("HARNESS_WRAPPER_SHUTDOWN_TIMEOUT", 30*time.Second),
		MaximumRequestBytes:  read.integer("HARNESS_WRAPPER_MAX_REQUEST_BYTES", 4<<20),
		CORSAllowedOrigins:   read.list("HARNESS_WRAPPER_CORS_ALLOWED_ORIGINS"),
		WorkDirectory:        read.text("HARNESS_WRAPPER_WORK_DIRECTORY", ""),
	}
	switch strings.ToLower(read.text("HARNESS_WRAPPER_LOG_LEVEL", "info")) {
	case "debug":
		configuration.LogLevel = slog.LevelDebug
	case "info":
		configuration.LogLevel = slog.LevelInfo
	case "warn", "warning":
		configuration.LogLevel = slog.LevelWarn
	case "error":
		configuration.LogLevel = slog.LevelError
	default:
		read.problems = append(read.problems, "HARNESS_WRAPPER_LOG_LEVEL must be debug, info, warn or error")
	}
	if configuration.APIKey == "" && !configuration.AllowUnauthenticated {
		return Config{}, ErrMissingAPIKey
	}
	if configuration.APIKey != "" && len(configuration.APIKey) < MinimumAPIKeyLength {
		read.problems = append(read.problems, fmt.Sprintf("HARNESS_WRAPPER_API_KEY must be at least %d characters", MinimumAPIKeyLength))
	}

	codexKey := read.text("CODEX_API_KEY", read.text("OPENAI_API_KEY", ""))
	grokMode := strings.ToLower(read.text("HARNESS_WRAPPER_GROK_MODE", "cli"))
	if grokMode != "cli" && grokMode != "api" {
		read.problems = append(read.problems, "HARNESS_WRAPPER_GROK_MODE must be cli or api")
	}
	grokBaseURL := ""
	if grokMode == "api" {
		grokBaseURL = strings.TrimRight(read.text("XAI_BASE_URL", "https://api.x.ai/v1"), "/")
	}
	definitions := []Backend{
		{Name: "claude-code", APIKey: read.text("ANTHROPIC_API_KEY", ""), Executable: "claude", Mode: "cli"},
		{Name: "codex", APIKey: codexKey, Executable: "codex", Mode: "cli"},
		{Name: "antigravity", APIKey: read.text("GEMINI_API_KEY", ""), BaseURL: read.text("GOOGLE_GEMINI_BASE_URL", ""), Executable: "agy", Mode: "cli"},
		{Name: "grok", APIKey: read.text("XAI_API_KEY", ""), BaseURL: grokBaseURL, Executable: "grok", Mode: grokMode},
		{Name: "ollama", APIKey: read.text("OLLAMA_API_KEY", ""), BaseURL: strings.TrimRight(read.text("OLLAMA_BASE_URL", ""), "/"), Mode: "api"},
	}
	for _, definition := range definitions {
		prefix := "HARNESS_WRAPPER_" + strings.ToUpper(strings.ReplaceAll(definition.Name, "-", "_")) + "_"
		credentialPresent := definition.APIKey != ""
		credentialName := map[string]string{
			"claude-code": "ANTHROPIC_API_KEY", "codex": "CODEX_API_KEY or OPENAI_API_KEY",
			"antigravity": "GEMINI_API_KEY", "grok": "XAI_API_KEY", "ollama": "OLLAMA_BASE_URL",
		}[definition.Name]
		if definition.Name == "ollama" {
			credentialPresent = definition.BaseURL != ""
		}
		definition.Enabled = read.boolean(prefix+"ENABLED", credentialPresent)
		if definition.Enabled && !credentialPresent {
			read.problems = append(read.problems, fmt.Sprintf("%sENABLED is true but %s is not set", prefix, credentialName))
		}
		definition.Executable = read.text(prefix+"BINARY", definition.Executable)
		definition.DefaultModel = read.text(prefix+"DEFAULT_MODEL", "")
		definition.Models = read.list(prefix + "MODELS")
		definition.MaximumConcurrency = int(read.integer(prefix+"MAX_CONCURRENCY", 4))
		configuration.Backends = append(configuration.Backends, definition)
	}

	var enabledNames []string
	for _, definition := range configuration.Backends {
		if definition.Enabled {
			enabledNames = append(enabledNames, definition.Name)
		}
	}
	configuration.DefaultBackend = read.text("HARNESS_WRAPPER_DEFAULT_BACKEND", "")
	if configuration.DefaultBackend == "" && len(enabledNames) > 0 {
		configuration.DefaultBackend = enabledNames[0]
	}
	if configuration.DefaultBackend != "" {
		if !backend.KnownBackend(configuration.DefaultBackend) {
			read.problems = append(read.problems, "HARNESS_WRAPPER_DEFAULT_BACKEND must be one of "+strings.Join(backend.KnownBackends, ", "))
		} else if !contains(enabledNames, configuration.DefaultBackend) {
			read.problems = append(read.problems, "HARNESS_WRAPPER_DEFAULT_BACKEND names a backend that is not enabled: "+configuration.DefaultBackend)
		}
	}
	if len(read.problems) > 0 {
		return Config{}, errors.New("invalid configuration: " + strings.Join(read.problems, "; "))
	}
	return configuration, nil
}

// Enabled returns the enabled backends in preference order.
func (configuration Config) Enabled() []Backend {
	var enabled []Backend
	for _, definition := range configuration.Backends {
		if definition.Enabled {
			enabled = append(enabled, definition)
		}
	}
	return enabled
}

// Secrets lists every credential in the configuration, for redaction.
func (configuration Config) Secrets() []string {
	secrets := []string{configuration.APIKey}
	for _, definition := range configuration.Backends {
		secrets = append(secrets, definition.APIKey)
	}
	return secrets
}

func contains(items []string, wanted string) bool {
	for _, item := range items {
		if item == wanted {
			return true
		}
	}
	return false
}
