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
//   - Vary: Origin is added (never replaced, never repeated) to every response that the middleware can grant, also when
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
//   - A request without an Origin header costs one map lookup of the request and the Vary of the response (with a
//     configured grant: the answer then depends on whether the request has an Origin, so a cache must be told).
//
// # Order
//
// The CORS headers must be on every answer an allowed page is to read, the 401 of an authentication layer, a 304, a 429
// and the 500 of a recovered panic included: a browser hides the status of an answer without them. Put the middleware
// outside (before) those layers and the recovery: net/http form around the router, or the first huma middleware. The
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
)

// policy is the validated configuration, immutable after construction and shared by every request.
type policy struct {
	// origins maps an allowed origin to the one element slice that is the value written for it.
	origins       map[string][]string
	methods       map[string]struct{}
	headers       map[string]struct{}
	star          []string
	credentials   []string
	allowMethods  []string
	allowHeaders  []string
	expose        []string
	maxAge        []string
	varyOrigin    []string
	varyMethod    []string
	varyHeaders   []string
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
	one := func(s string) []string { return []string{s}[:1:1] }

	p := &policy{
		origins:       make(map[string][]string, len(c.origins)),
		methods:       map[string]struct{}{},
		headers:       map[string]struct{}{},
		star:          one("*"),
		credentials:   one("true"),
		varyOrigin:    one(headerOrigin),
		varyMethod:    one(headerReqMethod),
		varyHeaders:   one(headerReqHeaders),
		anyOrigin:     c.anyOrigin,
		anyHeader:     c.anyHeader,
		credsOn:       c.credentials,
		grantsNothing: !c.anyOrigin && len(c.origins) == 0,
	}

	for _, o := range c.origins {
		p.origins[o] = one(o)
	}

	methods := c.methods
	if len(methods) == 0 {
		methods = []string{http.MethodGet, http.MethodHead, http.MethodPost}
	}

	for _, m := range methods {
		p.methods[m] = struct{}{}
	}

	p.allowMethods = one(joinUnique(methods))

	if len(c.headers) > 0 {
		for _, h := range c.headers {
			p.headers[h] = struct{}{}
		}

		p.allowHeaders = one(joinUnique(c.headers))
	}

	if len(c.expose) > 0 {
		p.expose = one(joinUnique(c.expose))
	}

	if seconds := int(c.maxAge.Seconds()); seconds > 0 {
		p.maxAge = one(strconv.Itoa(seconds))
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
// parameter of [serve] so that the call costs nothing.
type sink interface {
	// set writes a value that the policy owns: the slice is shared by every response and is not changed afterwards.
	set(name string, value []string)
	// setText writes a value built for this request.
	setText(name, value string)
	// vary adds the token (the only element of the slice) to Vary, unless Vary already has it.
	vary(token []string)
}

// outcome is what the middleware does with the request after the headers were written.
type outcome int

const (
	// pass sends the request on to the handler.
	pass outcome = iota
	// allow answers the preflight request with 204.
	allow
	// refuse answers the preflight request with 403.
	refuse
)

// serve decides a request that has an Origin header. preflight is true for OPTIONS with a request method.
func serve[S sink](p *policy, s S, origin string, preflight bool, reqMethod, reqHeaders string) outcome {
	value, allowed := p.originValue(origin)

	if !preflight {
		if allowed {
			grant(p, s, value)
		}

		return pass
	}

	s.vary(p.varyMethod)
	s.vary(p.varyHeaders)

	if !allowed {
		return refuse
	}

	if _, ok := p.methods[reqMethod]; !ok {
		return refuse
	}

	reflected, ok := p.checkHeaders(reqHeaders)
	if !ok {
		return refuse
	}

	s.set(headerAllowOrigin, value)
	s.set(headerAllowMethods, p.allowMethods)

	switch {
	case reflected != "":
		s.setText(headerAllowHeaders, reflected)
	case p.allowHeaders != nil && reqHeaders != "":
		s.set(headerAllowHeaders, p.allowHeaders)
	}

	if p.credsOn {
		s.set(headerAllowCreds, p.credentials)
	}

	if p.maxAge != nil {
		s.set(headerMaxAge, p.maxAge)
	}

	return allow
}

// grant writes the headers of an allowed request that is not a preflight.
func grant[S sink](p *policy, s S, origin []string) {
	s.set(headerAllowOrigin, origin)

	if p.credsOn {
		s.set(headerAllowCreds, p.credentials)
	}

	if p.expose != nil {
		s.set(headerExpose, p.expose)
	}
}

// originValue is the value of Access-Control-Allow-Origin for the origin of a request, and whether it is allowed.
func (p *policy) originValue(origin string) ([]string, bool) {
	if p.anyOrigin {
		return p.star, true
	}

	value, ok := p.origins[origin]

	return value, ok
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
// first values of the request headers, as ctx.Header gives them.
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

		s := humaSink{ctx: ctx}
		s.vary(p.varyOrigin)

		origin := ctx.Header(headerOrigin)
		if origin == "" {
			next(ctx)

			return
		}

		reqMethod := ""
		if ctx.Method() == http.MethodOptions {
			reqMethod = ctx.Header(headerReqMethod)
		}

		switch serve(p, s, origin, reqMethod != "", reqMethod, ctx.Header(headerReqHeaders)) {
		case allow:
			ctx.SetStatus(http.StatusNoContent)
		case refuse:
			ctx.SetStatus(http.StatusForbidden)
		case pass:
			next(ctx)
		}
	}, nil
}

// Handler returns the [net/http] middleware, with the same options and errors as [New]. Around the router it answers
// the preflight request of every route.
func Handler(opts ...Option) (func(http.Handler) http.Handler, error) {
	p, err := newPolicy(opts)
	if err != nil {
		return nil, err
	}

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if p.grantsNothing {
				next.ServeHTTP(w, r)

				return
			}

			s := httpSink{h: w.Header()}
			s.vary(p.varyOrigin)

			origin := ""
			if values := r.Header[headerOrigin]; len(values) > 0 {
				origin = values[0]
			}

			if origin == "" {
				next.ServeHTTP(w, r)

				return
			}

			reqMethod := ""
			if r.Method == http.MethodOptions {
				reqMethod = r.Header.Get(headerReqMethod)
			}

			switch serve(p, s, origin, reqMethod != "", reqMethod, r.Header.Get(headerReqHeaders)) {
			case allow:
				w.WriteHeader(http.StatusNoContent)
			case refuse:
				w.WriteHeader(http.StatusForbidden)
			case pass:
				next.ServeHTTP(w, r)
			}
		})
	}, nil
}
