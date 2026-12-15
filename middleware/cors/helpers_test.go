package cors_test

import (
	"context"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/blackbirdworks/huma-middleware/middleware/cors"
)

const (
	app        = "https://app.example.com"
	evil       = "https://evil.example"
	other      = "https://other.example"
	local      = "http://localhost:3000"
	twoNames   = "x-a,x-b"
	hOriginIn  = "Origin"
	nullText   = "null"
	trueText   = "true"
	postText   = "POST"
	listGHP    = "GET, HEAD, POST"
	typeName   = "content-type"
	putText    = "PUT"
	deleteText = "DELETE"
	headerA    = "x-a"
	hVary      = "Vary"
	hOrigin    = "Access-Control-Allow-Origin"
	hCreds     = "Access-Control-Allow-Credentials"
	hMethods   = "Access-Control-Allow-Methods"
	hHeaders   = "Access-Control-Allow-Headers"
	hExpose    = "Access-Control-Expose-Headers"
	hMaxAge    = "Access-Control-Max-Age"
	hReqM      = "Access-Control-Request-Method"
	hReqH      = "Access-Control-Request-Headers"
)

// corsHeaders are the response headers that CORS decides.
func corsHeaders() []string {
	return []string{
		hVary,
		hOrigin,
		hCreds,
		hMethods,
		hHeaders,
		hExpose,
		hMaxAge,
		"Access-Control-Allow-Private-Network",
	}
}

// relevantNormalized is the CORS part of a response header map: every header present with its values, but for Vary,
// whose lines are one comma separated list (RFC 9110 section 5.3) and are compared as one.
func relevantNormalized(h http.Header) map[string][]string {
	var out map[string][]string

	for _, name := range corsHeaders() {
		values := h.Values(name)
		if len(values) == 0 {
			continue
		}

		if name == hVary {
			values = []string{strings.Join(values, ", ")}
		}

		if out == nil {
			out = map[string][]string{}
		}

		out[name] = values
	}

	return out
}

// row is one request through the middleware, shared by the huma form and the net/http form.
type row struct {
	// plain and huma are what the handler does in each form (nil: it answers 200).
	plain func(w http.ResponseWriter)
	huma  func(c huma.Context)
	// more are further Origin header lines of the request, moreReq further Access-Control-Request-Headers lines.
	more    []string
	moreReq []string
	// before are the response headers that a middleware further out set before this one ran.
	before http.Header
	// hiddenWant is what a huma context that hides its header map must answer (nil: the same as want); such a row is
	// for the huma form only.
	hiddenWant map[string][]string
	vary       []string
	req        map[string]string
	want       map[string][]string
	name       string
	body       string
	method     string
	opts       []cors.Option
	status     int
	reached    bool
	hidden     bool
}

func newRequest(method string, headers map[string]string) *http.Request {
	r := httptest.NewRequestWithContext(context.Background(), method, "/x", http.NoBody)
	for k, v := range headers {
		r.Header.Set(k, v)
	}

	return r
}

// request is the request of the row.
func (r row) request() *http.Request {
	req := newRequest(r.method, r.req)
	for _, o := range r.more {
		req.Header.Add(hOriginIn, o)
	}

	for _, o := range r.moreReq {
		req.Header.Add(hReqH, o)
	}

	return req
}

// names makes n distinct header names, for the preflight that asks for too many.
func names(n int) string {
	list := make([]string, n)
	for i := range list {
		list[i] = "x-h" + strconv.Itoa(i)
	}

	return strings.Join(list, ",")
}

// shared rows -----------------------------------------------------------------------------------------------------

func preflight(extra map[string]string) map[string]string {
	req := map[string]string{hOriginIn: app, hReqM: postText}
	maps.Copy(req, extra)

	return req
}

func pfVary() []string { return []string{"Origin, " + hReqM + ", " + hReqH} }

func opts(o ...cors.Option) []cors.Option { return append([]cors.Option{cors.WithOrigins(app)}, o...) }

func allowedWant() map[string][]string {
	return map[string][]string{hVary: {hOriginIn}, hOrigin: {app}}
}

