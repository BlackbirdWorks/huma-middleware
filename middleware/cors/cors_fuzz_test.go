package cors_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/humatest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/blackbirdworks/huma-middleware/middleware/cors"
)

// validHeaderValue reports whether a header value has no byte that could end the line or start another header.
func validHeaderValue(v string) bool {
	return !strings.ContainsAny(v, "\r\n\x00")
}

// FuzzCORS checks, for any request headers and four fixed configurations, that the response never carries an
// Access-Control-Allow-Origin that is not exactly an allowed origin or `*`, never `*` with credentials, never a header
// value with a line break, that a preflight never reaches the handler and that any other request reaches it once.
func FuzzCORS(f *testing.F) {
	for _, s := range [][5]string{
		{http.MethodGet, app, "", "", ""},
		{http.MethodOptions, app, "POST", typeName, ""},
		{http.MethodOptions, nullText, http.MethodGet, "", ""},
		{http.MethodOptions, evil, putText, "x-a\r\nX-B: c", ""}, {"POST", "https://APP.example.com", "", "", "x"},
		{http.MethodOptions, "http://localhost:3000", deleteText, strings.Repeat("a,", 100), ""},
	} {
		f.Add(s[0], s[1], s[2], s[3], s[4])
	}

	configs := [][]cors.Option{
		{cors.WithOrigins(app, nullText, "http://localhost:3000"), cors.WithHeaders(typeName)},
		{
			cors.WithOrigins(app),
			cors.WithCredentials(),
			cors.WithMethods(putText, deleteText),
			cors.WithExposeHeaders("ETag"),
		},
		{cors.WithAnyOrigin(), cors.WithAnyHeader()},
		{},
	}

	handlers := make([]func(http.Handler) http.Handler, len(configs))
	humas := make([]cors.Middleware, len(configs))

	for i, opts := range configs {
		h, err := cors.Handler(opts...)
		require.NoError(f, err)

		handlers[i] = h

		m, err := cors.New(opts...)
		require.NoError(f, err)

		humas[i] = m
	}

	f.Fuzz(func(t *testing.T, method, origin, reqMethod, reqHeaders, extra string) {
		for i, handler := range handlers {
			checkFuzzed(t, handler, i == len(configs)-1, method, origin, reqMethod, reqHeaders, extra)
			checkAgree(t, handler, humas[i], method, origin, reqMethod, reqHeaders, extra)
		}
	})
}

// fuzzRequest is the request of the fuzz inputs: the Origin twice (the second one empty text is a second line too).
func fuzzRequest(t *testing.T, method, origin, reqMethod, reqHeaders, extra string) *http.Request {
	t.Helper()

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/x", http.NoBody)
	req.Method = method

	for name, value := range map[string]string{hOriginIn: origin, hReqM: reqMethod, hReqH: reqHeaders} {
		if value != "" {
			req.Header.Set(name, value)
		}
	}

	req.Header.Add(hOriginIn, extra)

	return req
}

// checkAgree sends the request through both forms and checks that they answer the same: the status, the CORS headers
// and whether the handler was reached.
func checkAgree(
	t *testing.T,
	handler func(http.Handler) http.Handler,
	mw cors.Middleware,
	method, origin, reqMethod, reqHeaders, extra string,
) {
	t.Helper()

	plainReached, humaReached := false, false
	plain := httptest.NewRecorder()
	handler(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { plainReached = true })).
		ServeHTTP(plain, fuzzRequest(t, method, origin, reqMethod, reqHeaders, extra))

	viaHuma := httptest.NewRecorder()
	mw(humatest.NewContext(
		&huma.Operation{OperationID: "x", Path: "/x"},
		fuzzRequest(t, method, origin, reqMethod, reqHeaders, extra),
		viaHuma,
	), func(huma.Context) { humaReached = true })

	assert.Equal(t, plainReached, humaReached, "both forms reach the handler or neither")
	assert.Equal(t, plain.Code, viaHuma.Code, "both forms answer the same status")
	assert.Equal(t, relevantNormalized(plain.Result().Header), relevantNormalized(viaHuma.Result().Header),
		"both forms write the same CORS headers")
}

