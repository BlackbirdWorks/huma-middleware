package recovery_test

import (
	"bufio"
	"cmp"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/andybalholm/brotli"
	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humachi"
	"github.com/danielgtaylor/huma/v2/adapters/humago"
	"github.com/danielgtaylor/huma/v2/humatest"
	"github.com/go-chi/chi/v5"
	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/blackbirdworks/huma-middleware/middleware/compression"
	"github.com/blackbirdworks/huma-middleware/middleware/recovery"
	"github.com/blackbirdworks/huma-middleware/testhelpers/httpserver"
)

const (
	formNetHTTP = "net/http"
	formGo      = "humago"
	formChi     = "humachi"
	formTest    = "humatest"
	dateLine    = "Date: <date>"
	noStore     = "Cache-Control: no-store"
	requestID   = "X-Request-Id: r-1"
	reqIDKey    = "X-Request-ID"
	varyOrigin  = "Vary: Origin"
	outside     = "outside"
	inside      = "inside"
	identity    = "identity"
)

// handlerHeaders is what a handler sets before it panics: representation and caching headers of the answer it meant
// to send, and headers with side effects on the client.
func handlerHeaders() [][2]string {
	return [][2]string{
		{"Content-Length", "10"},
		{"Content-Type", "application/json"},
		{"Content-Encoding", "gzip"},
		{"Content-Range", "bytes 0-9/100"},
		{"Accept-Ranges", "bytes"},
		{"ETag", `"v1"`},
		{"Last-Modified", "Sun, 06 Nov 1994 08:49:37 GMT"},
		{"Cache-Control", "public, max-age=31536000"},
		{"Expires", "Wed, 21 Oct 2099 07:28:00 GMT"},
		{"Age", "30"},
		{"Content-Disposition", "attachment; filename=x"},
		{"Content-Language", "fr"},
		{"Content-Location", "/x"},
		{"Location", "/elsewhere"},
		{"Set-Cookie", "session=1"},
		{"Trailer", "X-Sum"},
		{http.TrailerPrefix + "Late", "1"},
		{"Link", "</a>; rel=preload"},
		{"Vary", "Cookie"},
		{"X-Handler", "1"},
	}
}

// chainSpec describes a server of a header test: the form, what the handler sets, and the compression around.
type chainSpec struct {
	form     string
	compress string // "", outside or inside of recovery
	enc      compression.Encoding
	set      [][2]string
	many     bool // the outer middleware sets more headers than are kept without a copy; the handler changes one
	nilWrap  bool // a wrapping context whose Unwrap returns nil
	opaque   bool // the context given to recovery hides the response writer
	custom   bool // WithHandler / WithRequestHandler writes the answer
}

func (c chainSpec) options() []recovery.Option {
	logger, _ := newLogger()
	if !c.custom {
		return []recovery.Option{recovery.WithLogger(logger)}
	}

	return append([]recovery.Option{recovery.WithLogger(logger)},
		recovery.WithHandler(func(ctx huma.Context, _ any) {
			ctx.SetHeader("X-Custom", "1")
			ctx.SetStatus(http.StatusTeapot)
			_, _ = ctx.BodyWriter().Write([]byte(teapotBody))
		}),
		recovery.WithRequestHandler(func(w http.ResponseWriter, _ *http.Request, _ any) {
			w.Header().Set("X-Custom", "1")
			w.WriteHeader(http.StatusTeapot)
			_, _ = w.Write([]byte(teapotBody))
		}),
	)
}

// opaqueContext is a context that hides the response writer: the one thing the middleware cannot see through.
type opaqueContext struct{ baseCtx }

// baseCtx lets opaqueContext embed the context without the field shadowing its Context method.
type baseCtx = huma.Context

func (o opaqueContext) BodyWriter() io.Writer { return struct{ io.Writer }{o.baseCtx.BodyWriter()} }

// nilUnwrapContext wraps a context and says it wraps none.
type nilUnwrapContext struct{ baseCtx }

func (nilUnwrapContext) Unwrap() huma.Context { return nil }

// outerMany is how many headers the outer middleware sets in the rows that set many.
const outerMany = 10

