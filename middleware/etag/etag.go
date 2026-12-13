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
// The package imports huma only: it has no OpenTelemetry, compression or Prometheus dependency.
package etag

import (
	"context"
	"crypto/sha1" //nolint:gosec // the ETag is a content fingerprint, not a security feature
	"encoding/hex"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/danielgtaylor/huma/v2"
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
// (the `W/` prefix is ignored on both sides).
func Matches(ifNoneMatch, tag string) bool {
	tag = strings.TrimPrefix(tag, "W/")

	for rest := ifNoneMatch; rest != ""; {
		var item string

		item, rest, _ = strings.Cut(rest, ",")
		item = strings.TrimPrefix(strings.TrimSpace(item), "W/")

		if item == "*" || item == tag {
			return true
		}
	}

	return false
}

// validatorKey is the key of the [validatorSlot] in the context of a request.
type validatorKey struct{}

// validatorSlot is what the handler of an operation tells [Validator]: the tag of the answer it is about to send.
type validatorSlot struct {
	request huma.Context
	tag     string
	matched bool
}

// hctx lets validatorContext embed the huma context without the field shadowing its Context method.
type hctx = huma.Context

// validatorContext is the huma context that the handler of an operation sees: the status of the answer decides whether
// the tag that the handler named is sent. The body is never held: it goes straight to the client.
type validatorContext struct {
	hctx

	slot   *validatorSlot
	status int
}

// SetStatus sends the tag of the answer with a 200 or a 304, before the status commits the headers. Any other status
// (an error answer included) carries no validator, whatever the handler named.
func (c *validatorContext) SetStatus(code int) {
	c.status = code

	if c.slot.tag != "" && (code == http.StatusOK || code == http.StatusNotModified) {
		c.hctx.SetHeader(headerETag, c.slot.tag)
	}

	c.hctx.SetStatus(code)
}

// Status returns the status of the answer.
func (c *validatorContext) Status() int { return c.status }

// BodyWriter drops what is written to a 304: it has no body.
func (c *validatorContext) BodyWriter() io.Writer {
	if c.status == http.StatusNotModified {
		return io.Discard
	}

	return c.hctx.BodyWriter()
}

// WithContext keeps the validator for the contexts derived from this one.
func (c *validatorContext) WithContext(ctx context.Context) huma.Context {
	return &validatorContext{hctx: huma.WithContext(c.hctx, ctx), slot: c.slot, status: c.status}
}

// Validator is the middleware of an operation whose handler knows the tag of its answer before it builds it (see
// [Revalidate]): the answer is not buffered nor hashed, and the tag is sent with a 200 or a 304 only. It looks at no
// method and no header of the request itself: the handler decides through [Revalidate] (which reads If-None-Match),
// the middleware only decides what the answer carries (the ETag header for a 200 or a 304, no body for a 304).
func Validator() Middleware {
	return func(ctx huma.Context, next func(huma.Context)) { Serve(ctx.Context(), ctx, next) }
}

// Serve is [Validator] for a middleware that has already derived the context of the request (an authentication that
// put its result there): ctx is the context of the request that the handler sees, and the validator is a value of it,
// so the context of the operation is derived once and not once more by a second middleware (every derived context of
// a huma operation copies the request).
func Serve(ctx context.Context, hctx huma.Context, next func(huma.Context)) {
	slot := &validatorSlot{request: hctx}

	next(&validatorContext{hctx: huma.WithContext(hctx, context.WithValue(ctx, validatorKey{}, slot)), slot: slot})
}

// Revalidate names tag as the ETag of the answer that the handler sends if it succeeds, and reports whether the
// request holds it in If-None-Match: the handler then answers 304 (the status the middleware sends the tag with) and
// builds nothing. The handler calls it after every check that can refuse the request, and only with the tag of the
// answer it would send now. Without [Validator] in the operation (or with an empty tag) it names nothing and reports
// false.
func Revalidate(ctx context.Context, tag string) bool {
	slot, ok := ctx.Value(validatorKey{}).(*validatorSlot)
	if !ok || tag == "" {
		return false
	}

	slot.tag = tag
	slot.matched = false

	// the method value is the one allocation of the walk: the state it reads is the slot, which the request has
	slot.request.EachHeader(slot.match)

	return slot.matched
}

// match is the visitor of the headers of the request: it reports in the slot whether one If-None-Match line holds the
// tag of the answer.
func (s *validatorSlot) match(key, value string) {
	if !s.matched && strings.EqualFold(key, headerIfNoneMatch) {
		s.matched = Matches(value, s.tag)
	}
}
