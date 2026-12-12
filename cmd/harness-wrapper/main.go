// Command harness-wrapper serves coding-agent harnesses (Claude Code, Codex, Antigravity,
// Grok Build) and Ollama behind one OpenAI- and Anthropic-compatible API with function
// calling.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/ankraio/harness-wrapper/internal/backend"
	"github.com/ankraio/harness-wrapper/internal/clibackend"
	"github.com/ankraio/harness-wrapper/internal/clirunner"
	"github.com/ankraio/harness-wrapper/internal/config"
	"github.com/ankraio/harness-wrapper/internal/harness/antigravity"
	"github.com/ankraio/harness-wrapper/internal/harness/claudecode"
	"github.com/ankraio/harness-wrapper/internal/harness/codex"
	"github.com/ankraio/harness-wrapper/internal/harness/grok"
	"github.com/ankraio/harness-wrapper/internal/openaicompat"
	"github.com/ankraio/harness-wrapper/internal/server"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

func main() {
	if len(os.Args) > 1 && (os.Args[1] == "--version" || os.Args[1] == "version") {
		fmt.Println(version)
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "healthcheck" {
		os.Exit(healthcheck())
	}
	if runError := run(); runError != nil {
		fmt.Fprintln(os.Stderr, "harness-wrapper:", runError)
		os.Exit(1)
	}
}

func run() error {
	configuration, loadError := config.Load(os.LookupEnv)
	if loadError != nil {
		return loadError
	}
	logger := slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: configuration.LogLevel}))
	slog.SetDefault(logger)
	if configuration.APIKey == "" {
		logger.Warn("running WITHOUT authentication because HARNESS_WRAPPER_ALLOW_UNAUTHENTICATED=true; never expose this server")
	}

	registry, registryError := buildRegistry(configuration)
	if registryError != nil {
		return registryError
	}
	if len(registry.Names()) == 0 {
		logger.Warn("no backend is enabled; set a provider credential such as ANTHROPIC_API_KEY or OLLAMA_BASE_URL")
	}
	api, serverError := server.New(registry, server.Options{
		APIKey:               configuration.APIKey,
		AllowUnauthenticated: configuration.AllowUnauthenticated,
		RequestTimeout:       configuration.RequestTimeout,
		MaximumRequestBytes:  configuration.MaximumRequestBytes,
		CORSAllowedOrigins:   configuration.CORSAllowedOrigins,
		Logger:               logger,
	})
	if serverError != nil {
		return serverError
	}

	signals, stopSignals := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stopSignals()
	baseContext, cancelBase := context.WithCancel(context.Background())
	defer cancelBase()
	httpServer := &http.Server{
		Addr:              configuration.ListenAddress,
		Handler:           api.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       60 * time.Second,
		WriteTimeout:      configuration.RequestTimeout + 30*time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    64 << 10,
		BaseContext:       func(net.Listener) context.Context { return baseContext },
	}
	serveErrors := make(chan error, 1)
	go func() {
		logger.Info("listening", "address", configuration.ListenAddress, "backends", registry.Names(), "default_backend", configuration.DefaultBackend, "version", version)
		serveErrors <- httpServer.ListenAndServe()
	}()

	select {
	case serveError := <-serveErrors:
		if errors.Is(serveError, http.ErrServerClosed) {
			return nil
		}
		return serveError
	case <-signals.Done():
	}
	logger.Info("shutting down", "grace_period", configuration.ShutdownTimeout.String())
	shutdownContext, cancelShutdown := context.WithTimeout(context.Background(), configuration.ShutdownTimeout)
	defer cancelShutdown()
	shutdownError := httpServer.Shutdown(shutdownContext)
	cancelBase()
	if shutdownError != nil && !errors.Is(shutdownError, context.DeadlineExceeded) {
		return shutdownError
	}
	return nil
}

func buildRegistry(configuration config.Config) (*backend.Registry, error) {
	var backends []backend.Backend
	limits := map[string]backend.Limits{}
	httpClient := &http.Client{Timeout: configuration.RequestTimeout + 10*time.Second}
	for _, definition := range configuration.Enabled() {
		limits[definition.Name] = backend.Limits{MaximumConcurrency: definition.MaximumConcurrency, QueueTimeout: configuration.QueueTimeout}
		runner := clirunner.Runner{Executable: definition.Executable, BaseDirectory: configuration.WorkDirectory}
		switch {
		case definition.Name == claudecode.Name:
			backends = append(backends, clibackend.New(claudecode.Harness{APIKey: definition.APIKey}, runner, withDefault(definition, "sonnet", "opus", "haiku")))
		case definition.Name == codex.Name:
			backends = append(backends, clibackend.New(codex.Harness{APIKey: definition.APIKey}, runner, withDefault(definition)))
		case definition.Name == antigravity.Name:
			backends = append(backends, clibackend.New(antigravity.Harness{APIKey: definition.APIKey, BaseURL: definition.BaseURL}, runner, withDefault(definition)))
		case definition.Name == grok.Name && definition.Mode == "cli":
			backends = append(backends, clibackend.New(grok.Harness{APIKey: definition.APIKey}, runner, withDefault(definition)))
		case definition.Name == grok.Name:
			backends = append(backends, openaicompat.New(openaicompat.Config{
				Name: grok.Name, ChatURL: definition.BaseURL + "/chat/completions", APIKey: definition.APIKey,
				DefaultModel: definition.DefaultModel, Models: definition.Models, SupportsToolChoice: true, Client: httpClient,
			}))
		case definition.Name == "ollama":
			backends = append(backends, openaicompat.New(openaicompat.Config{
				Name: "ollama", ChatURL: definition.BaseURL + "/v1/chat/completions", APIKey: definition.APIKey,
				DefaultModel: definition.DefaultModel, Models: definition.Models, SupportsToolChoice: false,
				ReadyURL: definition.BaseURL + "/api/version", TagsURL: definition.BaseURL + "/api/tags", Client: httpClient,
			}))
		}
	}
	return backend.NewRegistry(backends, limits, configuration.DefaultBackend)
}

// withDefault lists the advertised models of a CLI backend: the configured default model,
// the configured extra models, and the harness's well-known aliases.
func withDefault(definition config.Backend, aliases ...string) []string {
	var models []string
	seen := map[string]bool{}
	for _, model := range append(append([]string{definition.DefaultModel}, definition.Models...), aliases...) {
		if model != "" && !seen[model] {
			seen[model] = true
			models = append(models, model)
		}
	}
	return models
}

// healthcheck probes the local /healthz endpoint; it lets a container image without a
// shell or curl define a HEALTHCHECK.
func healthcheck() int {
	address := os.Getenv("HARNESS_WRAPPER_LISTEN_ADDRESS")
	if address == "" {
		address = ":8080"
	}
	host, port, splitError := net.SplitHostPort(address)
	if splitError != nil {
		return 1
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	client := &http.Client{Timeout: 3 * time.Second}
	response, requestError := client.Get("http://" + net.JoinHostPort(host, port) + "/healthz") //nolint:gosec // G704: probes the server's own listen address

	if requestError != nil {
		return 1
	}
	_ = response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return 1
	}
	return 0
}
