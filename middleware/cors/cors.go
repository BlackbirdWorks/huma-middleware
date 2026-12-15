// Package cors is Cross-Origin Resource Sharing (the Fetch standard, section 3.2) for a server that may be reached from
// the public internet. It is a huma middleware ([New]) and has a plain [net/http] form ([Handler]) sharing the same
// core.
//
// # Defaults
//
// With no option the middleware grants no cross-origin access: it passes every request through untouched, with no
// Access-Control-Allow-Origin (a browser then refuses the answer to a page of another origin). Every grant is an
// option: [WithOrigins] (exact origins),
// [WithAnyOrigin] (`*`, for a public API with no credentials), [WithMethods], [WithHeaders] or
// [WithAnyHeader], [WithExposeHeaders], [WithCredentials] and [WithMaxAge].
//
// # Safety rules
//
//   - An origin is allowed only when the Origin header of the request equals a configured origin byte for byte, and the
//     header written back is that configured text (the same bytes): the request is never reflected, so what reaches the
//     response is text that was validated at construction. There is no pattern and no suffix match.
//   - `*` and the origin `null` can not be combined with credentials: [New] and [Handler] return [ErrCredentials], and
//     `*` is never turned into the reflection of the origin. The origin `null` is allowed only when it is listed.
//   - Vary: Origin is added (never replaced; not repeated in the [net/http] form, and in the huma form not when the
//     handler or a later middleware wrote it: a Vary: Origin that an earlier middleware wrote can stay twice, which is
//     harmless) to every response that the middleware can grant, also when
//     the origin is not allowed and when the request has no Origin, so that a cache does not serve the answer made for
//     one origin to another. A preflight response also adds Vary: Access-Control-Request-Method and
//     Access-Control-Request-Headers.
//   - A preflight request (OPTIONS, an Origin and an Access-Control-Request-Method) is always answered here and never
//     reaches the handler: 204 with the grant when the origin, the method and every header are allowed, else 403 with
//     no CORS header and no body. The requested headers are compared case-insensitively; a list of more than
//     [MaxRequestHeaders] names or [MaxRequestHeadersLen] bytes is refused, not cut. An OPTIONS request without
//     Access-Control-Request-Method is not a preflight and passes through.
//   - Private Network Access is never granted: Access-Control-Request-Private-Network is ignored, so the browser fails
//     the preflight of a request to a private address.
//   - Every configured name is validated at construction (a CR, LF or any byte outside a header token is an error), so
//     no response header ever holds text from the configuration that was not checked.
//   - The CORS headers belong to the middleware. They are written when the response headers are sent (a final status,
//     the first body byte, a flush, a hijack, or the return of a handler that wrote nothing), after the handler had its
//     say: a handler or a later middleware can not wipe the Vary (`Header().Set("Vary", ...)` leaves Origin in), can
//     not
//     add an Access-Control-* header of its own (the [net/http] form removes every one it set, in any case of the name;
//     the huma form drops the write) and can not turn the grant of another origin into a looser one. Every value is a
//     slice of its own for each response: nothing a handler writes into a header can reach another request.
//   - A request with more than one Origin header line is never allowed (a preflight of it is refused): which of the
//     lines a proxy or a cache looked at is not known. An empty first Origin counts as no Origin. A preflight with
//     more than one Access-Control-Request-Headers line is refused for the same reason (a browser sends one line; the
//     lines are not joined, so that nothing is checked or reflected that a proxy may have read otherwise).
//   - The answer to a preflight is the policy's alone: every Access-Control-* header that a middleware further out set
//     before this one ran is removed (the [net/http] form, and the huma form when the contexts give access to the
//     header map: the adapters of huma do), also on a refusal. A huma context that hides its header map can not have a
//     header removed: each is then overwritten with an empty value, which a browser reads as no grant.
//   - A request without an Origin header costs the Vary of the response (with a configured grant: the answer then
//     depends on whether the request has an Origin, so a cache must be told). With [WithAnyOrigin] and no credentials
//     the answer is `*` for everybody and Vary: Origin is not needed, but it is sent all the same: harmless.
//
// # Order
//
// The CORS headers must be on every answer an allowed page is to read, the 401 of an authentication layer, a 304, a 429
// and the 500 of a recovered panic included: a browser hides the status of an answer without them. Put the middleware
// outside (before) those layers and the recovery: net/http form around the router, or the first huma middleware. A
// recovery further out than the middleware gives the 500 of a panic the headers the response had when the request
// reached it, so that 500 has no CORS grant: keep the middleware outside the recovery. The
// huma form does not answer a preflight request for a route the router does not match for OPTIONS (the router
// refuses the method before huma runs): use [Handler] in front of the router to answer preflights for every route.
package cors

