package recovery_test

import (
	"bufio"
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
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
	nosniffLine = "X-Content-Type-Options: nosniff"
	idKey       = "X-Id"
	ownKey      = "X-Own"

	headerVary         = "Vary"
	headerCacheControl = "Cache-Control"
	lengthLine         = "Content-Length: 22"
	plainType          = "Content-Type: text/plain; charset=utf-8"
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
		{headerCacheControl, "public, max-age=31536000"},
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
		{headerVary, "Cookie"},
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
	huma.Register(api, huma.Operation{OperationID: "boom", Method: http.MethodGet, Path: pathBoom},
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
			linkHeader, requestID, varyOrigin, nosniffLine,
		}, extra...)...)
	}
}

func plainSet(extra ...string) func(int) []string {
	return func(int) []string {
		return sorted(append([]string{
			noStore, lengthLine, plainType, dateLine,
			requestID, varyOrigin, nosniffLine,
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
		return sorted(noStore, "Content-Length: 15", plainType, dateLine,
			requestID, varyOrigin, nosniffLine, "X-Custom: 1")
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
					{headerCacheControl, "public, max-age=60"},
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

// headerChange is what a handler does to the response headers before it panics.
type headerChange struct {
	do   func(h http.Header)
	name string
}

func headerChanges() []headerChange {
	each := func(f func(h http.Header, k string)) func(http.Header) {
		return func(h http.Header) {
			for k := range h {
				f(h, k)
			}
		}
	}

	return []headerChange{
		{name: "none", do: func(http.Header) {}},
		{name: "add", do: each(func(h http.Header, k string) { h.Add(k, "extra") })},
		{name: "append in place", do: each(func(h http.Header, k string) { h[k] = append(h[k], "extra") })},
		{name: "set", do: each(func(h http.Header, k string) { h.Set(k, "set") })},
		{name: "index", do: each(func(h http.Header, k string) {
			for i := range h[k] {
				h[k][i] = "changed"
			}
		})},
		{name: "delete all", do: func(h http.Header) { clear(h) }},
	}
}

// entryHeaderSet is the header map of a response at entry with n headers of an outer middleware, and the keys that a
// map can hold that Set never makes: lower case, the trailer prefix, a nil and an empty slice, slices with spare room.
func entryHeaderSet(n int) http.Header {
	entry := http.Header{
		"x-lower":                {"l"},
		http.TrailerPrefix + "T": {"t"},
		"X-Nil":                  nil,
		"X-Empty":                {},
		headerVary:               append(make([]string, 0, 4), "Origin", "Accept"),
		reqIDKey:                 {"r-1"},
	}
	for i := range n {
		entry[outerName(i)] = append(make([]string, 0, 4), "outer", strconv.Itoa(i))
	}

	return entry
}

// runEntryHeadersExact checks that the headers given back are exactly the ones of entry, whatever the handler did to
// them: appended to a slice with spare capacity, set, deleted, changed in place, all removed; with few and many.
func runEntryHeadersExact(t *testing.T) {
	t.Helper()

	for _, n := range []int{0, 1, 2, 3, 8, 9, 64, 1000} {
		for _, change := range headerChanges() {
			t.Run(strconv.Itoa(n)+" "+change.name, func(t *testing.T) {
				t.Parallel()

				entry := entryHeaderSet(n)
				want := entry.Clone()
				want["X-Nil"], want["X-Empty"] = nil, []string{}
				want[headerCacheControl] = []string{"no-store"}
				want["X-Content-Type-Options"] = []string{"nosniff"}
				for k := range want { // what the function that writes the answer appends goes to a new array
					want[k] = append(want[k], "late")
				}
				w := httptest.NewRecorder()
				maps.Copy(w.Header(), entry)

				logger, _ := newLogger()
				h := recovery.Handler(recovery.WithLogger(logger),
					recovery.WithRequestHandler(func(w http.ResponseWriter, _ *http.Request, _ any) {
						for k, v := range w.Header() {
							w.Header()[k] = append(v, "late")
						}
					}),
				)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					change.do(w.Header())
					w.Header().Set("Set-Cookie", "session=1")
					panic(valBoom)
				}))
				h.ServeHTTP(w, httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/", http.NoBody))

				assert.Equal(t, want, w.Header())
			})
		}
	}
}

// singleRow is a row of [runEntryHeadersSingleValued].
type singleRow struct {
	change headerChange
	add    http.Header
	name   string
	n      int
	huma   bool
}

// singleRows are the rows of [runEntryHeadersSingleValued]: n headers with one value each, alone and with a header
// that has several values, a nil and an empty slice, both forms, every change of the handler.
func singleRows() []singleRow {
	odds := []struct {
		add  http.Header
		name string
	}{
		{name: "", add: nil},
		{name: "multi ", add: http.Header{"X-Multi": {"a", "b"}}},
		{name: "nil ", add: http.Header{"X-Nil": nil}},
		{name: "empty ", add: http.Header{"X-Empty": {}}},
	}
	sizes := []int{0, 1, 4, 5, 8, 9}
	changes := headerChanges()
	tests := make([]singleRow, 0, 2*len(sizes)*len(odds)*len(changes))
	for _, huma := range []bool{false, true} {
		form := "http "
		if huma {
			form = "huma "
		}
		for _, n := range sizes {
			for _, odd := range odds {
				for _, change := range changes {
					tests = append(tests, singleRow{
						name: form + strconv.Itoa(n) + " " + odd.name + change.name,
						n:    n, add: odd.add, change: change, huma: huma,
					})
				}
			}
		}
	}

	return tests
}

// serveSingle runs one request that changes the headers with tt.change, panics and has the answer written by a
// function that appends to every header: in the huma form or in the net/http form.
func serveSingle(tt singleRow, w *httptest.ResponseRecorder) {
	late := func(h http.Header) { // what the function that writes the answer appends goes to a new array
		for k, v := range h {
			h[k] = append(v, "late")
		}
	}
	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/", http.NoBody)
	logger, _ := newLogger()
	if tt.huma {
		mw := recovery.New(nil, recovery.WithLogger(logger),
			recovery.WithHandler(func(huma.Context, any) { late(w.Header()) }))
		mw(humatest.NewContext(&huma.Operation{}, req, w), func(huma.Context) {
			tt.change.do(w.Header())
			panic(valBoom)
		})

		return
	}
	reqHandler := func(w http.ResponseWriter, _ *http.Request, _ any) { late(w.Header()) }
	h := recovery.Handler(recovery.WithLogger(logger), recovery.WithRequestHandler(reqHandler))(
		http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			tt.change.do(w.Header())
			panic(valBoom)
		}))
	h.ServeHTTP(w, req)
}

// runEntryHeadersSingleValued checks the headers given back for the entries that fit the slots of the middleware: n
// headers with one value each (none; one; a few; exactly as many as are noted one by one, and one more, which are
// copied as a whole), alone and with a header that has several values, a nil and an empty slice (which are copied as a
// whole too), in both forms, whatever the handler did to them.
func runEntryHeadersSingleValued(t *testing.T) {
	t.Helper()

	for _, tt := range singleRows() {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			entry := http.Header{}
			for i := range tt.n {
				entry[outerName(i)] = []string{"outer-" + strconv.Itoa(i)}
			}
			// the rows share their header maps: the handler changes values in place, so each request gets its own copy
			maps.Copy(entry, tt.add.Clone())
			want := entry.Clone()
			maps.Copy(want, tt.add.Clone())
			want[headerCacheControl] = []string{"no-store"}
			want["X-Content-Type-Options"] = []string{"nosniff"}
			for k, v := range want {
				want[k] = append(v, "late")
			}
			w := httptest.NewRecorder()
			maps.Copy(w.Header(), entry)
			serveSingle(tt, w)

			assert.Equal(t, want, w.Header())
		})
	}
}

