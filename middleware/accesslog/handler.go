package accesslog

import (
	"net/http"
	"strings"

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
	var rec *Record
	if slots, ok := src.(reqlog.Slots); ok {
		slot = slots.WriterSlot()
	}
	if slot != nil {
		rec = new(Record)
	} else {
		p := &plain{}
		slot, rec = &p.w, &p.record
	}
	reqID, respID := requestIDs(cfg, r, w)
	if respID != "" && src != nil {
		src.SetRequestID(respID)
	}
	start := cfg.clock()

	next.ServeHTTP(slot.Wrap(w), r)

	if cfg.reqSkip == nil || !cfg.reqSkip(r) {
		if reqID == "" && cfg.requestID != "" {
			reqID = w.Header().Get(cfg.idKey)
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
			Duration:   max(0, cfg.clock().Sub(start)), // a clock that went backwards gives zero, not a negative time
			Size:       slot.Size(),
			Status:     statusOf(slot.Status()),
		}
		a.write(ctx, src, rec)
	}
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