func outerName(i int) string { return "X-Outer-" + strconv.Itoa(i) }

func (c chainSpec) handler(t *testing.T) http.Handler {
	t.Helper()

	if c.form == formNetHTTP {
		return c.netHTTPHandler()
	}

	return c.humaHandler(t)
}

func (c chainSpec) netHTTPHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/boom", func(w http.ResponseWriter, _ *http.Request) {
		for _, h := range c.set {
			w.Header().Set(h[0], h[1])
		}
		panic(valBoom)
	})
	mux.HandleFunc("/ok", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok") })

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(reqIDKey, "r-1")
		w.Header().Add("Vary", "Origin")
		if c.many {
			for i := range outerMany {
				w.Header().Set(outerName(i), "outer")
			}
		}
		recovery.Handler(c.options()...)(mux).ServeHTTP(w, r)
	})
}

func (c chainSpec) humaHandler(t *testing.T) http.Handler {
	t.Helper()

	var mux http.Handler
	var api huma.API
	switch c.form {
	case formChi:
		r := chi.NewRouter()
		mux, api = r, humachi.New(r, huma.DefaultConfig("t", "1"))
	case formTest:
		mux, api = humatest.New(t)
	default:
		m := http.NewServeMux()
		mux, api = m, humago.New(m, huma.DefaultConfig("t", "1"))
	}
	outer := func(ctx huma.Context, next func(huma.Context)) {
		ctx.SetHeader(reqIDKey, "r-1")
		ctx.AppendHeader("Vary", "Origin")
		if c.many {
			for i := range outerMany {
				ctx.SetHeader(outerName(i), "outer")
			}
		}
		next(ctx)
	}
	var mws []func(huma.Context, func(huma.Context))
	if c.nilWrap {
		mws = append(mws, func(ctx huma.Context, next func(huma.Context)) { next(nilUnwrapContext{ctx}) })
	}
	if c.opaque {
		mws = append(mws, func(ctx huma.Context, next func(huma.Context)) { next(opaqueContext{ctx}) })
	}
	var comp func(huma.Context, func(huma.Context))
	if c.compress != "" {
		var err error
		comp, err = compression.New(compression.WithDefault(compression.Config{
			MinSize: 1, Preference: []compression.Encoding{c.enc},
		}))
		require.NoError(t, err)
	}
	if c.compress == outside {
		mws = append(mws, comp)
	}
	mws = append(mws, outer, recovery.New(api, c.options()...))
	if c.compress == inside {
		mws = append(mws, comp)
	}
	for _, m := range mws {
		api.UseMiddleware(m)
	}
	huma.Register(api, huma.Operation{OperationID: "boom", Method: http.MethodGet, Path: "/boom"},
		func(context.Context, *empty) (*huma.StreamResponse, error) {
			return &huma.StreamResponse{Body: func(ctx huma.Context) {
				for _, h := range c.set {
					ctx.SetHeader(h[0], h[1])
				}
				panic(valBoom)
			}}, nil
		})
	huma.Register(api, huma.Operation{OperationID: "ok", Method: http.MethodGet, Path: "/ok"},
		func(context.Context, *empty) (*huma.StreamResponse, error) {
			return &huma.StreamResponse{Body: func(ctx huma.Context) {
				ctx.SetHeader("Content-Type", "text/plain")
				_, _ = io.WriteString(ctx.BodyWriter(), "ok")
			}}, nil
		})

	return mux
}

// got is a response as a raw client read it: the lines of the header as the server wrote them (the date masked).
type got struct {
	status  string
	body    string
	headers []string
	reused  bool
}

// maskDate replaces the value of a Date line, which is the one header that differs by the second.
func maskDate(line string) string {
	if strings.HasPrefix(line, "Date: ") {
		return dateLine
	}

	return line
}