import (
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/danielgtaylor/huma/v2"
)

// Middleware is the huma middleware signature.
type Middleware = func(ctx huma.Context, next func(huma.Context))

const (
	headerOrigin       = "Origin"
	headerVary         = "Vary"
	headerReqMethod    = "Access-Control-Request-Method"
	headerReqHeaders   = "Access-Control-Request-Headers"
	headerAllowOrigin  = "Access-Control-Allow-Origin"
	headerAllowCreds   = "Access-Control-Allow-Credentials"
	headerAllowMethods = "Access-Control-Allow-Methods"
	headerAllowHeaders = "Access-Control-Allow-Headers"
	headerExpose       = "Access-Control-Expose-Headers"
	headerMaxAge       = "Access-Control-Max-Age"
	headerStar         = "*"
	ownedPrefix        = "Access-Control-"
)

// policy is the validated configuration, immutable after construction and shared by every request. It holds no slice
// that a response carries: a header slice that is shared between responses can be written into by a handler.
type policy struct {
	// origins is the set of allowed origins, each mapped to the configured text that is written for it.
	origins       map[string]string
	methods       map[string]struct{}
	headers       map[string]struct{}
	allowMethods  string
	allowHeaders  string
	expose        string
	maxAge        string
	anyOrigin     bool
	anyHeader     bool
	credsOn       bool
	grantsNothing bool
}

// newPolicy applies the options and checks the combination.
func newPolicy(opts []Option) (*policy, error) {
	c := &config{maxAge: DefaultMaxAge}

	for _, opt := range opts {
		if err := opt(c); err != nil {
			return nil, err
		}
	}

	if c.anyOrigin && len(c.origins) > 0 {
		return nil, ErrConflict
	}

	if c.credentials && (c.anyOrigin || c.anyHeader || containsNull(c.origins)) {
		return nil, ErrCredentials
	}

	return build(c), nil
}

func containsNull(origins []string) bool { return slices.Contains(origins, nullOrigin) }

// build makes the policy of a checked configuration: every value that a response carries is made once, here.
func build(c *config) *policy {
	p := &policy{
		origins:       make(map[string]string, len(c.origins)),
		methods:       map[string]struct{}{},
		headers:       map[string]struct{}{},
		anyOrigin:     c.anyOrigin,
		anyHeader:     c.anyHeader,
		credsOn:       c.credentials,
		grantsNothing: !c.anyOrigin && len(c.origins) == 0,
	}

	for _, o := range c.origins {
		p.origins[o] = o
	}

	methods := c.methods
	if len(methods) == 0 {
		methods = []string{http.MethodGet, http.MethodHead, http.MethodPost}
	}

	for _, m := range methods {
		p.methods[m] = struct{}{}
	}

	p.allowMethods = joinUnique(methods)

	if len(c.headers) > 0 {
		for _, h := range c.headers {
			p.headers[h] = struct{}{}
		}

		p.allowHeaders = joinUnique(c.headers)
	}

	if len(c.expose) > 0 {
		p.expose = joinUnique(c.expose)
	}

	if seconds := int(c.maxAge.Seconds()); seconds > 0 {
		p.maxAge = strconv.Itoa(seconds)
	}

	return p
}

