// Package server is the HTTP surface: OpenAI chat completions, Anthropic messages, model
// listing, health and readiness, with bearer authentication on every /v1 route.
package server

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/ankraio/harness-wrapper/internal/backend"
)

// Options configure the server.
type Options struct {
	// APIKey is the bearer token every /v1 route requires. Empty only when
	// AllowUnauthenticated is true.
	APIKey               string
	AllowUnauthenticated bool
	RequestTimeout       time.Duration
	MaximumRequestBytes  int64
	CORSAllowedOrigins   []string
	// KeepaliveInterval is how often a streaming response that has nothing to send yet
	// writes a keepalive, so proxies do not close it while a harness works.
	KeepaliveInterval time.Duration
	Logger            *slog.Logger
}

// Server serves the API.
type Server struct {
	registry     *backend.Registry
	options      Options
	logger       *slog.Logger
	apiKeyDigest [sha256.Size]byte
}

// New builds a server. It refuses an empty API key unless unauthenticated mode is on.
func New(registry *backend.Registry, options Options) (*Server, error) {
	if options.APIKey == "" && !options.AllowUnauthenticated {
		return nil, errors.New("an API key is required unless unauthenticated mode is enabled explicitly")
	}
	if options.RequestTimeout <= 0 {
		options.RequestTimeout = 5 * time.Minute
	}
	if options.MaximumRequestBytes <= 0 {
		options.MaximumRequestBytes = 4 << 20
	}
	if options.KeepaliveInterval <= 0 {
		options.KeepaliveInterval = 15 * time.Second
	}
	if options.Logger == nil {
		options.Logger = slog.Default()
	}
	return &Server{
		registry:     registry,
		options:      options,
		logger:       options.Logger,
		apiKeyDigest: sha256.Sum256([]byte(options.APIKey)),
	}, nil
}

// Handler returns the HTTP handler with all middleware applied.
func (server *Server) Handler() http.Handler {
	routes := http.NewServeMux()
	routes.HandleFunc("GET /healthz", server.handleHealth)
	routes.HandleFunc("GET /readyz", server.handleReady)
	routes.Handle("POST /v1/chat/completions", server.protect(http.HandlerFunc(server.handleChatCompletions)))
	routes.Handle("POST /v1/messages", server.protect(http.HandlerFunc(server.handleMessages)))
	routes.Handle("GET /v1/models", server.protect(http.HandlerFunc(server.handleModels)))
	routes.HandleFunc("/", func(writer http.ResponseWriter, request *http.Request) {
		writeError(writer, surfaceFor(request), http.StatusNotFound, "not_found_error", "no such route")
	})
	return server.recoverPanics(server.secureHeaders(server.logRequests(server.cors(routes))))
}

// protect applies authentication and the request body limit.
func (server *Server) protect(next http.Handler) http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if !server.authorized(request) {
			writer.Header().Set("WWW-Authenticate", `Bearer realm="harness-wrapper"`)
			writeError(writer, surfaceFor(request), http.StatusUnauthorized, "authentication_error", "missing or invalid API key")
			return
		}
		request.Body = http.MaxBytesReader(writer, request.Body, server.options.MaximumRequestBytes)
		next.ServeHTTP(writer, request)
	})
}

// authorized accepts "Authorization: Bearer <key>" (OpenAI clients) or "x-api-key: <key>"
// (Anthropic clients). Both sides are hashed first so the comparison takes the same time
// whatever the presented key's length.
func (server *Server) authorized(request *http.Request) bool {
	if server.options.AllowUnauthenticated && server.options.APIKey == "" {
		return true
	}
	presented := request.Header.Get("x-api-key")
	if authorization := request.Header.Get("Authorization"); authorization != "" {
		scheme, token, found := strings.Cut(authorization, " ")
		if found && strings.EqualFold(scheme, "Bearer") {
			presented = strings.TrimSpace(token)
		}
	}
	if presented == "" {
		return false
	}
	presentedDigest := sha256.Sum256([]byte(presented))
	return subtle.ConstantTimeCompare(presentedDigest[:], server.apiKeyDigest[:]) == 1
}