// fuzzAllowed are the values that Access-Control-Allow-Origin may take in FuzzCORS.
func fuzzAllowed() map[string]bool {
	return map[string]bool{app: true, nullText: true, "http://localhost:3000": true, "*": true}
}

// checkFuzzed sends one request through a handler and checks the properties of FuzzCORS. grantsNothing is the
// handler of the empty configuration.
func checkFuzzed(
	t *testing.T,
	handler func(http.Handler) http.Handler,
	grantsNothing bool,
	method, origin, reqMethod, reqHeaders, extra string,
) {
	t.Helper()

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/x", http.NoBody)
	req.Method = method

	for name, value := range map[string]string{hOriginIn: origin, hReqM: reqMethod, hReqH: reqHeaders} {
		if value != "" {
			req.Header.Set(name, value)
		}
	}

	req.Header.Add(hOriginIn, extra)

	calls := 0
	rec := httptest.NewRecorder()
	handler(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls++ })).ServeHTTP(rec, req)

	first := origin
	if first == "" {
		first = extra
	}

	if !grantsNothing && first != "" && method == http.MethodOptions && reqMethod != "" {
		assert.Zero(t, calls, "a preflight never reaches the handler")
	} else {
		assert.Equal(t, 1, calls, "any other request reaches the handler once")
	}

	got := rec.Header().Get(hOrigin)
	if got != "" {
		assert.True(t, fuzzAllowed()[got], "allowed origin or star: %q", got)
	}

	if grantsNothing {
		assert.Empty(t, rec.Header(), "no configuration grants nothing")
	}

	if got == "*" {
		assert.Empty(t, rec.Header().Get(hCreds))
	}

	for name, values := range rec.Header() {
		assert.True(t, validHeaderValue(name))

		for _, v := range values {
			assert.True(t, validHeaderValue(v), "%s: %q", name, v)
		}
	}
}

// FuzzConfig checks that New never panics on any text given as an origin, a method or a header name, that every text it
// accepts is a valid header value, and that each accepted text reaches its response header: the request that uses it
// is built for each option.
func FuzzConfig(f *testing.F) {
	for _, s := range []string{
		app, nullText, "*", "https://a.com\r\nX: y", "HTTP://[::1]:80", "https://é.com", "a b", http.MethodGet, "x-token", "",
	} {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, text string) {
		for _, arm := range configArms(text) {
			checkArm(t, arm)
		}
	})
}

// configArm is one option given the fuzzed text, the request that uses it, and what an accepted text must give.
type configArm struct {
	headers map[string]string
	want    map[string]string
	opt     cors.Option
	status  int
}

func configArms(text string) []configArm {
	return []configArm{
		{opt: cors.WithOrigins(text), headers: map[string]string{hOriginIn: text}},
		{
			opt:     cors.WithMethods(text),
			headers: preflight(map[string]string{hReqM: text}),
			status:  http.StatusNoContent, want: map[string]string{hMethods: text},
		},
		{
			opt:     cors.WithHeaders(text),
			headers: preflight(map[string]string{hReqH: text}),
			status:  http.StatusNoContent, want: map[string]string{hHeaders: strings.ToLower(text)},
		},
		{
			opt:     cors.WithExposeHeaders(text),
			headers: map[string]string{hOriginIn: app},
			status:  http.StatusOK, want: map[string]string{hExpose: text},
		},
	}
}

func checkArm(t *testing.T, arm configArm) {
	t.Helper()

	mw, err := cors.Handler(cors.WithOrigins(app), arm.opt)
	if err != nil {
		assert.Nil(t, mw)

		return
	}

	method := http.MethodGet
	if arm.headers[hReqM] != "" {
		method = http.MethodOptions
	}

	rec := httptest.NewRecorder()
	mw(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})).ServeHTTP(rec, newRequest(method, arm.headers))

	if arm.status != 0 {
		assert.Equal(t, arm.status, rec.Code, "an accepted text works as configured")
	}

	for name, want := range arm.want {
		assert.Equal(t, want, rec.Header().Get(name), name)
	}

	for name, values := range rec.Header() {
		for _, v := range values {
			assert.True(t, validHeaderValue(v), "%s: %q", name, v)
		}
	}
}