// selfContext is a context whose Unwrap returns itself: a loop in the chain.
type selfContext struct{ baseCtx }

func (s *selfContext) Unwrap() huma.Context { return s }

// layerContext wraps a context and says so.
type layerContext struct{ baseCtx }

func (l layerContext) Unwrap() huma.Context { return l.baseCtx }

// panickingWriterContext has a body writer of its own that is fine, and wraps a context whose body writer panics.
type panickingWriterContext struct{ baseCtx }

func (p panickingWriterContext) Unwrap() huma.Context { return brokenWriterContext(p) }

type brokenWriterContext struct{ baseCtx }

func (brokenWriterContext) BodyWriter() io.Writer { panic("no writer") }

// foreignWriter is a body writer that is not an [http.ResponseWriter].
type foreignWriterContext struct{ baseCtx }

func (f foreignWriterContext) BodyWriter() io.Writer {
	return struct{ io.Writer }{f.baseCtx.BodyWriter()}
}

// runOddContextChains checks the walk through the contexts a request is wrapped in: it ends for a loop and for a very
// long chain, and a context whose writer cannot be reached (it hides it, or it panics) takes the fallback and still
// gets its 500.
func runOddContextChains(t *testing.T) {
	t.Helper()

	deep := func(c huma.Context) huma.Context {
		for range 1000 {
			c = layerContext{c}
		}

		return c
	}
	foreign := func(c huma.Context) huma.Context { return foreignWriterContext{c} }
	panicking := func(c huma.Context) huma.Context { return panickingWriterContext{c} }
	tests := []struct {
		wrap       func(huma.Context) huma.Context
		name       string
		wantHeader []string
	}{
		{name: "loop", wrap: func(c huma.Context) huma.Context { return &selfContext{c} }},
		{name: "1000 layers", wrap: deep},
		{name: "not a response writer", wrap: foreign, wantHeader: []string{identity}},
		{name: "panicking writer", wrap: panicking, wantHeader: []string{identity}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			logger, _ := newLogger()
			rec := httptest.NewRecorder()
			rec.Header().Set(reqIDKey, "r-1")
			req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/", http.NoBody)
			ctx := tt.wrap(humatest.NewContext(&huma.Operation{}, req, rec))
			recovery.New(nil, recovery.WithLogger(logger))(ctx, func(c huma.Context) {
				c.SetHeader("X-Handler", "1")
				c.SetHeader("Content-Encoding", "gzip")
				panic(valBoom)
			})

			assert.Equal(t, http.StatusInternalServerError, rec.Code)
			assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
			assert.Equal(t, "nosniff", rec.Header().Get("X-Content-Type-Options"))
			assert.Equal(t, plainBody, rec.Body.String())
			if len(tt.wantHeader) == 0 {
				assert.Equal(t, "r-1", rec.Header().Get(reqIDKey))
				assert.Empty(t, rec.Header().Get("X-Handler"))
				assert.Empty(t, rec.Header().Get("Content-Encoding"))

				return
			}
			assert.Equal(t, tt.wantHeader, rec.Header().Values("Content-Encoding"))
		})
	}
}