// readRaw reads one response from a connection byte for byte: no header is normalised, and the body is framed by the
// Content-Length the server wrote (none for a HEAD answer, whose length is what a GET would send).
func readRaw(t *testing.T, br *bufio.Reader, head bool) got {
	t.Helper()

	status, err := br.ReadString('\n')
	require.NoError(t, err)
	g := got{status: strings.TrimSpace(status)}
	length := -1
	for {
		line, lerr := br.ReadString('\n')
		require.NoError(t, lerr)
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			break
		}
		if v, ok := strings.CutPrefix(line, "Content-Length: "); ok {
			length, err = strconv.Atoi(v)
			require.NoError(t, err)
		}
		g.headers = append(g.headers, maskDate(line))
	}
	slices.Sort(g.headers)
	if !head {
		require.GreaterOrEqual(t, length, 0, "the body must be framed by a Content-Length: %v", g.headers)
		body := make([]byte, length)
		_, err = io.ReadFull(br, body)
		require.NoError(t, err)
		g.body = string(body)
	}

	return g
}

// overHTTP1 sends the request and a second one on the same connection, and returns both answers.
func overHTTP1(t *testing.T, method, accept string, h http.Handler) (got, got) {
	t.Helper()

	srv := httpserver.Start(t, h)
	req := "%s %s HTTP/1.1\r\nHost: t\r\nAccept-Encoding: " + accept + "\r\n\r\n"
	br := httpserver.Raw(t, srv, fmt.Sprintf(req, method, "/boom")+fmt.Sprintf(req, http.MethodGet, "/ok"))
	first := readRaw(t, br, method == http.MethodHead)
	second := readRaw(t, br, false)

	return first, second
}

// overHTTP2 does the same with a client that speaks HTTP/2; the headers are those the client decoded (a map).
func overHTTP2(t *testing.T, method, accept string, h http.Handler) (got, got) {
	t.Helper()

	srv := httpserver.StartWith(t, h, httpserver.Options{HTTP2: true})
	do := func(path, m string) got {
		g := got{}
		trace := &httptrace.ClientTrace{GotConn: func(i httptrace.GotConnInfo) { g.reused = i.Reused }}
		ctx := httptrace.WithClientTrace(context.Background(), trace)
		req, err := http.NewRequestWithContext(ctx, m, srv.URL+path, http.NoBody)
		require.NoError(t, err)
		req.Header.Set("Accept-Encoding", accept)
		res, err := srv.Client().Do(req)
		require.NoError(t, err)
		body, err := io.ReadAll(res.Body)
		require.NoError(t, err)
		require.NoError(t, res.Body.Close())
		assert.Equal(t, "HTTP/2.0", res.Proto)
		g.status = "HTTP/2.0 " + strconv.Itoa(res.StatusCode) + " " + http.StatusText(res.StatusCode)
		g.body = string(body)
		for k, vs := range res.Header {
			for _, v := range vs {
				g.headers = append(g.headers, maskDate(k+": "+v))
			}
		}
		slices.Sort(g.headers)

		return g
	}

	return do("/boom", method), do("/ok", http.MethodGet)
}

// decoded returns the body of the answer, decoded by the Content-Encoding it declares.
func (g got) decoded(t *testing.T) string {
	t.Helper()

	var r io.Reader = strings.NewReader(g.body)
	for _, h := range g.headers {
		switch h {
		case "Content-Encoding: gzip":
			zr, err := gzip.NewReader(r)
			require.NoError(t, err)
			r = zr
		case "Content-Encoding: br":
			r = brotli.NewReader(r)
		case "Content-Encoding: zstd":
			zr, err := zstd.NewReader(r)
			require.NoError(t, err)
			defer zr.Close()
			r = zr
		}
	}
	out, err := io.ReadAll(r)
	require.NoError(t, err)

	return string(out)
}

func sorted(lines ...string) []string {
	slices.Sort(lines)

	return lines
}

// headerRow is one case of runRecoveredHeaders.
type headerRow struct {
	wantHeaders func(bodyLen int) []string
	name        string
	method      string
	accept      string
	spec        chainSpec
	wantStatus  int
	http2       bool
}

const (
	problemBody = `"detail":"Internal Server Error"`
	plainBody   = "Internal Server Error\n"
	linkHeader  = `Link: </schemas/ErrorModel.json>; rel="describedBy"`
	hostLen     = 126 // the length of the problem body for the host "t" of the raw client
)

