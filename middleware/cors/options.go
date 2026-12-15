package cors

import (
	"encoding/binary"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	// DefaultMaxAge is how long a browser may cache an answer to a preflight request when [WithMaxAge] is not given.
	DefaultMaxAge = 10 * time.Minute
	// MaxMaxAge is the largest value [WithMaxAge] takes: 24 hours, the highest cap of the browsers (Firefox; Chromium
	// stops at two hours), so that a longer value has no effect anywhere and a mistake in a unit is caught.
	MaxMaxAge = 24 * time.Hour
	// MaxRequestHeaders is the number of names that the Access-Control-Request-Headers of a preflight request may
	// hold. A preflight with more is refused, never cut.
	MaxRequestHeaders = 64
	// MaxRequestHeadersLen is the length in bytes that the Access-Control-Request-Headers of a preflight request may
	// have. A preflight with more is refused, never cut.
	MaxRequestHeadersLen = 4096

	nullOrigin       = "null"
	schemeHTTP       = "http"
	schemeHTTPS      = "https"
	defaultPortHTTP  = 80
	defaultPortHTTPS = 443
	maxPort          = 65535
	ipv6Groups       = 8
)

var (
	// ErrOrigin is the error of [WithOrigins] for an origin that is not `scheme://host[:port]` with the scheme http
	// or https (or the exact text null), for a wildcard in it, or for a byte that can not be in a header. An origin
	// is accepted only when it is what a browser sends for itself: an IPv4 address in four decimal parts without a
	// trailing dot, an IPv6 address in the browser's compressed lower case form (the IPv4-mapped one as
	// [::ffff:102:304], never with a dotted tail) are refused in any other spelling, because a browser would never
	// send it. A DNS name keeps its trailing dot: `https://example.com.` is another origin than `https://example.com`.
	ErrOrigin = errors.New("cors: invalid origin")
	// ErrToken is the error of [WithMethods], [WithHeaders] and [WithExposeHeaders] for a name that is not an HTTP
	// token (CR, LF and every other byte that can not be in a header name are refused), for the wildcard `*`, and
	// for a forbidden method (CONNECT, TRACE, TRACK).
	ErrToken = errors.New("cors: invalid method or header name")
	// ErrMaxAge is the error of [WithMaxAge] for a negative value, for a positive one below a second, and for one
	// above [MaxMaxAge].
	ErrMaxAge = errors.New("cors: invalid max age")
	// ErrCredentials is the error of [New] and [Handler] for credentials combined with anything that would make them
	// accessible to any site: the wildcard origin, the origin null, any request header.
	ErrCredentials = errors.New("cors: credentials need an explicit list of origins, headers and no null origin")
	// ErrConflict is the error of [New] and [Handler] for [WithAnyOrigin] together with [WithOrigins].
	ErrConflict = errors.New("cors: WithAnyOrigin and WithOrigins can not be combined")
)

// Option configures [New] and [Handler].
type Option func(*config) error

type config struct {
	origins     []string
	methods     []string
	headers     []string
	expose      []string
	maxAge      time.Duration
	anyOrigin   bool
	anyHeader   bool
	credentials bool
}

// WithOrigins lists the origins that may read the responses: exact matches, compared as the Fetch standard serializes
// an origin. Each is `scheme://host[:port]`, the scheme http or https, with no path, query, fragment or user, no
// wildcard and ASCII only (an internationalized host is written in punycode). The scheme and the host are lower
// cased and the
// default port of the scheme (80, 443) is dropped, so `HTTPS://Example.COM:443` and `https://example.com` are the same
// entry. The exact text `null` allows the opaque origin of a sandboxed frame or a local file, which any page can
// produce: list it only knowingly, it can not be combined with [WithCredentials].
//
// A request is allowed when its Origin header EQUALS an entry byte for byte (a browser sends the canonical form, so
// `https://example.com:443` from a client that is not a browser is not allowed for `https://example.com`: no match is
// the safe side). Called more than once the lists add up. An invalid entry is [ErrOrigin] at construction.
func WithOrigins(origins ...string) Option {
	origins = slices.Clone(origins)

	return func(c *config) error {
		for _, origin := range origins {
			canonical, err := canonicalOrigin(origin)
			if err != nil {
				return err
			}

			c.origins = append(c.origins, canonical)
		}

		return nil
	}
}

