package server

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/ankraio/harness-wrapper/internal/backend"
	"github.com/ankraio/harness-wrapper/internal/conversation"
)

// streamSink writes one API's streaming format.
type streamSink interface {
	// begin writes the response headers and the opening events.
	begin() error
	content(text string) error
	toolCall(call conversation.ToolCall) error
	// finish writes the closing events: finish reason, usage, end of stream.
	finish(completion conversation.Completion) error
	// fail writes an error event after the stream has begun.
	fail(failure *backend.Error)
	keepalive() error
}

// runStream drives a sink from a backend. A backend that streams natively forwards its
// deltas as they arrive. Any other backend runs to completion while the stream sends
// keepalives, then the completion is sent; CLI harness replies must be validated whole
// before a tool call can be returned, so they cannot be streamed token by token.
// writeFailure answers with an HTTP error status when nothing has been sent yet.
func (server *Server) runStream(ctx context.Context, selected backend.Backend, request conversation.Request, sink streamSink, writeFailure func(*backend.Error)) error {
	started := false
	start := func() error {
		if started {
			return nil
		}
		started = true
		return sink.begin()
	}
	fail := func(failure error) error {
		classified := backend.AsError(failure)
		if !started {
			writeFailure(classified)
		} else {
			sink.fail(classified)
		}
		return classified
	}

	if streaming, isStreaming := selected.(backend.StreamingBackend); isStreaming {
		completion, streamError := streaming.Stream(ctx, request, func(delta conversation.Delta) error {
			if startError := start(); startError != nil {
				return startError
			}
			if delta.Content != "" {
				return sink.content(delta.Content)
			}
			if delta.ToolCall != nil {
				return sink.toolCall(*delta.ToolCall)
			}
			return nil
		})
		if streamError != nil {
			return fail(streamError)
		}
		if startError := start(); startError != nil {
			return startError
		}
		return sink.finish(completion)
	}

	type outcome struct {
		completion conversation.Completion
		failure    error
	}
	results := make(chan outcome, 1)
	go func() {
		completion, failure := selected.Complete(ctx, request)
		results <- outcome{completion: completion, failure: failure}
	}()
	ticker := time.NewTicker(server.options.KeepaliveInterval)
	defer ticker.Stop()
	for {
		select {
		case result := <-results:
			if result.failure != nil {
				return fail(result.failure)
			}
			if startError := start(); startError != nil {
				return startError
			}
			if result.completion.Content != "" {
				if writeError := sink.content(result.completion.Content); writeError != nil {
					return writeError
				}
			}
			for _, call := range result.completion.ToolCalls {
				if writeError := sink.toolCall(call); writeError != nil {
					return writeError
				}
			}
			return sink.finish(result.completion)
		case <-ticker.C:
			if startError := start(); startError != nil {
				return startError
			}
			if writeError := sink.keepalive(); writeError != nil {
				return writeError
			}
		}
	}
}

// eventWriter writes server-sent events and flushes after each one.
type eventWriter struct {
	writer  http.ResponseWriter
	flusher http.Flusher
}

func newEventWriter(writer http.ResponseWriter) *eventWriter {
	flusher, _ := writer.(http.Flusher)
	return &eventWriter{writer: writer, flusher: flusher}
}

func (events *eventWriter) writeHeaders() {
	header := events.writer.Header()
	header.Set("Content-Type", "text/event-stream")
	header.Set("Cache-Control", "no-cache")
	header.Set("Connection", "keep-alive")
	header.Set("X-Accel-Buffering", "no")
	events.writer.WriteHeader(http.StatusOK)
	events.flush()
}

// event writes one event. An empty name writes a data-only event.
func (events *eventWriter) event(name string, data []byte) error {
	var writeError error
	if name != "" {
		_, writeError = fmt.Fprintf(events.writer, "event: %s\ndata: %s\n\n", name, data)
	} else {
		_, writeError = fmt.Fprintf(events.writer, "data: %s\n\n", data)
	}
	events.flush()
	return writeError
}

func (events *eventWriter) comment(text string) error {
	_, writeError := fmt.Fprintf(events.writer, ": %s\n\n", text)
	events.flush()
	return writeError
}

func (events *eventWriter) flush() {
	if events.flusher != nil {
		events.flusher.Flush()
	}
}
