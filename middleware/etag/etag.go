// Package etag is conditional request support: the entity tag of a response body, the weak comparison of RFC 9110
// section 13.1.2 for If-None-Match, and a huma middleware ([Validator]) that lets the handler of an operation answer
// 304 Not Modified before it builds the answer.
//
// [BodyTag] makes a strong tag from a body, [Matches] and [MatchesAny] compare the If-None-Match lines of a request
// with a tag. A plain [net/http] handler uses these two directly. A huma operation adds [Validator] and its handler
// calls [Revalidate] with the tag of the answer it is about to send: when the request holds that tag the handler
// answers 304 and builds nothing, and the middleware sends the ETag header with the 200 or the 304 and drops any body
// written to the 304 (RFC 9110 section 15.4.5).
//
// # Internet-facing defaults
//
// Only a GET or a HEAD request can hold a tag: RFC 9110 section 13.1.2 makes If-None-Match a cache validator for those
// two, and for any other method a precondition on a change of state, so a 304 for a PUT could make it skip its work.
// [Revalidate] names the tag and reports false for another method. A server that serves read-style POST routes with an
// ETag (a query with a body) names the methods itself, [WithMethods] being the one option that loosens the rule:
//
//	etag.Validator(etag.WithMethods(http.MethodGet, http.MethodHead, http.MethodPost))
//
// The validator is a huma middleware and has no [net/http] form: its context hides the writer behind it, so that a
// handler can not reach [io.ReaderFrom], [http.Hijacker] or `http.ServeContent` on it (the unwrap of an adapter does
// not get through, it panics) and write an answer that the validator did not see. A tag may be as long as the handler
// wants (net/http limits no response header, a proxy may). A call of [Revalidate] with no valid tag takes the earlier
// tag back: a handler bug then sends no ETag, and never one for other content.
//
// Put the validator in the operation, or after the compression middleware. With the validator in front of compression
// (registered before it), the tag stays STRONG on compressed bytes, because compression marks a tag weak only when it
// sees it: the same strong tag then stands for two byte sequences (the compressed and the plain body), which a cache or
// a range request can mix up. A flushed stream that answers 304 there also carries the `Content-Encoding` that
// compression chose before the status was known (with no body byte): the middleware can neither see nor remove a
// response header of the context behind it.
//
// The package imports huma only: it has no OpenTelemetry, compression or Prometheus dependency.
package etag

import (
	"context"
	"crypto/sha1" //nolint:gosec // the ETag is a content fingerprint, not a security feature
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/danielgtaylor/huma/v2"

	"github.com/blackbirdworks/huma-middleware/internal/startwriter"
)

// Middleware is the huma middleware signature.
type Middleware = func(ctx huma.Context, next func(huma.Context))

const (
	// headerETag is the validator header of a response.
	headerETag = "ETag"
	// headerIfNoneMatch is the conditional header of a request.
	headerIfNoneMatch = "If-None-Match"
	// decimal is the base of the length in a tag.
	decimal = 10
	// maxTagLen is the room of a tag of [BodyTag]: two quotes, a length, a dash and the 40 digits of a SHA-1.
	maxTagLen = 2 + 20 + 1 + 2*sha1.Size
)

// BodyTag is the ETag of a response body: strong, the length of the body and its SHA-1 in hexadecimal, in double
// quotes. It does not allocate but for the tag it returns.
func BodyTag(body []byte) string {
	//nolint:gosec // G401: SHA-1 is used as an HTTP ETag content fingerprint, not for security
	sum := sha1.Sum(body)

	var buf [maxTagLen]byte

	tag := append(buf[:0], '"')
	tag = strconv.AppendInt(tag, int64(len(body)), decimal)
	tag = append(tag, '-')
	tag = hex.AppendEncode(tag, sum[:])
	tag = append(tag, '"')

	return string(tag)
}

// MatchesAny is [Matches] for the lines of the If-None-Match header of a request: several lines are one comma
// separated list (RFC 9110 section 5.3).
func MatchesAny(lines []string, tag string) bool {
	for _, line := range lines {
		if Matches(line, tag) {
			return true
		}
	}

	return false
}