// WithAnyOrigin allows every origin with `Access-Control-Allow-Origin: *`, for a public API that serves the same to
// everybody (no cookies, no credentials: the browser does not send them to a `*` answer). It is explicit, never the
// default, and it is refused together with [WithCredentials] ([ErrCredentials]) and with [WithOrigins] ([ErrConflict]):
// `*` never turns into the reflection of the request origin.
func WithAnyOrigin() Option {
	return func(c *config) error {
		c.anyOrigin = true

		return nil
	}
}

// WithMethods lists the methods that a preflight request may ask for. The default is GET, HEAD and POST (the methods
// that need no preflight of their own, and so the least a page can do). A method is an HTTP token, `*` is refused, and
// so are CONNECT, TRACE and TRACK, which a browser never sends across origins ([ErrToken]). Called more than once the
// lists add up.
func WithMethods(methods ...string) Option {
	methods = slices.Clone(methods)

	return func(c *config) error {
		for _, method := range methods {
			if !isToken(method) || method == headerStar ||
				slices.ContainsFunc([]string{"CONNECT", "TRACE", "TRACK"}, func(f string) bool {
					return strings.EqualFold(f, method)
				}) {
				return fmt.Errorf("%w: method %q", ErrToken, method)
			}

			c.methods = append(c.methods, method)
		}

		return nil
	}
}

// WithHeaders lists the request headers that a preflight request may ask for, compared case-insensitively (the Fetch
// standard compares header names that way). The default is none: a request that needs a header outside the safelist
// (Content-Type: application/json, Authorization, a custom header) is refused until it is named here. Each name is an
// HTTP token ([ErrToken]); `*` is refused, see [WithAnyHeader]. Called more than once the lists add up.
func WithHeaders(headers ...string) Option {
	headers = slices.Clone(headers)

	return func(c *config) error {
		for _, header := range headers {
			if !isToken(header) || header == headerStar {
				return fmt.Errorf("%w: header %q", ErrToken, header)
			}

			c.headers = append(c.headers, strings.ToLower(header))
		}

		return nil
	}
}

// WithAnyHeader allows every request header: the answer to a preflight request repeats the names that it asked for,
// after they were checked to be valid header names (no more than [MaxRequestHeaders] of them and
// [MaxRequestHeadersLen] bytes, else the preflight is refused). It is for an API without credentials, refused together
// with [WithCredentials] ([ErrCredentials]), and it replaces [WithHeaders].
func WithAnyHeader() Option {
	return func(c *config) error {
		c.anyHeader = true

		return nil
	}
}

// WithExposeHeaders lists the response headers that a script of an allowed origin may read, besides the safelisted ones
// (Access-Control-Expose-Headers). Each name is an HTTP token ([ErrToken]); `*` is refused. Called more than once the
// lists add up.
func WithExposeHeaders(headers ...string) Option {
	headers = slices.Clone(headers)

	return func(c *config) error {
		for _, header := range headers {
			if !isToken(header) || header == headerStar {
				return fmt.Errorf("%w: exposed header %q", ErrToken, header)
			}

			c.expose = append(c.expose, header)
		}

		return nil
	}
}

// WithCredentials lets a page of an allowed origin send cookies and other credentials
// (Access-Control-Allow-Credentials: true). It needs a list of origins: with [WithAnyOrigin], with the origin `null` or
// with [WithAnyHeader] [New] and [Handler] return [ErrCredentials], so that credentials are never reachable from an
// origin the application did not name.
func WithCredentials() Option {
	return func(c *config) error {
		c.credentials = true

		return nil
	}
}

// WithMaxAge sets how long a browser may cache the answer to a preflight request (Access-Control-Max-Age, whole
// seconds). The default is [DefaultMaxAge]; 0 sends no header (the browser then uses its own default, 5 seconds). A
// negative value, a positive one below a second and one above [MaxMaxAge] are [ErrMaxAge] at construction.
func WithMaxAge(d time.Duration) Option {
	return func(c *config) error {
		if d < 0 || d > MaxMaxAge || (d > 0 && d < time.Second) {
			return fmt.Errorf("%w: %v", ErrMaxAge, d)
		}

		c.maxAge = d

		return nil
	}
}

// canonicalOrigin is the serialization of an origin (lower case scheme and host, no default port), or an error.
func canonicalOrigin(origin string) (string, error) {
	if origin == nullOrigin {
		return origin, nil
	}

	u := parseOrigin(origin)
	if u == nil {
		return "", fmt.Errorf("%w: %q", ErrOrigin, origin)
	}

	host, port := strings.ToLower(u.Hostname()), u.Port()
	if !canonicalHost(host) {
		return "", fmt.Errorf("%w: %q", ErrOrigin, origin)
	}

	if strings.ContainsRune(host, ':') {
		host = "[" + host + "]"
	}

	if port != "" {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > maxPort {
			return "", fmt.Errorf("%w: %q", ErrOrigin, origin)
		}

		if (u.Scheme != schemeHTTP || n != defaultPortHTTP) && (u.Scheme != schemeHTTPS || n != defaultPortHTTPS) {
			host += ":" + strconv.Itoa(n)
		}
	}

	return u.Scheme + "://" + host, nil
}