// joinUnique is the list with each element once, in the order given, as one header value.
func joinUnique(list []string) string {
	seen := make(map[string]struct{}, len(list))
	out := make([]string, 0, len(list))

	for _, s := range list {
		if _, dup := seen[s]; !dup {
			seen[s] = struct{}{}
			out = append(out, s)
		}
	}

	return strings.Join(out, ", ")
}

// sink is where the decision of the core goes: the header map of a response, or a huma context. It is a type
// parameter of the functions below so that the call costs nothing.
type sink interface {
	// set writes a value for the response: the sink makes its own copy, nothing is shared between responses.
	set(name, value string)
	// vary adds the token to Vary, unless Vary already has it.
	vary(token string)
	// own removes the CORS headers that a middleware further out set before this one ran.
	own()
}

// request is what the core needs of a request that has an Origin header.
type request struct {
	origin     string
	reqMethod  string
	reqHeaders string
	// single is false when the request has more than one Origin header: it is never allowed.
	single bool
	// multiHeaders is true when the request has more than one Access-Control-Request-Headers line: a preflight of it is
	// refused.
	multiHeaders bool
}

// preflight answers a preflight request (OPTIONS with a request method): the Vary of the answer, and for an allowed
// one the grant. The handler never sees it.
func preflight[S sink](p *policy, s S, r request) bool {
	s.own()
	s.vary(headerOrigin)
	s.vary(headerReqMethod)
	s.vary(headerReqHeaders)

	value, allowed := p.originValue(r)
	if !allowed {
		return false
	}

	if _, ok := p.methods[r.reqMethod]; !ok {
		return false
	}

	reflected, ok := p.checkHeaders(r.reqHeaders)
	if !ok || r.multiHeaders {
		return false
	}

	s.set(headerAllowOrigin, value)
	s.set(headerAllowMethods, p.allowMethods)

	switch {
	case reflected != "":
		s.set(headerAllowHeaders, reflected)
	case p.allowHeaders != "" && r.reqHeaders != "":
		s.set(headerAllowHeaders, p.allowHeaders)
	}

	if p.credsOn {
		s.set(headerAllowCreds, "true")
	}

	if p.maxAge != "" {
		s.set(headerMaxAge, p.maxAge)
	}

	return true
}

// commit writes the headers that every response carries once the handler is done with its own: Vary (unless varied
// already: the huma form tracks what the handler wrote), and the grant of an allowed origin (empty value: none).
func commit[S sink](p *policy, s S, value string, varied bool) {
	if !varied {
		s.vary(headerOrigin)
	}

	if value == "" {
		return
	}

	s.set(headerAllowOrigin, value)

	if p.credsOn {
		s.set(headerAllowCreds, "true")
	}

	if p.expose != "" {
		s.set(headerExpose, p.expose)
	}
}

// originValue is the value of Access-Control-Allow-Origin for the origin of a request, and whether it is allowed.
func (p *policy) originValue(r request) (string, bool) {
	if !r.single {
		return "", false
	}

	if p.anyOrigin {
		return headerStar, true
	}

	value, ok := p.origins[r.origin]

	return value, ok
}

// ownedNames are the CORS response headers that this middleware writes.
func ownedNames() [6]string {
	return [...]string{
		headerAllowOrigin, headerAllowCreds, headerAllowMethods, headerAllowHeaders, headerExpose, headerMaxAge,
	}
}

// owned reports whether the name is a CORS response header (any Access-Control-* name, in any case): the middleware
// owns them and the handler can not set them.
func owned(name string) bool {
	return len(name) > len(ownedPrefix) && strings.EqualFold(name[:len(ownedPrefix)], ownedPrefix)
}

