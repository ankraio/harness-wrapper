package server

import (
	"context"
	"net/http"
	"strings"
	"time"
)

// handleModels lists "<backend>/<model>" ids for the enabled backends. Anthropic clients,
// which send an anthropic-version header, get the Anthropic list shape.
func (server *Server) handleModels(writer http.ResponseWriter, request *http.Request) {
	ctx, cancel := context.WithTimeout(request.Context(), 5*time.Second)
	defer cancel()
	identifiers := server.registry.ModelIdentifiers(ctx)
	if request.Header.Get("anthropic-version") != "" {
		data := make([]map[string]any, 0, len(identifiers))
		for _, identifier := range identifiers {
			data = append(data, map[string]any{"type": "model", "id": identifier, "display_name": identifier, "created_at": "1970-01-01T00:00:00Z"})
		}
		body := map[string]any{"data": data, "has_more": false, "first_id": nil, "last_id": nil}
		if len(identifiers) > 0 {
			body["first_id"] = identifiers[0]
			body["last_id"] = identifiers[len(identifiers)-1]
		}
		writeJSON(writer, http.StatusOK, body)
		return
	}
	data := make([]map[string]any, 0, len(identifiers))
	for _, identifier := range identifiers {
		owner := identifier
		if slash := strings.IndexByte(identifier, '/'); slash > 0 {
			owner = identifier[:slash]
		}
		data = append(data, map[string]any{"id": identifier, "object": "model", "created": 0, "owned_by": owner})
	}
	writeJSON(writer, http.StatusOK, map[string]any{"object": "list", "data": data})
}