func deniedWant() map[string][]string { return map[string][]string{hVary: pfVary()} }

func preflightOK(extra map[string][]string) map[string][]string {
	want := map[string][]string{hVary: pfVary(), hOrigin: {app}, hMethods: {listGHP}, hMaxAge: {"600"}}
	maps.Copy(want, extra)

	return want
}

const (
	get     = http.MethodGet
	post    = http.MethodPost
	options = http.MethodOptions
)

func rows1() []row {
	return []row{
		{
			name:    "default grants nothing",
			method:  get,
			req:     map[string]string{hOriginIn: app},
			status:  200,
			reached: true,
		},
		{name: "default passes a preflight on", method: options, req: preflight(nil), status: 200, reached: true},
		{
			name:    "no origin",
			opts:    opts(),
			method:  get,
			status:  200,
			want:    map[string][]string{hVary: {hOriginIn}},
			reached: true,
		},
		{
			name:    "allowed origin",
			opts:    opts(),
			method:  get,
			req:     map[string]string{hOriginIn: app},
			status:  200,
			want:    allowedWant(),
			reached: true,
		},
		{
			name:    "origin not allowed",
			opts:    opts(),
			method:  get,
			req:     map[string]string{hOriginIn: evil},
			status:  200,
			want:    map[string][]string{hVary: {hOriginIn}},
			reached: true,
		},
		{
			name:    "suffix of an allowed host",
			opts:    opts(),
			method:  get,
			req:     map[string]string{hOriginIn: "https://evil-app.example.com"},
			status:  200,
			want:    map[string][]string{hVary: {hOriginIn}},
			reached: true,
		},
		{
			name:    "allowed host as a prefix",
			opts:    opts(),
			method:  get,
			req:     map[string]string{hOriginIn: app + ".evil.net"},
			status:  200,
			want:    map[string][]string{hVary: {hOriginIn}},
			reached: true,
		},
		{
			name:    "null not listed",
			opts:    opts(),
			method:  get,
			req:     map[string]string{hOriginIn: nullText},
			status:  200,
			want:    map[string][]string{hVary: {hOriginIn}},
			reached: true,
		},
	}
}

func rows2() []row {
	return []row{
		{
			name:    "null listed",
			opts:    opts(cors.WithOrigins(nullText)),
			method:  get,
			req:     map[string]string{hOriginIn: nullText},
			status:  200,
			want:    map[string][]string{hVary: {hOriginIn}, hOrigin: {nullText}},
			reached: true,
		},
		{
			name:    "configured in other case and with the default port",
			opts:    []cors.Option{cors.WithOrigins("HTTPS://App.Example.COM:443")},
			method:  get,
			req:     map[string]string{hOriginIn: app},
			status:  200,
			want:    allowedWant(),
			reached: true,
		},
		{
			name:    "request with the default port",
			opts:    opts(),
			method:  get,
			req:     map[string]string{hOriginIn: app + ":443"},
			status:  200,
			want:    map[string][]string{hVary: {hOriginIn}},
			reached: true,
		},
		{
			name:    "request in other case",
			opts:    opts(),
			method:  get,
			req:     map[string]string{hOriginIn: "https://APP.example.com"},
			status:  200,
			want:    map[string][]string{hVary: {hOriginIn}},
			reached: true,
		},
		{
			name:   "other port",
			opts:   []cors.Option{cors.WithOrigins(local)},
			method: get,
			req: map[string]string{
				hOriginIn: "http://localhost:3001",
			},
			status:  200,
			want:    map[string][]string{hVary: {hOriginIn}},
			reached: true,
		},
		{
			name: "ipv6 origin", opts: []cors.Option{cors.WithOrigins("http://[::1]:8080")}, method: get,
			req: map[string]string{hOriginIn: "http://[::1]:8080"}, status: 200,
			want: map[string][]string{hVary: {hOriginIn}, hOrigin: {"http://[::1]:8080"}}, reached: true,
		},
		{
			name:    "credentials",
			opts:    opts(cors.WithCredentials()),
			method:  get,
			req:     map[string]string{hOriginIn: app},
			status:  200,
			want:    map[string][]string{hVary: {hOriginIn}, hOrigin: {app}, hCreds: {trueText}},
			reached: true,
		},
		{
			name:   "credentials, origin not allowed",
			opts:   opts(cors.WithCredentials()),
			method: get,
			req: map[string]string{
				hOriginIn: evil,
			},
			status:  200,
			want:    map[string][]string{hVary: {hOriginIn}},
			reached: true,
		},
	}
}