// concurrentHandler is a server of the concurrent test: an outer middleware sets two headers of the request, and the
// handler of a request with boom set changes one of them and panics.
func concurrentHandler(t *testing.T, form string) http.Handler {
	t.Helper()

	logger, _ := newLogger()
	if form == formNetHTTP {
		inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("boom") != "" {
				w.Header().Set(idKey, "handler")
				panic(valBoom)
			}
			_, _ = io.WriteString(w, "ok")
		})

		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			id := r.URL.Query().Get("id")
			w.Header().Set(idKey, id)
			w.Header().Set(ownKey, id+"-own")
			recovery.Handler(recovery.WithLogger(logger))(inner).ServeHTTP(w, r)
		})
	}
	mux := http.NewServeMux()
	api := humago.New(mux, huma.DefaultConfig("t", "1"))
	api.UseMiddleware(func(ctx huma.Context, next func(huma.Context)) {
		id := ctx.Query("id")
		ctx.SetHeader(idKey, id)
		ctx.SetHeader(ownKey, id+"-own")
		next(ctx)
	}, recovery.New(api, recovery.WithLogger(logger)))
	huma.Register(api, huma.Operation{OperationID: "x", Method: http.MethodGet, Path: "/x"},
		func(_ context.Context, in *struct {
			Boom string `query:"boom"`
		},
		) (*huma.StreamResponse, error) {
			return &huma.StreamResponse{Body: func(ctx huma.Context) {
				if in.Boom != "" {
					ctx.SetHeader(idKey, "handler")
					panic(valBoom)
				}
				_, _ = io.WriteString(ctx.BodyWriter(), "ok")
			}}, nil
		})

	return mux
}

// concurrentRequest sends request i and reports whether the answer is the one of that request: its status, and the
// two outer headers of its own.
func concurrentRequest(srv *httptest.Server, i int) bool {
	id := "id-" + strconv.Itoa(i)
	url := srv.URL + "/x?id=" + id
	wantStatus := http.StatusOK
	if i%3 == 0 {
		url += "&boom=1"
		wantStatus = http.StatusInternalServerError
	}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, url, http.NoBody)
	if err != nil {
		return false
	}
	res, err := srv.Client().Do(req)
	if err != nil {
		return false
	}
	defer func() { _ = res.Body.Close() }()
	_, _ = io.Copy(io.Discard, res.Body)

	return res.StatusCode == wantStatus && res.Header.Get(idKey) == id && res.Header.Get(ownKey) == id+"-own"
}