// canonicalHost reports whether an IP address host is written as a browser serializes it (WHATWG URL host serializer:
// an IPv4 address in four decimal parts, an IPv6 address in lower case, with the longest run of zero groups compressed
// and never with an IPv4 tail, an IPv4-mapped one included: [::ffff:102:304]). A browser sends that form, so any other
// spelling of the same address would be configured but never match. A name that is not an address is as it is: a
// trailing dot stays part of a DNS name (a browser keeps it, and `example.com.` is another origin than `example.com`),
// but an address with a trailing dot is read by a browser as the address without it, so it is refused.
func canonicalHost(host string) bool {
	if addr, err := netip.ParseAddr(host); err == nil {
		if addr.Is4() {
			return addr.String() == host
		}

		return serializeIPv6(addr) == host
	}

	// a last label that is a number is an IPv4 address in a short or other base spelling for a browser, also when it
	// is followed by one dot
	name := strings.TrimSuffix(host, ".")
	last := name[strings.LastIndexByte(name, '.')+1:]

	return !numeric(last)
}

// serializeIPv6 is the text that a browser writes for an IPv6 address: groups of lower case hexadecimal with no leading
// zero, and the first longest run of two or more zero groups replaced by "::".
func serializeIPv6(addr netip.Addr) string {
	b := addr.As16()

	var groups [ipv6Groups]uint16
	for i := range groups {
		groups[i] = binary.BigEndian.Uint16(b[2*i:])
	}

	start, size := -1, 1
	for i := 0; i < len(groups); {
		if groups[i] != 0 {
			i++

			continue
		}

		j := i
		for j < len(groups) && groups[j] == 0 {
			j++
		}

		if j-i > size {
			start, size = i, j-i
		}

		i = j
	}

	var out strings.Builder

	for i := 0; i < len(groups); i++ {
		if i == start {
			out.WriteString("::")

			i += size - 1

			continue
		}

		if i > 0 && i != start+size {
			out.WriteByte(':')
		}

		out.WriteString(strconv.FormatUint(uint64(groups[i]), 16))
	}

	return out.String()
}

// numeric reports whether the label is decimal digits or a 0x hexadecimal number.
func numeric(label string) bool {
	digits := label
	if len(label) > 2 && label[0] == '0' && (label[1] == 'x' || label[1] == 'X') {
		digits = label[2:]
	}

	for i := range len(digits) {
		if c := digits[i]; (c < '0' || c > '9') && (digits == label || (c < 'a' || c > 'f') && (c < 'A' || c > 'F')) {
			return false
		}
	}

	return true
}

// parseOrigin is the parsed origin, or nil when the text is anything else than scheme://host[:port] with the scheme
// http or https: a byte that is not printable ASCII, a wildcard, an escape, a backslash, a path, a query, a fragment or
// a user. The scheme comes back in lower case (the parser does it).
func parseOrigin(origin string) *url.URL {
	if !plainOrigin(origin) {
		return nil
	}

	u, err := url.Parse(origin)
	if err != nil || (u.Scheme != schemeHTTP && u.Scheme != schemeHTTPS) || u.User != nil || u.Opaque != "" ||
		u.Path != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.Hostname() == "" {
		return nil
	}

	return u
}

// plainOrigin reports whether the text has only printable ASCII bytes, and none of the backslash, the percent sign (an
// escape) and the star (a wildcard).
func plainOrigin(origin string) bool {
	for i := range len(origin) {
		if b := origin[i]; b <= ' ' || b >= 0x7f || b == '\\' || b == '%' || b == '*' {
			return false
		}
	}

	return true
}

// isToken reports whether s is a non-empty HTTP token (RFC 9110 section 5.6.2).
func isToken(s string) bool {
	if s == "" {
		return false
	}

	for i := range len(s) {
		if !isTchar(s[i]) {
			return false
		}
	}

	return true
}

// isTchar is the set of bytes of a token.
func isTchar(b byte) bool {
	switch {
	case b >= 'a' && b <= 'z', b >= 'A' && b <= 'Z', b >= '0' && b <= '9':
		return true
	default:
		return strings.IndexByte("!#$%&'*+-.^_`|~", b) >= 0
	}
}