func (server *Server) cors(next http.Handler) http.Handler {
	allowed := map[string]bool{}
	for _, origin := range server.options.CORSAllowedOrigins {
		allowed[origin] = true
	}
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		origin := request.Header.Get("Origin")
		if origin == "" || len(allowed) == 0 || !strings.HasPrefix(request.URL.Path, "/v1/") || (!allowed[origin] && !allowed["*"]) {
			next.ServeHTTP(writer, request)
			return
		}
		writer.Header().Set("Access-Control-Allow-Origin", origin)
		writer.Header().Add("Vary", "Origin")
		if request.Method == http.MethodOptions && request.Header.Get("Access-Control-Request-Method") != "" {
			writer.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
			writer.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, x-api-key, anthropic-version, anthropic-beta")
			writer.Header().Set("Access-Control-Max-Age", "600")
			writer.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(writer, request)
	})
}

func (server *Server) secureHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("X-Content-Type-Options", "nosniff")
		writer.Header().Set("Cache-Control", "no-store")
		writer.Header().Set("Referrer-Policy", "no-referrer")
		next.ServeHTTP(writer, request)
	})
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (recorder *statusRecorder) WriteHeader(status int) {
	if recorder.status == 0 {
		recorder.status = status
	}
	recorder.ResponseWriter.WriteHeader(status)
}

func (recorder *statusRecorder) Write(data []byte) (int, error) {
	if recorder.status == 0 {
		recorder.status = http.StatusOK
	}
	return recorder.ResponseWriter.Write(data)
}

func (recorder *statusRecorder) Flush() {
	if flusher, ok := recorder.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

func (recorder *statusRecorder) Unwrap() http.ResponseWriter { return recorder.ResponseWriter }

// logRequests logs one line per request: method, path, status and duration. Bodies,
// prompts and headers are never logged.
func (server *Server) logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		started := time.Now()
		recorder := &statusRecorder{ResponseWriter: writer}
		next.ServeHTTP(recorder, request)
		if request.URL.Path == "/healthz" || request.URL.Path == "/readyz" {
			return
		}
		server.logger.Info("request", "method", request.Method, "path", request.URL.Path, "status", recorder.status,
			"duration_ms", time.Since(started).Milliseconds())
	})
}

func (server *Server) recoverPanics(next http.Handler) http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		defer func() {
			if recovered := recover(); recovered != nil {
				if recovered == http.ErrAbortHandler {
					panic(recovered)
				}
				server.logger.Error("handler panic", "path", request.URL.Path, "panic", recovered)
				writeError(writer, surfaceFor(request), http.StatusInternalServerError, "server_error", "internal server error")
			}
		}()
		next.ServeHTTP(writer, request)
	})
}

func (server *Server) handleHealth(writer http.ResponseWriter, _ *http.Request) {
	writeJSON(writer, http.StatusOK, map[string]string{"status": "ok"})
}

// handleReady checks every enabled backend: its harness executable is installed, or its
// HTTP upstream answers. It reports no credentials and no configuration.
func (server *Server) handleReady(writer http.ResponseWriter, request *http.Request) {
	ctx, cancel := context.WithTimeout(request.Context(), 5*time.Second)
	defer cancel()
	statuses := map[string]string{}
	ready := len(server.registry.Names()) > 0
	for _, name := range server.registry.Names() {
		selected, _ := server.registry.Backend(name)
		if readyError := selected.Ready(ctx); readyError != nil {
			statuses[name] = "not ready: " + readyError.Error()
			ready = false
			continue
		}
		statuses[name] = "ready"
	}
	status := http.StatusOK
	summary := "ready"
	if !ready {
		status = http.StatusServiceUnavailable
		summary = "not ready"
	}
	body := map[string]any{"status": summary, "backends": statuses}
	if len(statuses) == 0 {
		body["reason"] = "no backend is enabled"
	}
	writeJSON(writer, status, body)
}

func writeJSON(writer http.ResponseWriter, status int, body any) {
	writer.Header().Set("Content-Type", "application/json")
	writer.WriteHeader(status)
	encoder := json.NewEncoder(writer)
	encoder.SetEscapeHTML(false)
	_ = encoder.Encode(body)
}
