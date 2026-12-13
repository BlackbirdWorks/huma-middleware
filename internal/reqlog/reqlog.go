// Package reqlog is the one thing the logging and the accesslog middleware share: the key of the request state that
// logging puts in the request context and the interface accesslog reads it through. Neither middleware imports the
// other, and accesslog costs nothing more than a context lookup when logging is not installed.
package reqlog

import (
	"context"
	"log/slog"
	"net/http"
	"unicode/utf8"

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

// WrapStartIn is [WrapStart] with storage the caller has already: spare is used when the request state of the logging
// middleware has no free slot (it is outside this middleware), so that the wrapper costs no allocation of its own.
// spare belongs to one request and is never used twice.
func WrapStartIn(
	ctx context.Context, w http.ResponseWriter, spare *startwriter.Slot,
) (http.ResponseWriter, *startwriter.Slot) {
	if src, ok := ctx.Value(Key{}).(Slots); ok {
		if s := src.StartSlot(); s != nil {
			return s.Wrap(w), s
		}
	}

	return spare.Wrap(w), spare
}

// MaxIDLen is the most bytes of a request ID that the client sent which the logs keep. A request ID is a correlation
// handle (a UUID is 36 bytes, an AWS trace header about 80); the client chooses it, so without a bound one request
// could put kilobytes into every record that carries it.
const MaxIDLen = 256

// ClientID returns the request ID the client sent as the logs keep it: cut to [MaxIDLen] bytes at a character
// boundary. A shorter ID is returned as it is, without a copy. The record handlers escape control characters and
// invalid UTF-8, so only the length needs a bound here. The cut moves back at most [utf8.UTFMax]-1 bytes, to the
// start of a character; where the bytes are not valid UTF-8 (no start within that distance) the cut stays at
// [MaxIDLen], so a long run of stray continuation bytes does not empty the ID.
func ClientID(id string) string {
	if len(id) <= MaxIDLen {
		return id
	}
	n := MaxIDLen
	for back := 0; back < utf8.UTFMax-1 && !utf8.RuneStart(id[n]); back++ {
		n--
	}
	if !utf8.RuneStart(id[n]) {
		n = MaxIDLen
	}

	return id[:n]
}
