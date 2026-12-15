package cors_test

import (
	"maps"
	"net/http"
	"slices"
	"strings"

	"github.com/danielgtaylor/huma/v2"

	"github.com/blackbirdworks/huma-middleware/middleware/cors"
)

// hostile is an origin with the short name of its row.
type hostile struct{ name, origin string }

// hostileOrigins are origins that are not the allowed `https://app.example.com` and must get no grant.
func hostileOrigins() []hostile {
	return []hostile{
		{name: "evil suffix", origin: "https://app.example.com.evil.net"},
		{name: "evil prefix", origin: "https://evilapp.example.com"},
		{name: "port 443", origin: "https://app.example.com:443"},
		{name: "port 8443", origin: "https://app.example.com:8443"},
		{name: "other scheme", origin: "http://app.example.com"},
		{name: "upper case", origin: "https://APP.EXAMPLE.COM"},
		{name: "trailing slash", origin: "https://app.example.com/"},
		{name: "path", origin: "https://app.example.com/path"},
		{name: "query", origin: "https://app.example.com?x"},
		{name: "fragment", origin: "https://app.example.com#x"},
		{name: "userinfo", origin: "https://app.example.com@evil.net"},
		{name: "fragment trick", origin: "https://evil.net#https://app.example.com"},
		{name: "escape", origin: "https://app.example.com%60.evil.net"},
		{name: "punycode", origin: "https://xn--pple-43d.example.com"},
		{name: "cyrillic a", origin: "https://аpp.example.com"},
		{name: "trailing dot", origin: "https://app.example.com."},
		{name: "nul suffix", origin: "https://app.example.com\x00"},
		{name: "tab suffix", origin: "https://app.example.com\t"},
		{name: "leading space", origin: " https://app.example.com"},
		{name: "trailing space", origin: "https://app.example.com "},
		{name: "null", origin: "null"},
		{name: "upper null", origin: "NULL"},
		{name: "comma list with space", origin: "https://app.example.com, https://evil.net"},
		{name: "comma list", origin: "https://app.example.com,https://evil.net"},
		{name: "64 kib host", origin: "https://" + strings.Repeat("a", 64*1024) + ".example.com"},
		{name: "repeated origin", origin: strings.Repeat("https://app.example.com", 3000)},
	}
}

// answer is a handler that answers 200 after the given writes, in both forms.
func answer(
	plain func(w http.ResponseWriter),
	viaHuma func(c huma.Context),
) (func(http.ResponseWriter), func(huma.Context)) {
	return func(w http.ResponseWriter) { plain(w); w.WriteHeader(http.StatusOK) },
		func(c huma.Context) { viaHuma(c); c.SetStatus(http.StatusOK) }
}

func attackRows() []row {
	rows := make([]row, 0, 64)

	for _, o := range hostileOrigins() {
		rows = append(rows, row{
			name:   "hostile " + o.name,
			opts:   opts(),
			method: get,
			req: map[string]string{
				hOriginIn: o.origin,
			},
			status:  200,
			reached: true,
			want:    map[string][]string{hVary: {hOriginIn}},
		})
	}

	return slices.Concat(
		rows,
		multiOriginRows(),
		handlerHeaderRows(),
		preflightRows(),
		ownershipRows(),
		requestHeaderRows(),
	)
}

func multiOriginRows() []row {
	return []row{
		{
			name:   "two origins, allowed first",
			opts:   opts(),
			method: get,
			more:   []string{evil},
			req: map[string]string{
				hOriginIn: app,
			},
			status:  200,
			reached: true,
			want:    map[string][]string{hVary: {hOriginIn}},
		},
		{
			name:   "two origins, allowed second",
			opts:   opts(),
			method: get,
			more:   []string{app},
			req: map[string]string{
				hOriginIn: evil,
			},
			status:  200,
			reached: true,
			want:    map[string][]string{hVary: {hOriginIn}},
		},
		{
			name:   "two origins, empty first",
			opts:   opts(),
			method: get,
			more:   []string{app},
			req: map[string]string{
				hOriginIn: "",
			},
			status:  200,
			reached: true,
			want:    map[string][]string{hVary: {hOriginIn}},
		},
		{
			name:   "two origins, same twice",
			opts:   opts(),
			method: get,
			more:   []string{app},
			req: map[string]string{
				hOriginIn: app,
			},
			status:  200,
			reached: true,
			want:    map[string][]string{hVary: {hOriginIn}},
		},
		{
			name: "two origins, preflight", opts: opts(), method: options, more: []string{evil},
			req: preflight(nil), status: 403, want: deniedWant(),
		},
		{
			name:   "two origins, any origin",
			opts:   []cors.Option{cors.WithAnyOrigin()},
			method: get,
			more:   []string{evil},
			req: map[string]string{
				hOriginIn: app,
			},
			status:  200,
			reached: true,
			want:    map[string][]string{hVary: {hOriginIn}},
		},
	}
}