// runHeadersOfConcurrentRequests checks that no request gets the headers of another: every answer, a panic or not, in
// both forms, carries the outer header values of its own request, and a header the handler changed is not given back.
func runHeadersOfConcurrentRequests(t *testing.T) {
	t.Helper()

	const requests = 5000
	for _, form := range []string{formNetHTTP, formGo} {
		t.Run(form, func(t *testing.T) {
			t.Parallel()

			srv := httpserver.Start(t, concurrentHandler(t, form))
			sem := make(chan struct{}, 64)
			var wg sync.WaitGroup
			var bad atomic.Int64
			for i := range requests {
				wg.Add(1)
				sem <- struct{}{}
				go func() {
					defer wg.Done()
					defer func() { <-sem }()
					if !concurrentRequest(srv, i) {
						bad.Add(1)
					}
				}()
			}
			wg.Wait()
			assert.Zero(t, bad.Load(), "answers that carry the headers of another request, or none")
		})
	}
}

// runRecoveredFraming checks the framing and caching headers of the answer in the cases an old client, and an outer
// middleware, can make: a Cache-Control of the outer middleware is replaced (an error is never cached), Vary and a
// Connection header from outside are kept, one that the handler set is dropped, and an HTTP/1.0 client, with and
// without keep-alive, gets a well framed answer.
func runRecoveredFraming(t *testing.T) {
	t.Helper()

	tests := []struct {
		name    string
		request string
		outer   [][2]string
		want    []string
	}{
		{
			name: "outer cache control replaced", request: "GET /boom HTTP/1.1\r\nHost: t\r\n\r\n",
			outer: [][2]string{{headerCacheControl, "public, max-age=60"}, {headerVary, "Origin"}},
			want:  []string{noStore, lengthLine, plainType, dateLine, varyOrigin, nosniffLine},
		},
		{
			name: "outer connection close kept", request: "GET /boom HTTP/1.1\r\nHost: t\r\n\r\n",
			outer: [][2]string{{"Connection", "close"}},
			want: []string{
				noStore, "Connection: close", lengthLine, plainType, dateLine, nosniffLine,
			},
		},
		{
			name: "handler connection close dropped", request: "GET /boom?conn=1 HTTP/1.1\r\nHost: t\r\n\r\n",
			want: []string{noStore, lengthLine, plainType, dateLine, nosniffLine},
		},
		{
			name: "http 1.0", request: "GET /boom HTTP/1.0\r\n\r\n",
			want: []string{noStore, lengthLine, plainType, dateLine, nosniffLine},
		},
		{
			name: "http 1.0 keep alive", request: "GET /boom HTTP/1.0\r\nConnection: keep-alive\r\n\r\n",
			want: []string{noStore, "Connection: keep-alive", lengthLine, plainType, dateLine, nosniffLine},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			logger, _ := newLogger()
			boom := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Length", "10")
				if r.URL.Query().Get("conn") != "" {
					w.Header().Set("Connection", "close")
				}
				panic(valBoom)
			})
			srv := httpserver.Start(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				for _, h := range tt.outer {
					w.Header().Add(h[0], h[1])
				}
				recovery.Handler(recovery.WithLogger(logger))(boom).ServeHTTP(w, r)
			}))
			g := readRaw(t, httpserver.Raw(t, srv, tt.request), false)

			assert.Contains(t, g.status, "500")
			assert.Equal(t, sorted(tt.want...), g.headers)
			assert.Equal(t, plainBody, g.body)
		})
	}
}

// decodeBody reads a body as its Content-Encoding says; the result is what the client shows.
func decodeBody(t *testing.T, encoding string, body []byte) string {
	t.Helper()

	var r io.Reader = bytes.NewReader(body)
	switch encoding {
	case "":
	case string(compression.Gzip):
		zr, err := gzip.NewReader(r)
		require.NoError(t, err)
		r = zr
	case string(compression.Brotli):
		r = brotli.NewReader(r)
	case string(compression.Zstd):
		zr, err := zstd.NewReader(r)
		require.NoError(t, err)
		defer zr.Close()
		r = zr
	default:
		require.Failf(t, "unknown encoding", "%q", encoding)
	}
	out, err := io.ReadAll(r)
	require.NoError(t, err)

	return string(out)
}