// Matches reports whether an If-None-Match header value matches the entity tag, as RFC 9110 section 13.1.2 defines
// it: the value is `*`, or a comma separated list of entity tags that is compared to the tag with the weak comparison
// (the `W/` prefix is ignored on both sides). The list is split at the commas outside the quotes of an entity tag
// (`"a,b"` is one tag, the opaque tag may hold a comma or a star), and an entity tag with no closing quote ends the
// list without a match. The walk is linear in the length of the value and allocates nothing.
func Matches(ifNoneMatch, tag string) bool {
	tag = strings.TrimPrefix(tag, "W/")

	for i := 0; i < len(ifNoneMatch); {
		// white space and the commas between items (the empty items of RFC 9110 section 5.6.1.2)
		for i < len(ifNoneMatch) && (ifNoneMatch[i] == ' ' || ifNoneMatch[i] == '\t' || ifNoneMatch[i] == ',') {
			i++
		}

		if strings.HasPrefix(ifNoneMatch[i:], "W/") {
			i += len("W/")
		}

		item, next, closed := nextItem(ifNoneMatch, i)
		if !closed {
			return false
		}

		if item == "*" || item == tag {
			return true
		}

		i = next
	}

	return false
}

// nextItem is the item of the list that starts at from, and where the walk goes on: a quoted entity tag ends at its
// closing quote, anything else at the next comma. Junk after a
// closing quote makes an empty item, which matches nothing. The results are the item, where the walk goes on, and
// false for a quote that is never closed.
func nextItem(list string, from int) (string, int, bool) {
	if from >= len(list) {
		return "", from, true
	}

	if list[from] != '"' {
		end := len(list)
		if comma := strings.IndexByte(list[from:], ','); comma >= 0 {
			end = from + comma
		}

		return strings.TrimRight(list[from:end], " \t"), end, true
	}

	quote := strings.IndexByte(list[from+1:], '"')
	if quote < 0 {
		return "", len(list), false
	}

	end := from + 1 + quote + 1
	item := list[from:end]
	rest := end

	for rest < len(list) && (list[rest] == ' ' || list[rest] == '\t') {
		rest++
	}

	if rest < len(list) && list[rest] != ',' {
		// junk after the tag: the item is malformed, skip to the next comma
		if comma := strings.IndexByte(list[rest:], ','); comma >= 0 {
			return "", rest + comma, true
		}

		return "", len(list), true
	}

	return item, rest, true
}

// validatorKey is the key of the [validatorSlot] in the context of a request.
type validatorKey struct{}

// validatorSlot is what the handler of an operation tells [Validator]: the tag of the answer it is about to send, and
// the status that was set (one value for every context derived from the one of the request).
type validatorSlot struct {
	request huma.Context
	tag     string
	status  int
	methods methodSet
	matched bool
}

// methodSet is the set of request methods that can hold a tag, one bit for each of the nine standard methods.
type methodSet uint16

const (
	bitGet methodSet = 1 << iota
	bitHead
	bitPost
	bitPut
	bitPatch
	bitDelete
	bitConnect
	bitOptions
	bitTrace

	// safeMethods is the default: the methods for which RFC 9110 section 13.1.2 makes If-None-Match a cache validator.
	safeMethods = bitGet | bitHead
)

// methodBits maps each standard method token (upper case, as the RFC writes it) to its bit.
func methodBits(method string) methodSet {
	switch method {
	case http.MethodGet:
		return bitGet
	case http.MethodHead:
		return bitHead
	case http.MethodPost:
		return bitPost
	case http.MethodPut:
		return bitPut
	case http.MethodPatch:
		return bitPatch
	case http.MethodDelete:
		return bitDelete
	case http.MethodConnect:
		return bitConnect
	case http.MethodOptions:
		return bitOptions
	case http.MethodTrace:
		return bitTrace
	default:
		return 0
	}
}

// ErrMethods is the error of [WithMethods] for an empty list, or a method that is not one of the nine standard
// methods written in upper case.
var ErrMethods = errors.New("etag: methods must be a non-empty list of standard upper case methods")

// Option configures [Validator] and [NewPolicy].
type Option func(*Policy) error

// Policy is what a [Validator] is configured with: the request methods that can hold a tag. The zero value is the
// default, GET and HEAD only. Build one with [NewPolicy]; [Policy.Serve] is [Serve] under it.
type Policy struct {
	methods methodSet
}

// NewPolicy applies the options, and returns [ErrMethods] (wrapped) for an invalid [WithMethods].
func NewPolicy(opts ...Option) (Policy, error) {
	var p Policy

	for _, opt := range opts {
		if err := opt(&p); err != nil {
			return Policy{}, err
		}
	}

	return p, nil
}