// handlerHeaderRows are handlers that write the headers the middleware owns.
func handlerHeaderRows() []row {
	varyOnly := map[string][]string{hVary: {hOriginIn}}
	sets := func(name, value string) (func(http.ResponseWriter), func(huma.Context)) {
		return answer(func(w http.ResponseWriter) { w.Header().Set(name, value) },
			func(c huma.Context) { c.SetHeader(name, value) })
	}
	both := func() (func(http.ResponseWriter), func(huma.Context)) {
		return answer(func(w http.ResponseWriter) {
			w.Header().Add(hOrigin, "*")
			w.Header().Set(hCreds, trueText)
			w.Header().Set(hExpose, "X-Secret")
			w.Header().Set(hMethods, deleteText)
		}, func(c huma.Context) {
			c.AppendHeader(hOrigin, "*")
			c.SetHeader(hCreds, trueText)
			c.SetHeader(hExpose, "X-Secret")
			c.SetHeader(hMethods, deleteText)
		})
	}

	varyPlain, varyHuma := sets(hVary, "Accept-Encoding")
	starPlain, starHuma := sets(hVary, "*")
	bothPlain, bothHuma := both()
	lowerPlain, lowerHuma := answer(func(w http.ResponseWriter) {
		w.Header()["access-control-allow-origin"] = []string{"*"}
		w.Header()["access-control-allow-credentials"] = []string{trueText}
	}, func(c huma.Context) {
		c.SetHeader("access-control-allow-origin", "*")
		c.SetHeader("access-control-allow-credentials", trueText)
	})
	delPlain, delHuma := answer(func(w http.ResponseWriter) { w.Header().Del(hVary) }, func(huma.Context) {})

	granted := map[string][]string{hVary: {hOriginIn}, hOrigin: {app}}
	row1 := func(name, origin string, p func(http.ResponseWriter), h func(huma.Context), want map[string][]string) row {
		return row{
			name: name, opts: opts(), method: get, req: map[string]string{hOriginIn: origin}, status: 200,
			reached: true, want: want, plain: p, huma: h,
		}
	}

	return []row{
		row1("handler replaces vary", app, varyPlain, varyHuma,
			map[string][]string{hVary: {"Accept-Encoding, Origin"}, hOrigin: {app}}),
		row1("handler sets vary star", app, starPlain, starHuma, map[string][]string{hVary: {"*"}, hOrigin: {app}}),
		row1("handler deletes vary", app, delPlain, delHuma, granted),
		row1("handler sets star and credentials", app, bothPlain, bothHuma, granted),
		row1("handler sets star and credentials, not allowed", evil, bothPlain, bothHuma, varyOnly),
		row1("handler lower case names", app, lowerPlain, lowerHuma, granted),
		row1("handler lower case names, not allowed", evil, lowerPlain, lowerHuma, varyOnly),
		{
			name: "handler sets star, no origin", opts: opts(), method: get, status: 200, reached: true, want: varyOnly,
			plain: bothPlain, huma: bothHuma,
		},
		{
			name:    "handler never writes",
			opts:    opts(),
			method:  get,
			req:     map[string]string{hOriginIn: app},
			status:  200,
			reached: true,
			want:    granted,
			plain:   func(http.ResponseWriter) {},
			huma:    func(huma.Context) {},
		},
		{
			name:    "handler writes a body only",
			opts:    opts(),
			method:  get,
			req:     map[string]string{hOriginIn: app},
			status:  200,
			reached: true,
			want:    granted,
			body:    "x",
			plain:   func(w http.ResponseWriter) { _, _ = w.Write([]byte("x")) },
			huma:    func(c huma.Context) { _, _ = c.BodyWriter().Write([]byte("x")) },
		},
		{
			name: "handler sets credentials, none configured", opts: opts(), method: get,
			req: map[string]string{hOriginIn: app}, status: 200, reached: true, want: granted,
			plain: func(w http.ResponseWriter) { w.Header().Set(hCreds, trueText); w.WriteHeader(http.StatusOK) },
			huma:  func(c huma.Context) { c.SetHeader(hCreds, trueText); c.SetStatus(http.StatusOK) },
		},
	}
}

