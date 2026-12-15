package cors_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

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
		{http.MethodOptions, app, "POST", "content-type", ""},
		{http.MethodOptions, nullText, http.MethodGet, "", ""},
		{http.MethodOptions, evil, "PUT", "x-a\r\nX-B: c", ""}, {"POST", "https://APP.example.com", "", "", "x"},
		{http.MethodOptions, "http://localhost:3000", "DELETE", strings.Repeat("a,", 100), ""},
	} {
		f.Add(s[0], s[1], s[2], s[3], s[4])
	}

	configs := [][]cors.Option{
		{cors.WithOrigins(app, nullText, "http://localhost:3000"), cors.WithHeaders("content-type")},
		{
			cors.WithOrigins(app),
			cors.WithCredentials(),
			cors.WithMethods("PUT", "DELETE"),
			cors.WithExposeHeaders("ETag"),
		},
		{cors.WithAnyOrigin(), cors.WithAnyHeader()},
		{},
	}

	handlers := make([]func(http.Handler) http.Handler, len(configs))
	for i, opts := range configs {
		h, err := cors.Handler(opts...)
		require.NoError(f, err)

		handlers[i] = h
	}

	f.Fuzz(func(t *testing.T, method, origin, reqMethod, reqHeaders, extra string) {
		for i, handler := range handlers {
			checkFuzzed(t, handler, i == len(configs)-1, method, origin, reqMethod, reqHeaders, extra)
		}
	})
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

// FuzzConfig checks that New never panics on any text given as an origin, a method or a header name, and that every
// text it accepts is a valid header value.
func FuzzConfig(f *testing.F) {
	for _, s := range []string{
		app, nullText, "*", "https://a.com\r\nX: y", "HTTP://[::1]:80", "https://é.com", "a b", http.MethodGet, "x-token", "",
	} {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, text string) {
		for _, opts := range [][]cors.Option{
			{cors.WithOrigins(text)}, {cors.WithMethods(text)}, {cors.WithHeaders(text)}, {cors.WithExposeHeaders(text)},
		} {
			mw, err := cors.Handler(opts...)
			if err != nil {
				assert.Nil(t, mw)

				continue
			}

			req := httptest.NewRequestWithContext(t.Context(), http.MethodOptions, "/x", http.NoBody)
			req.Header.Set("Origin", text)
			req.Header.Set("Access-Control-Request-Method", text)

			rec := httptest.NewRecorder()
			mw(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})).ServeHTTP(rec, req)

			for name, values := range rec.Header() {
				for _, v := range values {
					assert.True(t, validHeaderValue(v), "%s: %q", name, v)
				}
			}
		}
	})
}