func problemSet(extra ...string) func(int) []string {
	return func(n int) []string {
		return sorted(append([]string{
			noStore, "Content-Length: " + strconv.Itoa(n), "Content-Type: application/problem+json", dateLine,
			linkHeader, requestID, varyOrigin,
		}, extra...)...)
	}
}

func plainSet(extra ...string) func(int) []string {
	return func(int) []string {
		return sorted(append([]string{
			noStore, "Content-Length: 22", "Content-Type: text/plain; charset=utf-8", dateLine,
			requestID, varyOrigin, "X-Content-Type-Options: nosniff",
		}, extra...)...)
	}
}

func headerRows() []headerRow {
	rows := plainFormRows()
	rows = append(rows, customRows()...)
	rows = append(rows, manyRows()...)

	return append(rows, compressionRows()...)
}

// plainFormRows are the rows of every form and adapter with the handler headers: GET and HEAD, on HTTP/1.1 and HTTP/2.
func plainFormRows() []headerRow {
	var rows []headerRow
	for _, form := range []string{formNetHTTP, formGo, formChi, formTest} {
		want := problemSet()
		switch form {
		case formNetHTTP:
			want = plainSet()
		case formTest: // humatest's configuration has no schema link
			want = func(n int) []string {
				return slices.DeleteFunc(problemSet()(n), func(h string) bool { return h == linkHeader })
			}
		}
		for _, h2 := range []bool{false, true} {
			for _, method := range []string{http.MethodGet, http.MethodHead} {
				if method == http.MethodHead && (form == formChi || form == formTest || form != formNetHTTP && h2) {
					continue // chi routes the operation for GET only; the length of a huma body here depends on the port
				}
				rows = append(rows, headerRow{
					name: form + " " + method + " h2=" + strconv.FormatBool(h2), method: method, accept: identity,
					spec: chainSpec{form: form, set: handlerHeaders()}, wantHeaders: want, http2: h2,
				})
			}
		}
	}

	return rows
}

// manyRows are the rows where the outer middleware set more headers than are kept without a copy, and the handler
// changed and added to them; and where a wrapping context ends the chain with a nil Unwrap.
func manyRows() []headerRow {
	set := append(handlerHeaders(), [2]string{outerName(0), "handler"})
	withOuter := func(int) []string {
		want := plainSet()(0)
		for i := range outerMany {
			want = append(want, outerName(i)+": outer")
		}

		return sorted(want...)
	}

	return []headerRow{
		{
			name: "net/http many outer headers", method: http.MethodGet, accept: identity,
			spec: chainSpec{form: formNetHTTP, set: set, many: true}, wantHeaders: withOuter,
		},
		{
			name: "huma many outer headers", method: http.MethodGet, accept: identity,
			spec: chainSpec{form: formGo, set: set, many: true}, wantHeaders: func(n int) []string {
				want := problemSet()(n)
				for i := range outerMany {
					want = append(want, outerName(i)+": outer")
				}

				return sorted(want...)
			},
		},
		{
			name: "huma context with a nil unwrap", method: http.MethodGet, accept: identity,
			spec: chainSpec{form: formGo, set: handlerHeaders(), nilWrap: true}, wantHeaders: problemSet(),
		},
	}
}

// customRows are the rows of the functions that write the answer, and of the context that hides the writer.
func customRows() []headerRow {
	custom := func(int) []string {
		return sorted(noStore, "Content-Length: 15", "Content-Type: text/plain; charset=utf-8", dateLine,
			requestID, varyOrigin, "X-Custom: 1")
	}

	return []headerRow{
		{
			name: "net/http custom handler", method: http.MethodGet, accept: identity,
			spec:       chainSpec{form: formNetHTTP, set: handlerHeaders(), custom: true},
			wantStatus: http.StatusTeapot, wantHeaders: custom,
		},
		{
			name: "huma custom handler", method: http.MethodGet, accept: identity,
			spec:       chainSpec{form: formGo, set: handlerHeaders(), custom: true},
			wantStatus: http.StatusTeapot, wantHeaders: custom,
		},
		{
			// The fallback: the context hides the response writer, so a header cannot be removed. The ones that matter
			// to a shared cache and to the decoding of the body are overwritten.
			name: "huma context that hides the writer", method: http.MethodGet, accept: identity,
			spec: chainSpec{
				form:   formGo,
				opaque: true,
				set: [][2]string{
					{"Cache-Control", "public, max-age=60"},
					{"Content-Encoding", "gzip"},
					{"X-Handler", "1"},
				},
			},
			wantHeaders: problemSet("Content-Encoding: identity", "X-Handler: 1"),
		},
	}
}