// preflightRows are preflight requests at the limits and with hostile text.
func preflightRows() []row {
	anyHeader := opts(cors.WithAnyHeader())
	refused := func(name string, o []cors.Option, extra map[string]string) row {
		return row{name: name, opts: o, method: options, req: preflight(extra), status: 403, want: deniedWant()}
	}
	long := strings.Repeat("a", cors.MaxRequestHeadersLen)

	return []row{
		{
			name: "preflight at the byte limit", opts: anyHeader, method: options,
			req: preflight(map[string]string{hReqH: long}), status: 204,
			want: preflightOK(map[string][]string{hHeaders: {long}}),
		},
		refused("preflight over the byte limit", anyHeader, map[string]string{hReqH: long + "a"}),
		refused("preflight tab in a name", anyHeader, map[string]string{hReqH: "x-a\tb"}),
		refused("preflight nul in a name", anyHeader, map[string]string{hReqH: "x-a\x00"}),
		refused("preflight high byte in a name", anyHeader, map[string]string{hReqH: "x-a\x80"}),
		refused("preflight space inside a name", anyHeader, map[string]string{hReqH: "x-a b"}),
		refused("preflight lower case method", opts(cors.WithMethods("GET")), map[string]string{hReqM: "get"}),
		refused("preflight method not a token", opts(), map[string]string{hReqM: "PO ST"}),
		refused("preflight very long method", opts(), map[string]string{hReqM: strings.Repeat("P", 64*1024)}),
		{
			name: "preflight duplicate names in other case", opts: opts(cors.WithHeaders("X-A")), method: options,
			req: preflight(map[string]string{hReqH: "X-A, x-a,X-a"}), status: 204,
			want: preflightOK(map[string][]string{hHeaders: {headerA}}),
		},
	}
}

// outer is what a middleware further out may have set on the response before the CORS middleware ran.
func outer() http.Header {
	return http.Header{
		hOrigin:                       {"*"},
		hCreds:                        {trueText},
		hMethods:                      {"GET, DELETE"},
		hHeaders:                      {"*"},
		hExpose:                       {"Set-Cookie"},
		hMaxAge:                       {"999999"},
		"access-control-allow-origin": {evil},
	}
}

// ownershipRows are preflights over headers that a middleware further out set: the answer is the policy's alone.
func ownershipRows() []row {
	empty := func(names ...string) map[string][]string {
		want := map[string][]string{}
		for _, n := range names {
			want[n] = []string{""}
		}

		return want
	}

	return []row{
		{
			name: "preflight over outer headers", opts: opts(), method: options, req: preflight(nil),
			before: outer(), status: 204, want: preflightOK(nil),
		},
		{
			name: "refused preflight over outer headers", opts: opts(), method: options,
			req: preflight(map[string]string{hOriginIn: evil}), before: outer(), status: 403, want: deniedWant(),
		},
		{
			name: "preflight over outer headers, credentials", opts: opts(cors.WithCredentials()), method: options,
			req: preflight(nil), before: outer(), status: 204,
			want: preflightOK(map[string][]string{hCreds: {trueText}}),
		},
		{
			name: "preflight over outer headers, hidden map", opts: opts(), method: options, req: preflight(nil),
			before: outer(), status: 204, hidden: true,
			hiddenWant: preflightOK(map[string][]string{hCreds: {""}, hExpose: {""}, hHeaders: {""}}),
		},
		{
			name: "refused preflight over outer headers, hidden map", opts: opts(), method: options,
			req: preflight(map[string]string{hOriginIn: evil}), before: outer(), status: 403, hidden: true,
			hiddenWant: slicesMerge(deniedWant(), empty(hOrigin, hCreds, hMethods, hHeaders, hExpose, hMaxAge)),
		},
	}
}

func slicesMerge(a, b map[string][]string) map[string][]string {
	out := map[string][]string{}
	maps.Copy(out, a)
	maps.Copy(out, b)

	return out
}

// requestHeaderRows are preflights with the Access-Control-Request-Headers sent as several lines: refused, in every
// form of the policy, because which line a proxy or a cache looked at is not known.
func requestHeaderRows() []row {
	return []row{
		{
			name: "request headers on two lines, any header", opts: opts(cors.WithAnyHeader()), method: options,
			req: preflight(map[string]string{hReqH: "x-a"}), moreReq: []string{"x-b"}, status: 403, want: deniedWant(),
		},
		{
			name: "request headers on two lines, a list", opts: opts(cors.WithHeaders(typeName, headerA)),
			method: options, req: preflight(map[string]string{hReqH: typeName}), moreReq: []string{headerA},
			status: 403, want: deniedWant(),
		},
		{
			name: "request headers on two lines, second empty", opts: opts(cors.WithAnyHeader()), method: options,
			req: preflight(map[string]string{hReqH: "x-a"}), moreReq: []string{""}, status: 403, want: deniedWant(),
		},
		{
			name: "request headers on one line, any header", opts: opts(cors.WithAnyHeader()), method: options,
			req: preflight(map[string]string{hReqH: twoNames}), status: 204,
			want: preflightOK(map[string][]string{hHeaders: {twoNames}}),
		},
		{
			name: "request headers on one line, a list", opts: opts(cors.WithHeaders(typeName, headerA)),
			method: options, req: preflight(map[string]string{hReqH: "content-type, X-A"}), status: 204,
			want: preflightOK(map[string][]string{hHeaders: {typeName + ", " + headerA}}),
		},
	}
}