// checkHeaders checks the Access-Control-Request-Headers of a preflight request. When any header is allowed it
// returns the value to repeat (the checked text of the request); when only some are, it returns "". The result is
// false when the preflight must be refused: too long, too many names, an invalid name, or a name that is not allowed.
func (p *policy) checkHeaders(list string) (string, bool) {
	if list == "" {
		return "", true
	}

	if len(list) > MaxRequestHeadersLen {
		return "", false
	}

	count := 0

	for rest := list; rest != ""; {
		var name string

		name, rest, _ = strings.Cut(rest, ",")

		count++
		if count > MaxRequestHeaders {
			return "", false
		}

		name = strings.Trim(name, " \t")
		if name == "" {
			continue
		}

		if !isToken(name) {
			return "", false
		}

		if p.anyHeader {
			continue
		}

		if _, ok := p.headers[strings.ToLower(name)]; !ok {
			return "", false
		}
	}

	if p.anyHeader {
		return list, true
	}

	return "", true
}

// New returns the huma middleware. It returns the error of an invalid option or of a combination that is not safe
// ([ErrOrigin], [ErrToken], [ErrMaxAge], [ErrCredentials], [ErrConflict]). The Origin and the request headers are the
// first values of the request headers, as ctx.Header gives them; a request with more than one Origin header is never
// allowed, and a preflight with more than one Access-Control-Request-Headers header is refused.
func New(opts ...Option) (Middleware, error) {
	p, err := newPolicy(opts)
	if err != nil {
		return nil, err
	}

	return func(ctx huma.Context, next func(huma.Context)) {
		if p.grantsNothing {
			next(ctx)

			return
		}

		r := request{origin: ctx.Header(headerOrigin)}
		if r.origin != "" {
			origins, reqHeaders := headerLines(ctx)
			r.single, r.multiHeaders = origins == 1, reqHeaders > 1
			if ctx.Method() == http.MethodOptions {
				r.reqMethod = ctx.Header(headerReqMethod)
			}
		}

		if r.reqMethod != "" {
			r.reqHeaders = ctx.Header(headerReqHeaders)
			ctx.SetStatus(preflightStatus(preflight(p, humaSink{ctx: ctx}, r)))

			return
		}

		req := &humaRequest{p: p}
		if r.origin != "" {
			req.value, _ = p.originValue(r)
		}

		defer req.slot.Finish()

		next(req.slot.Wrap(ctx, req))
	}, nil
}

// preflightStatus is the status of the answer to a preflight request.
func preflightStatus(allowed bool) int {
	if allowed {
		return http.StatusNoContent
	}

	return http.StatusForbidden
}

// httpRequestOf is what the core needs of a [net/http] request.
func httpRequestOf(hr *http.Request) request {
	var r request

	if values := hr.Header[headerOrigin]; len(values) > 0 {
		r.origin, r.single = values[0], len(values) == 1
	}

	if r.origin != "" && hr.Method == http.MethodOptions {
		r.reqMethod = hr.Header.Get(headerReqMethod)
		r.reqHeaders = hr.Header.Get(headerReqHeaders)
		r.multiHeaders = len(hr.Header[headerReqHeaders]) > 1
	}

	return r
}

// headerLines is the number of Origin lines and of Access-Control-Request-Headers lines of the request.
func headerLines(ctx huma.Context) (int, int) {
	origins, reqHeaders := 0, 0

	ctx.EachHeader(func(name, _ string) {
		switch {
		case strings.EqualFold(name, headerOrigin):
			origins++
		case strings.EqualFold(name, headerReqHeaders):
			reqHeaders++
		}
	})

	return origins, reqHeaders
}

// Handler returns the [net/http] middleware, with the same options and errors as [New]. Around the router it answers
// the preflight request of every route.
func Handler(opts ...Option) (func(http.Handler) http.Handler, error) {
	p, err := newPolicy(opts)
	if err != nil {
		return nil, err
	}

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, hr *http.Request) {
			if p.grantsNothing {
				next.ServeHTTP(w, hr)

				return
			}

			r := httpRequestOf(hr)
			if r.reqMethod != "" {
				w.WriteHeader(preflightStatus(preflight(p, &httpSink{h: w.Header()}, r)))

				return
			}

			req := &httpRequest{p: p}
			if r.origin != "" {
				req.value, _ = p.originValue(r)
			}

			defer req.slot.Finish()

			next.ServeHTTP(req.slot.Wrap(w, req), hr)
		})
	}, nil
}
