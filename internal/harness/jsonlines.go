// Package harness holds helpers shared by the CLI harness adapters in its subpackages.
package harness

import (
	"bytes"
	"encoding/json"
	"strings"
)

// LastJSONObject returns the last line of output that decodes as a JSON object for which
// accept returns true, scanning from the end. Harnesses may print banners or warnings
// before their JSON.
func LastJSONObject(output []byte, accept func(json.RawMessage) bool) (json.RawMessage, bool) {
	trimmed := bytes.TrimSpace(output)
	if len(trimmed) > 0 && trimmed[0] == '{' && json.Valid(trimmed) && accept(trimmed) {
		return json.RawMessage(trimmed), true
	}
	lines := bytes.Split(trimmed, []byte("\n"))
	for index := len(lines) - 1; index >= 0; index-- {
		line := bytes.TrimSpace(lines[index])
		if len(line) == 0 || line[0] != '{' || !json.Valid(line) {
			continue
		}
		if accept(line) {
			return json.RawMessage(line), true
		}
	}
	return nil, false
}

// StderrSummary returns the last non-empty lines of a harness's stderr, for an error
// message when the harness printed nothing parseable. Callers redact it.
func StderrSummary(stderr []byte) string {
	lines := strings.Split(strings.TrimSpace(string(stderr)), "\n")
	var kept []string
	for index := len(lines) - 1; index >= 0 && len(kept) < 3; index-- {
		if line := strings.TrimSpace(lines[index]); line != "" {
			kept = append([]string{line}, kept...)
		}
	}
	return strings.Join(kept, " | ")
}