// runCompressedRecoveredAnswers checks the 500 under a compressor outside recovery: below the minimum size the body
// is plain, above it compressed, and in both the headers say what the bytes are (Content-Encoding only for a
// compressed body, Vary: Accept-Encoding always) for each encoding with a real decoder; the compressor is not hurt by
// the panics: a few thousand of them are followed by as many good requests that all decode.
func runCompressedRecoveredAnswers(t *testing.T) {
	t.Helper()

	const minSize = 1024
	bigBody := strings.Repeat("a", 4096)
	for _, enc := range []compression.Encoding{compression.Gzip, compression.Brotli, compression.Zstd} {
		tests := []struct {
			name     string
			path     string
			want     string
			wantComp bool
		}{
			{name: "below the minimum", path: "/boom", want: problemBody},
			{name: "above the minimum", path: "/boom?big=1", want: bigBody, wantComp: true},
		}
		for _, tt := range tests {
			t.Run(string(enc)+" "+tt.name, func(t *testing.T) {
				t.Parallel()

				srv := compressedServer(t, enc, minSize, bigBody)
				for range 2000 {
					status, header, body := fetchEncoded(t, srv, tt.path, enc)
					assert.Equal(t, http.StatusInternalServerError, status)
					assert.Contains(t, decodeBody(t, header.Get("Content-Encoding"), body), tt.want)
					assert.Equal(t, tt.wantComp, header.Get("Content-Encoding") == string(enc))
					assert.Contains(t, header.Values("Vary"), "Accept-Encoding")
					assert.Equal(t, "no-store", header.Get("Cache-Control"))
				}
				for range 2000 {
					status, header, body := fetchEncoded(t, srv, "/ok", enc)
					assert.Equal(t, http.StatusOK, status)
					assert.Equal(t, string(enc), header.Get("Content-Encoding"))
					assert.Equal(t, bigBody, decodeBody(t, header.Get("Content-Encoding"), body))
				}
			})
		}
	}
}

func compressedServer(t *testing.T, enc compression.Encoding, minSize int, bigBody string) *httptest.Server {
	t.Helper()

	logger, _ := newLogger()
	comp, err := compression.New(compression.WithDefault(compression.Config{
		MinSize: minSize, Preference: []compression.Encoding{enc},
	}))
	require.NoError(t, err)
	mux := http.NewServeMux()
	api := humago.New(mux, huma.DefaultConfig("t", "1"))
	api.UseMiddleware(comp, recovery.New(api, recovery.WithLogger(logger),
		recovery.WithHandler(func(ctx huma.Context, _ any) {
			if ctx.Query("big") == "" {
				_ = huma.WriteErr(api, ctx, http.StatusInternalServerError, "Internal Server Error")

				return
			}
			ctx.SetHeader("Content-Type", "text/plain")
			ctx.SetStatus(http.StatusInternalServerError)
			_, _ = io.WriteString(ctx.BodyWriter(), bigBody)
		})))
	huma.Register(api, huma.Operation{OperationID: "boom", Method: http.MethodGet, Path: "/boom"},
		func(_ context.Context, _ *struct {
			Big string `query:"big"`
		},
		) (*huma.StreamResponse, error) {
			return &huma.StreamResponse{Body: func(ctx huma.Context) {
				ctx.SetHeader("Content-Length", "99999")
				ctx.SetHeader("Content-Type", "application/json")
				ctx.SetHeader(headerVary, "Accept-Encoding") // the handler lists it; the 500 must still list it
				panic(valBoom)
			}}, nil
		})
	huma.Register(api, huma.Operation{OperationID: "ok", Method: http.MethodGet, Path: "/ok"},
		func(context.Context, *empty) (*huma.StreamResponse, error) {
			return &huma.StreamResponse{Body: func(ctx huma.Context) {
				ctx.SetHeader("Content-Type", "text/plain")
				_, _ = io.WriteString(ctx.BodyWriter(), bigBody)
			}}, nil
		})

	return httpserver.Start(t, mux)
}

// fetchEncoded gets the path with the encoding accepted and returns the answer and its body as it came.
func fetchEncoded(
	t *testing.T,
	srv *httptest.Server,
	path string,
	enc compression.Encoding,
) (int, http.Header, []byte) {
	t.Helper()

	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL+path, http.NoBody)
	require.NoError(t, err)
	req.Header.Set("Accept-Encoding", string(enc))
	client := srv.Client()
	tr, ok := client.Transport.(*http.Transport)
	require.True(t, ok)
	tr.DisableCompression = true
	res, err := client.Do(req)
	require.NoError(t, err)
	body, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	require.NoError(t, res.Body.Close())

	return res.StatusCode, res.Header, body
}
