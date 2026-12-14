package accesslog

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/blackbirdworks/huma-middleware/internal/reqlog"
	"github.com/blackbirdworks/huma-middleware/internal/respwriter"
)

// plain is the state of one request of the net/http form: the response writers handed to the handler (with and
// without Hijack) and the Record. It is allocated for each request and never reused: the handler can keep the
// writer after it returns.
type plain struct {
	w      respwriter.Slot
	record Record
}

// emission is the record and the log record of a request of the net/http form that the request state holds the writer
// of: one allocation made when the request ends. It is never reused.
type emission struct {
	out    output
	record Record
}

// Handler returns the access log for a plain [http.Handler], for routes that bypass huma. The route is the
// [http.Request] Pattern set by [http.ServeMux] after routing, so it is only known when the mux is called directly
// by the handler this one wraps or through wrappers that give the pattern back (the logging middleware does); the
// operation ID is empty.
//
// The request ID is the request header; failing that the response header (an ID an outer wrapper set), and the
// generator of [WithRequestIDGenerator] last. The record reports the response header as it is when it is written.
func Handler(opts ...Option) func(http.Handler) http.Handler {
	a := newAccessLog(opts)

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { a.servePlain(w, r, next) })
	}
}

func (a *accessLog) servePlain(w http.ResponseWriter, r *http.Request, next http.Handler) {
	cfg := a.cfg
	ctx := r.Context()
	src, _ := ctx.Value(reqlog.Key{}).(reqlog.Source)
	// The state of the logging middleware holds the writer and the record of this request when it is installed outside
	// this one: then they cost no allocation of their own.
	var slot *respwriter.Slot
	var rec *Record // nil: the record is made when the request ends, and only if it is written (see finishPlain)
	if slots, ok := src.(reqlog.Slots); ok {
		slot = slots.WriterSlot()
	}
	if slot == nil {
		p := &plain{}
		slot, rec = &p.w, &p.record
	}
	reqID, respID := requestIDs(cfg, r, w)
	if respID != "" && src != nil {
		src.SetRequestID(respID)
	}
	sv := served{start: cfg.clock(), reqID: reqID, head: r.Method == http.MethodHead}

	// The record is written when the chain ends by a panic too: see serve.
	ended := false
	defer func() {
		if !ended {
			a.finishPlain(ctx, src, slot, rec, sv, w, r, true)
		}
	}()
	next.ServeHTTP(slot.Wrap(w), r)
	ended = true
	a.finishPlain(ctx, src, slot, rec, sv, w, r, false)
}

// served is what is known of a request of the net/http form when it starts. head is whether the request is a HEAD
// request as net/http saw it: a handler can change the method of the request later, and net/http still drops the body.
type served struct {
	start time.Time
	reqID string
	head  bool
}

// finishPlain writes the record of a request of the net/http form, unless the skip function says no.
func (a *accessLog) finishPlain(
	ctx context.Context, src reqlog.Source, slot *respwriter.Slot, rec *Record, sv served,
	w http.ResponseWriter, r *http.Request, aborted bool,
) {
	cfg := a.cfg
	if cfg.reqSkip != nil && cfg.reqSkip(r) {
		return
	}
	reqID := sv.reqID
	if reqID == "" && cfg.requestID != "" {
		reqID = w.Header().Get(cfg.idKey)
	}
	status := statusOf(slot.Status(), aborted && slot.Size() == 0)
	var out *output
	if rec == nil {
		// The request state of the logging middleware holds the writer, so the record is made here, in one piece
		// with the log record that is built from it, and not at all when the log level is off for this status.
		if !a.wanted(ctx, src, status) {
			return
		}
		if cfg.emit != nil {
			rec = new(Record) // a record function builds its own log record: no storage for one
		} else {
			e := &emission{}
			rec, out = &e.record, &e.out
		}
	}
	*rec = Record{
		req:        r,
		Method:     r.Method,
		Path:       r.URL.Path,
		Route:      routePart(r.Pattern),
		Host:       r.Host,
		RemoteAddr: r.RemoteAddr,
		UserAgent:  r.UserAgent(),
		RequestID:  reqID,
		Duration:   max(0, cfg.clock().Sub(sv.start)), // a clock that went backwards gives zero, not a negative time
		Size:       sizeSent(sv.head, slot.Size()),
		Status:     status,
	}
	a.write(ctx, src, rec, out)
}

// requestIDs resolves the request ID of a plain handler: the request header; failing that the response header (an ID
// an outer wrapper set); failing that the generated one, which is set on the response. reqID is the request's, respID
// the one found or made on the response.
func requestIDs(cfg *config, r *http.Request, w http.ResponseWriter) (string, string) {
	if cfg.requestID == "" {
		return "", ""
	}
	if v := r.Header[cfg.idKey]; len(v) > 0 && v[0] != "" {
		return reqlog.ClientID(v[0]), ""
	}
	respID := w.Header().Get(cfg.idKey)
	if respID == "" && cfg.idGen != nil {
		respID = cfg.idGen()
		w.Header().Set(cfg.idKey, respID)
	}

	return "", respID
}

// routePart strips the optional "METHOD " prefix of a [http.ServeMux] pattern.
func routePart(pattern string) string {
	if i := strings.IndexByte(pattern, '/'); i >= 0 {
		return pattern[i:]
	}

	return ""
}

// sizeSent is the number of body bytes the client got: net/http takes what a handler writes to a HEAD request and sends
// none of it.
func sizeSent(head bool, written int64) int64 {
	if head {
		return 0
	}

	return written
}
