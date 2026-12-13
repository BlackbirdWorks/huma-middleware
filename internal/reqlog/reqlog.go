// Package reqlog is the one thing the logging and the accesslog middleware share: the key of the request state that
// logging puts in the request context and the interface accesslog reads it through. Neither middleware imports the
// other, and accesslog costs nothing more than a context lookup when logging is not installed.
package reqlog

import (
	"context"
	"log/slog"
	"net/http"

	"github.com/blackbirdworks/huma-middleware/internal/respwriter"
	"github.com/blackbirdworks/huma-middleware/internal/startwriter"
)

// Key is the context key of the [Source] of a request.
type Key struct{}

// Source is the request state of the logging middleware, as the access log sees it.
type Source interface {
	// Handler is the handler of the request logger without the request attributes (the access log writes its own
	// method, route and request ID): the root handler with what the enrichers and AddAttrs added.
	Handler() slog.Handler
	// AddIDs adds the trace and span ID attributes of the request to the record, when it has a span, as one inlined
	// group made in buf (which must have room for two attributes): it allocates nothing.
	AddIDs(rec *slog.Record, buf []slog.Attr)
	// SetRequestID tells the request logger the ID that the access log resolved or generated, when the request
	// carried none.
	SetRequestID(id string)
}

// Slots is what a [Source] can also offer: the storage of the response writers of the other middleware, held by the
// request state so that they cost no allocation of their own.
type Slots interface {
	// WriterSlot hands out, once, the storage of the response writer of the access log of a plain handler, which the
	// request state holds so that it costs no allocation of its own. It returns nil when it was handed out already.
	WriterSlot() *respwriter.Slot
	// StartSlot hands out, once, the storage of the wrapper that notes whether the response has started (recovery,
	// tracing). It returns nil when it was handed out already.
	StartSlot() *startwriter.Slot
}

// WrapStart wraps w with a writer that notes whether the response has started, in the storage of the request state
// of the logging middleware when ctx carries one that still has it free, else in storage of its own. The returned
// slot reports whether the response has started.
func WrapStart(ctx context.Context, w http.ResponseWriter) (http.ResponseWriter, *startwriter.Slot) {
	if src, ok := ctx.Value(Key{}).(Slots); ok {
		if s := src.StartSlot(); s != nil {
			return s.Wrap(w), s
		}
	}
	s := &startwriter.Slot{}

	return s.Wrap(w), s
}