// WithMethods names the request methods for which a held tag is answered 304 (and for which [Revalidate] reports it).
// The default is GET and HEAD only: RFC 9110 section 13.1.2 makes If-None-Match a cache validator for those, and for
// any other method a precondition on a change of state, so a 304 for a PUT could make it skip its work. A server that
// reads through a POST (a query with a body) and revalidates it names it:
//
//	etag.Validator(etag.WithMethods(http.MethodGet, http.MethodHead, http.MethodPost))
//
// The list is exactly the methods that can take a 304 (name GET and HEAD again if they are wanted). An empty list, or
// a method that is not one of the standard ones in upper case, is [ErrMethods] at construction.
func WithMethods(methods ...string) Option {
	return func(p *Policy) error {
		var set methodSet

		for _, method := range methods {
			bits := methodBits(method)
			if bits == 0 {
				return fmt.Errorf("%w: %q", ErrMethods, method)
			}

			set |= bits
		}

		if set == 0 {
			return fmt.Errorf("%w: empty list", ErrMethods)
		}

		p.methods = set

		return nil
	}
}

// allowed is the set of methods of the policy: the default for the zero value.
func (p Policy) allowed() methodSet {
	if p.methods == 0 {
		return safeMethods
	}

	return p.methods
}

// hctx lets validatorContext embed the huma context without the field shadowing its Context method.
type hctx = huma.Context

// validatorContext is the huma context that the handler of an operation sees: the status of the answer decides whether
// the tag that the handler named is sent. The body is never held: it goes straight to the client, but for a 304, which
// has none.
type validatorContext struct {
	hctx

	slot *validatorSlot
}

// SetStatus sends the tag of the answer with a 200 or a 304, before the status commits the headers. Any other status
// (an error answer included) carries no validator, whatever the handler named.
func (c *validatorContext) SetStatus(code int) {
	c.slot.status = code

	if c.slot.tag != "" && (code == http.StatusOK || code == http.StatusNotModified) {
		c.hctx.SetHeader(headerETag, c.slot.tag)
	}

	c.hctx.SetStatus(code)
}

// Unwrap returns the context this one wraps, which adapters' Unwrap helpers and the recovery middleware follow: without
// it the response writer is hidden, and a recovered panic could not take back the headers the handler set.
func (c *validatorContext) Unwrap() huma.Context { return c.hctx }

// Status returns the status of the answer, as every derived context sees it.
func (c *validatorContext) Status() int { return c.slot.status }

// BodyWriter is the writer of the body. It decides at each write, and not once when it is asked for, whether the
// answer is a 304, which has no body: a middleware that took the writer before the handler chose the status (an access
// log, for one) still gets nothing through to the client.
func (c *validatorContext) BodyWriter() io.Writer { return c }

// Write sends the bytes to the body of the answer, and drops them when the status is 304.
func (c *validatorContext) Write(p []byte) (int, error) {
	c.begin()

	if c.slot.status == http.StatusNotModified {
		return len(p), nil
	}

	return c.hctx.BodyWriter().Write(p)
}

// begin starts an answer whose handler set no status: the first write or flush commits it, and a status cannot change
// once the headers are out, so this is where the request is validated. An answer that holds the tag it named is a
// 304, any other is a 200, and both carry the tag. An answer that named no tag and flushes first commits nothing: the
// writer behind decides, as it would without the validator.
func (c *validatorContext) begin() {
	// an informational status (103 Early Hints) starts nothing: the final status is still to come
	if c.slot.status != 0 && !startwriter.Interim(c.slot.status) {
		return
	}

	switch {
	case c.slot.tag != "" && c.slot.matched:
		c.SetStatus(http.StatusNotModified)
	default:
		c.SetStatus(http.StatusOK)
	}
}

// Flush sends what the body writer holds, so that a stream (server-sent events) behind the validator keeps flushing.
func (c *validatorContext) Flush() { _ = c.FlushError() }

// FlushError flushes the writer behind and returns what it reports ([http.ErrNotSupported] when it can not flush).
func (c *validatorContext) FlushError() error {
	switch w := c.hctx.BodyWriter().(type) {
	case interface{ FlushError() error }:
		c.beginFlush()

		return w.FlushError() //nolint:wrapcheck // the writer's own error
	case http.Flusher:
		c.beginFlush()
		w.Flush()

		return nil
	default:
		return fmt.Errorf("etag: flush: %w", http.ErrNotSupported)
	}
}

