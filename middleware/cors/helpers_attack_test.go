package cors_test

import (
	"net/http"
	"slices"
	"strings"

	"github.com/danielgtaylor/huma/v2"

	"github.com/blackbirdworks/huma-middleware/middleware/cors"
)

// hostileOrigins are origins that are not the allowed `https://app.example.com` and must get no grant.
func hostileOrigins() []string {
	return []string{
		"https://app.example.com.evil.net",
		"https://evilapp.example.com",
		"https://app.example.com:443",
		"https://app.example.com:8443",
		"http://app.example.com",
		"https://APP.EXAMPLE.COM",
		"https://app.example.com/",
		"https://app.example.com/path",
		"https://app.example.com?x",
		"https://app.example.com#x",
		"https://app.example.com@evil.net",
		"https://evil.net#https://app.example.com",
		"https://app.example.com%60.evil.net",
		"https://xn--pple-43d.example.com",
		"https://аpp.example.com",
		"https://app.example.com.",
		"https://app.example.com\x00",
		"https://app.example.com\t",
		" https://app.example.com",
		"https://app.example.com ",
		"null",
		"NULL",
		"https://app.example.com, https://evil.net",
		"https://app.example.com,https://evil.net",
		"https://" + strings.Repeat("a", 64*1024) + ".example.com",
		strings.Repeat("https://app.example.com", 3000),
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
			name:   "hostile origin " + o[:min(len(o), 40)],
			opts:   opts(),
			method: get,
			req: map[string]string{
				hOriginIn: o,
			},
			status:  200,
			reached: true,
			want:    map[string][]string{hVary: {hOriginIn}},
		})
	}

	return slices.Concat(rows, multiOriginRows(), handlerHeaderRows(), preflightRows())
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
