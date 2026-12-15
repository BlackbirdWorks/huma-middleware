package cors

import (
	"net/http"
	"slices"
	"strings"

	"github.com/danielgtaylor/huma/v2"

	"github.com/blackbirdworks/huma-middleware/internal/commitwriter"
)

// httpSink writes to the header map of a [net/http] response. Every value is a slice of its own: a header slice that
// two responses share can be written into by a handler, and then all later responses carry what it wrote.
//
// buf is memory of the request for the values (nil: allocate each): it belongs to this one response, never to a
// policy, so that no slice is shared between responses.
type httpSink struct {
	h   http.Header
	buf []string
}

// one is a slice of one element holding the value, made from the memory of the request when there is some.
func (s *httpSink) one(value string) []string {
	if len(s.buf) == 0 {
		return []string{value}
	}

	s.buf[0] = value
	v := s.buf[:1:1]
	s.buf = s.buf[1:]

	return v
}

func (s *httpSink) set(name, value string) { s.h[name] = s.one(value) }

// own removes every CORS header the response has (in any case of the name): what an outer middleware set is not the
// answer of this policy.
func (s *httpSink) own() {
	for name := range s.h {
		if owned(name) {
			delete(s.h, name)
		}
	}
}

// vary adds the token to Vary unless it is there. The list is copied before the token is appended.
func (s *httpSink) vary(token string) {
	current := s.h[headerVary]
	if len(current) == 0 {
		s.h[headerVary] = s.one(token)

		return
	}

	if !hasVary(current, token) {
		s.h[headerVary] = append(slices.Clip(current), token)
	}
}

// hasVary reports whether the Vary lines name the field, or `*` (which already says that everything varies).
func hasVary(lines []string, field string) bool {
	for _, line := range lines {
		if varyText(line, field) {
			return true
		}
	}

	return false
}

// varyText reports whether one Vary line names the field, or `*`.
func varyText(line, field string) bool {
	for rest := line; rest != ""; {
		var item string

		item, rest, _ = strings.Cut(rest, ",")

		if item = strings.Trim(item, " \t"); item == headerStar || strings.EqualFold(item, field) {
			return true
		}
	}

	return false
}

// httpRequest is the state of one request of the net/http form: it is the hook that writes the headers just before the
// response is sent.
type httpRequest struct {
	p     *policy
	value string
	slot  commitwriter.Slot
	// buf holds the header values of the response (Vary, the origin, credentials, expose headers).
	buf [4]string
	// sink is what the headers are written through, in the memory of the request too.
	sink httpSink
}

// Commit removes every CORS header that the handler set (any case) and writes the headers of the middleware.
func (r *httpRequest) Commit(h http.Header) {
	(&httpSink{h: h}).own()

	// The memory of the request is used up once: a second commit (the first sent nothing) takes what is left of it, and
	// then allocates, so that a value written by the first is never overwritten.
	if r.sink.h == nil {
		r.sink.buf = r.buf[:]
	}

	r.sink.h = h

	commit(r.p, &r.sink, r.value, false)
}

// humaSink writes to the response headers of a huma context. It can only append to Vary, so it adds a token the
// middleware has not added before.
type humaSink struct{ ctx huma.Context }

func (s humaSink) set(name, value string) { s.ctx.SetHeader(name, value) }

func (s humaSink) vary(token string) { s.ctx.AppendHeader(headerVary, token) }

// own takes back the CORS headers that a middleware further out set before this one ran. When the header map of the
// response is reachable through the contexts they are deleted. When an adapter hides it, huma.Context cannot remove a
// header, so each one is overwritten with an empty value (a browser takes an empty Access-Control-Allow-Origin as no
// grant, and an empty Access-Control-Allow-Credentials as not `true`); the grant of the policy is written after it.
func (s humaSink) own() {
	if h := commitwriter.ResponseHeader(s.ctx); h != nil {
		(&httpSink{h: h}).own()

		return
	}

	for _, name := range ownedNames() {
		s.ctx.SetHeader(name, "")
	}
}

// humaRequest is the state of one request of the huma form: the hook that writes the headers just before the response
// is sent, and that drops what the rest of the chain writes to a CORS header.
type humaRequest struct {
	p     *policy
	value string
	slot  commitwriter.CtxSlot
	// varied is true when the rest of the chain wrote a Vary that has Origin or `*`.
	varied bool
}

// Filter drops the writes to a CORS header and watches Vary.
func (r *humaRequest) Filter(name, value string, replace bool) bool {
	switch {
	case owned(name):
		return false
	case strings.EqualFold(name, headerVary):
		r.varied = varyText(value, headerOrigin) || (!replace && r.varied)
	}

	return true
}

// Forget is called when the response headers were reset (a recovered panic): what the chain wrote to Vary is gone.
func (r *humaRequest) Forget() { r.varied = false }

// CommitCtx writes the headers of the middleware.
func (r *humaRequest) CommitCtx(ctx huma.Context) {
	commit(r.p, humaSink{ctx: ctx}, r.value, r.varied)
}
