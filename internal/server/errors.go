package server

import (
	"errors"
	"net/http"
	"strings"

	"github.com/ankraio/harness-wrapper/internal/backend"
)

type surface int

const (
	surfaceOpenAI surface = iota
	surfaceAnthropic
)

func surfaceFor(request *http.Request) surface {
	if strings.HasPrefix(request.URL.Path, "/v1/messages") {
		return surfaceAnthropic
	}
	return surfaceOpenAI
}

// statusFor maps a classified backend error to an HTTP status.
func statusFor(kind backend.ErrorKind) int {
	switch kind {
	case backend.KindInvalidRequest:
		return http.StatusBadRequest
	case backend.KindTimeout:
		return http.StatusGatewayTimeout
	case backend.KindOverloaded:
		return http.StatusServiceUnavailable
	default:
		return http.StatusBadGateway
	}
}

func anthropicErrorType(kind string) string {
	switch kind {
	case string(backend.KindInvalidRequest), "authentication_error", "not_found_error", "request_too_large":
		return kind
	case string(backend.KindOverloaded):
		return "overloaded_error"
	default:
		return "api_error"
	}
}

func writeError(writer http.ResponseWriter, target surface, status int, kind, message string) {
	if target == surfaceAnthropic {
		writeJSON(writer, status, map[string]any{
			"type":  "error",
			"error": map[string]string{"type": anthropicErrorType(kind), "message": message},
		})
		return
	}
	writeJSON(writer, status, map[string]any{
		"error": map[string]any{"message": message, "type": kind, "code": kind},
	})
}

func writeBackendError(writer http.ResponseWriter, target surface, failure *backend.Error) {
	writeError(writer, target, statusFor(failure.Kind), string(failure.Kind), failure.Message)
}

// writeDecodeError answers a request body that could not be read or decoded.
func writeDecodeError(writer http.ResponseWriter, target surface, decodeError error) {
	var tooLarge *http.MaxBytesError
	if errors.As(decodeError, &tooLarge) {
		writeError(writer, target, http.StatusRequestEntityTooLarge, "request_too_large", "the request body is too large")
		return
	}
	writeError(writer, target, http.StatusBadRequest, string(backend.KindInvalidRequest), "the request body is not valid JSON: "+decodeError.Error())
}