// compressionRows are the rows with a compressor outside and inside recovery, for each encoding.
func compressionRows() []headerRow {
	rows := make([]headerRow, 0, 24)
	for _, form := range []string{formGo, formChi} {
		for _, place := range []string{outside, inside} {
			for _, enc := range []compression.Encoding{compression.Gzip, compression.Brotli, compression.Zstd} {
				for _, h2 := range []bool{false, true} {
					rows = append(rows, headerRow{
						name:   form + " compression " + place + " " + string(enc) + " h2=" + strconv.FormatBool(h2),
						method: http.MethodGet, accept: string(enc), http2: h2,
						spec: chainSpec{form: form, set: handlerHeaders(), compress: place, enc: enc},
					})
				}
			}
		}
	}

	return rows
}

// runRecoveredHeaders pins what the 500 of a recovered panic carries: the headers that were on the response when the
// request entered the middleware (what the middleware outside set) and the ones of the answer itself, and none of
// what the handler set. The server keeps serving the connection.
func runRecoveredHeaders(t *testing.T) {
	t.Helper()

	for _, tt := range headerRows() {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			h := tt.spec.handler(t)
			var first, second got
			if tt.http2 {
				first, second = overHTTP2(t, tt.method, tt.accept, h)
			} else {
				first, second = overHTTP1(t, tt.method, tt.accept, h)
			}

			wantStatus := cmp.Or(tt.wantStatus, http.StatusInternalServerError)
			assert.Contains(t, first.status, strconv.Itoa(wantStatus))
			if tt.spec.compress != "" {
				assertCompressedAnswer(t, tt, first)
			} else {
				n := hostLen
				if first.body != "" {
					n = len(first.body)
				}
				assert.Equal(t, tt.wantHeaders(n), first.headers)
			}
			if tt.method != http.MethodHead {
				assert.NotEmpty(t, first.decoded(t))
			}
			assert.Contains(t, second.status, "200", "the connection serves the next request")
			assert.Equal(t, "ok", second.decoded(t))
			if tt.http2 {
				assert.True(t, second.reused, "the stream failed, the connection did not")
			}
		})
	}
}

// assertCompressedAnswer checks the 500 of a chain with a compressor: outside recovery the answer is compressed as the
// client asked, and decodes; inside, it goes round the compressor and is sent as it is. Either way no header of the
// handler is left, and the body is the one of the recovery.
func assertCompressedAnswer(t *testing.T, tt headerRow, g got) {
	t.Helper()

	for _, h := range g.headers {
		for _, set := range handlerHeaders() {
			if strings.EqualFold(set[0], "Vary") || strings.EqualFold(set[0], "Content-Encoding") ||
				strings.EqualFold(set[0], "Content-Type") || strings.EqualFold(set[0], "Content-Length") {
				continue
			}
			assert.False(t, strings.HasPrefix(h, set[0]+": ") && strings.HasSuffix(h, set[1]), "left: %s", h)
		}
	}
	assert.Contains(t, g.headers, noStore)
	assert.Contains(t, g.headers, "Content-Type: application/problem+json")
	assert.Contains(t, g.decoded(t), problemBody)
	wantEnc := "Content-Encoding: " + tt.accept
	if tt.spec.compress == outside {
		assert.Contains(t, g.headers, wantEnc, "compressed as the client asked")
	} else {
		assert.NotContains(t, g.headers, wantEnc)
		assert.NotContains(t, g.headers, "Content-Encoding: gzip", "the label of the handler is gone")
	}
}