func rows3() []row {
	return []row{
		{
			name:    "wildcard",
			opts:    []cors.Option{cors.WithAnyOrigin()},
			method:  get,
			req:     map[string]string{hOriginIn: "https://any.example"},
			status:  200,
			want:    map[string][]string{hVary: {hOriginIn}, hOrigin: {"*"}},
			reached: true,
		},
		{
			name: "wildcard, no origin", opts: []cors.Option{cors.WithAnyOrigin()}, method: get, status: 200,
			want: map[string][]string{hVary: {hOriginIn}}, reached: true,
		},
		{
			name:   "expose headers",
			opts:   opts(cors.WithExposeHeaders("X-Request-Id", "ETag", "X-Request-Id")),
			method: get,
			req:    map[string]string{hOriginIn: app},
			status: 200,
			want: map[string][]string{
				hVary:   {hOriginIn},
				hOrigin: {app},
				hExpose: {"X-Request-Id, ETag"},
			},
			reached: true,
		},
		{
			name:   "preflight allowed",
			opts:   opts(),
			method: options,
			req:    preflight(nil),
			status: 204,
			want:   preflightOK(nil),
		},
		{
			name:   "preflight credentials",
			opts:   opts(cors.WithCredentials()),
			method: options,
			req:    preflight(nil),
			status: 204,
			want:   preflightOK(map[string][]string{hCreds: {trueText}}),
		},
		{
			name: "preflight origin not allowed", opts: opts(), method: options,
			req: preflight(map[string]string{hOriginIn: evil}), status: 403, want: deniedWant(),
		},
		{
			name:   "preflight method not allowed",
			opts:   opts(),
			method: options,
			req:    preflight(map[string]string{hReqM: putText}),
			status: 403,
			want:   deniedWant(),
		},
		{
			name: "preflight method in other case", opts: opts(cors.WithMethods(putText)), method: options,
			req: preflight(map[string]string{hReqM: "put"}), status: 403, want: deniedWant(),
		},
	}
}

func rows4() []row {
	return []row{
		{
			name:   "preflight methods listed",
			opts:   opts(cors.WithMethods(putText, deleteText, putText)),
			method: options,
			req:    preflight(map[string]string{hReqM: deleteText}),
			status: 204,
			want:   map[string][]string{hVary: pfVary(), hOrigin: {app}, hMethods: {"PUT, DELETE"}, hMaxAge: {"600"}},
		},
		{
			name:   "preflight header allowed in other case",
			opts:   opts(cors.WithHeaders("Content-Type", "X-Token")),
			method: options,
			req:    preflight(map[string]string{hReqH: "content-type, X-TOKEN"}),
			status: 204,
			want:   preflightOK(map[string][]string{hHeaders: {"content-type, x-token"}}),
		},
		{
			name: "preflight header not allowed", opts: opts(cors.WithHeaders("Content-Type")), method: options,
			req: preflight(map[string]string{hReqH: "content-type, authorization"}), status: 403, want: deniedWant(),
		},
		{
			name: "preflight header asked, none allowed", opts: opts(), method: options,
			req: preflight(map[string]string{hReqH: typeName}), status: 403, want: deniedWant(),
		},
		{
			name:   "preflight with no header asked",
			opts:   opts(cors.WithHeaders("Content-Type")),
			method: options,
			req:    preflight(nil),
			status: 204,
			want:   preflightOK(nil),
		},
		{
			name: "preflight empty names", opts: opts(cors.WithHeaders("X-A")), method: options,
			req: preflight(map[string]string{hReqH: " , x-a ,,"}), status: 204,
			want: preflightOK(map[string][]string{hHeaders: {headerA}}),
		},
		{
			name: "preflight any header", opts: opts(cors.WithAnyHeader()), method: options,
			req: preflight(map[string]string{hReqH: "content-type,x-whatever"}), status: 204,
			want: preflightOK(map[string][]string{hHeaders: {"content-type,x-whatever"}}),
		},
		{
			name:   "preflight any header, none asked",
			opts:   opts(cors.WithAnyHeader()),
			method: options,
			req:    preflight(nil),
			status: 204,
			want:   preflightOK(nil),
		},
	}
}