// beginFlush makes a flush before any status the commit point of a tagged answer: flushed as it is, the headers
// would go out without the tag, or as a 200 where the request holds it. Without a tag there is nothing to commit.
func (c *validatorContext) beginFlush() {
	if c.slot.tag != "" {
		c.begin()
	}
}

// WithContext keeps the validator for the contexts derived from this one.
func (c *validatorContext) WithContext(ctx context.Context) huma.Context {
	return &validatorContext{hctx: huma.WithContext(c.hctx, ctx), slot: c.slot}
}

// Validator is the middleware of an operation whose handler knows the tag of its answer before it builds it (see
// [Revalidate]): the answer is not buffered nor hashed, and the tag is sent with a 200 or a 304 only. It looks at no
// method and no header of the request itself: the handler decides through [Revalidate] (which reads If-None-Match),
// the middleware only decides what the answer carries (the ETag header for a 200 or a 304, no body for a 304). The
// method decides only whether [Revalidate] may report a held tag: GET and HEAD unless [WithMethods] names others. The
// error is that of an invalid option.
func Validator(opts ...Option) (Middleware, error) {
	policy, err := NewPolicy(opts...)
	if err != nil {
		return nil, err
	}

	return func(ctx huma.Context, next func(huma.Context)) { policy.Serve(ctx.Context(), ctx, next) }, nil
}

// Serve is [Validator] for a middleware that has already derived the context of the request (an authentication that
// put its result there): ctx is the context of the request that the handler sees, and the validator is a value of it,
// so the context of the operation is derived once and not once more by a second middleware (every derived context of
// a huma operation copies the request).
func (p Policy) Serve(ctx context.Context, hctx huma.Context, next func(huma.Context)) {
	slot := &validatorSlot{request: hctx, methods: p.allowed()}
	vctx := &validatorContext{hctx: huma.WithContext(hctx, context.WithValue(ctx, validatorKey{}, slot)), slot: slot}

	next(vctx)

	// a handler that named a tag and returned having sent nothing (an empty stream) still answers with it: the answer is
	// a 200 or a 304 as for any other. A final status that was set, or an answer that started, is left as it is.
	vctx.beginFlush()
}

// Revalidate names tag as the ETag of the answer that the handler sends if it succeeds, and reports whether the
// request holds it in If-None-Match: the handler then answers 304 (the status the middleware sends the tag with) and
// builds nothing. The handler calls it after every check that can refuse the request, and only with the tag of the
// answer it would send now. Without [Validator] in the operation, or with an empty tag or one that is not an entity tag
// (a double quoted run of printable characters, `W/` first when weak), it names nothing and reports false; a later call
// replaces the tag of an earlier one, so a call with no valid tag takes the earlier tag back. Only a request whose
// method the [Validator] was given can hold the tag, GET and HEAD unless [WithMethods] says otherwise (RFC 9110
// section 13.1.2): for another method it names the tag and reports false.
func Revalidate(ctx context.Context, tag string) bool {
	slot, ok := ctx.Value(validatorKey{}).(*validatorSlot)
	if !ok {
		return false
	}

	// the last call names the tag of the answer: an empty tag, or one that is no entity tag (it would go out as an ETag
	// header that a cache or a proxy can not read), names nothing
	slot.tag = ""
	slot.matched = false

	if !validTag(tag) {
		return false
	}

	slot.tag = tag

	if methodBits(slot.request.Method())&slot.methods == 0 {
		return false
	}

	// the method value is the one allocation of the walk: the state it reads is the slot, which the request has
	slot.request.EachHeader(slot.match)

	return slot.matched
}

// validTag says whether tag is an entity tag as RFC 9110 section 8.8.3 writes it: an optional `W/`, then a double
// quoted run of bytes that are not a double quote, a control character, a space or DEL (a tag that holds a line break
// could otherwise split the header it is sent in).
func validTag(tag string) bool {
	tag = strings.TrimPrefix(tag, "W/")
	if len(tag) < len(`""`) || tag[0] != '"' || tag[len(tag)-1] != '"' {
		return false
	}

	for i := 1; i < len(tag)-1; i++ {
		if c := tag[i]; c <= ' ' || c == '"' || c == 0x7f {
			return false
		}
	}

	return true
}

// match is the visitor of the headers of the request: it reports in the slot whether one If-None-Match line holds the
// tag of the answer.
func (s *validatorSlot) match(key, value string) {
	if !s.matched && strings.EqualFold(key, headerIfNoneMatch) {
		s.matched = Matches(value, s.tag)
	}
}