func rows5() []row {
	return []row{
		{
			name: "preflight any header, not a name", opts: opts(cors.WithAnyHeader()), method: options,
			req: preflight(map[string]string{hReqH: "x-a, b c"}), status: 403, want: deniedWant(),
		},
		{
			name: "preflight any header, injected text", opts: opts(cors.WithAnyHeader()), method: options,
			req: preflight(map[string]string{hReqH: "x-a\r\nSet-Cookie: x=1"}), status: 403, want: deniedWant(),
		},
		{
			name: "preflight at the name limit", opts: opts(cors.WithAnyHeader()), method: options,
			req: preflight(map[string]string{hReqH: names(cors.MaxRequestHeaders)}), status: 204,
			want: preflightOK(map[string][]string{hHeaders: {names(cors.MaxRequestHeaders)}}),
		},
		{
			name:   "preflight over the name limit",
			opts:   opts(cors.WithAnyHeader()),
			method: options,
			req: preflight(
				map[string]string{hReqH: names(cors.MaxRequestHeaders + 1)},
			),
			status: 403,
			want:   deniedWant(),
		},
		{
			name:   "preflight over the length limit",
			opts:   opts(cors.WithAnyHeader()),
			method: options,
			req: preflight(
				map[string]string{hReqH: strings.Repeat("a", cors.MaxRequestHeadersLen+1)},
			),
			status: 403,
			want:   deniedWant(),
		},
		{
			name:   "preflight max age",
			opts:   opts(cors.WithMaxAge(time.Hour)),
			method: options,
			req:    preflight(nil),
			status: 204,
			want: map[string][]string{
				hVary:    pfVary(),
				hOrigin:  {app},
				hMethods: {listGHP},
				hMaxAge:  {"3600"},
			},
		},
		{
			name:   "preflight no max age",
			opts:   opts(cors.WithMaxAge(0)),
			method: options,
			req:    preflight(nil),
			status: 204,
			want:   map[string][]string{hVary: pfVary(), hOrigin: {app}, hMethods: {listGHP}},
		},
		{
			name: "preflight wildcard", opts: []cors.Option{cors.WithAnyOrigin()}, method: options,
			req: preflight(map[string]string{hOriginIn: "https://any.example"}), status: 204,
			want: map[string][]string{hVary: pfVary(), hOrigin: {"*"}, hMethods: {listGHP}, hMaxAge: {"600"}},
		},
	}
}

func rows6() []row {
	return []row{
		{
			name:   "preflight private network not granted",
			opts:   opts(),
			method: options,
			req: preflight(
				map[string]string{"Access-Control-Request-Private-Network": "true"},
			),
			status: 204,
			want:   preflightOK(nil),
		},
		{
			name:    "options without request method",
			opts:    opts(),
			method:  options,
			req:     map[string]string{hOriginIn: app},
			status:  200,
			want:    allowedWant(),
			reached: true,
		},
		{
			name:    "request method on a post",
			opts:    opts(),
			method:  post,
			req:     preflight(nil),
			status:  200,
			want:    allowedWant(),
			reached: true,
		},
		{
			name:    "options without origin",
			opts:    opts(),
			method:  options,
			req:     map[string]string{hReqM: postText},
			status:  200,
			want:    map[string][]string{hVary: {hOriginIn}},
			reached: true,
		},
	}
}

func sharedRows() []row {
	return slices.Concat(baseRows(), attackRows())
}

func baseRows() []row {
	return slices.Concat(rows1(), rows2(), rows3(), rows4(), rows5(), rows6())
}
