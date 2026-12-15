package middleware_test

import (
	"context"
	"encoding/hex"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/blackbirdworks/huma-middleware/testhelpers/httpserver"
)

// fuzzStatuses are the statuses a fuzzed handler writes: informational, final, without body, redirect, errors.
func fuzzStatuses() []int { return []int{100, 102, 103, 200, 201, 204, 206, 301, 304, 404, 500, 599} }

// fuzzOps are the operations of a fuzzed handler on the response writer.
func fuzzOps() []func(w http.ResponseWriter) {
	set := func(name, value string) func(http.ResponseWriter) {
		return func(w http.ResponseWriter) { w.Header().Set(name, value) }
	}
	del := func(name string) func(http.ResponseWriter) {
		return func(w http.ResponseWriter) { w.Header().Del(name) }
	}

	return []func(http.ResponseWriter){
		set("Access-Control-Allow-Origin", "*"),
		set("Access-Control-Allow-Credentials", "true"),
		set("Vary", "X-A"),
		func(w http.ResponseWriter) { w.Header().Add("Vary", "Cookie") },
		set(headerXCTO, "other"),
		del(headerXCTO),
		func(w http.ResponseWriter) {
			w.Header()["access-control-allow-origin"] = []string{"https://evil.example"}
		},
		func(w http.ResponseWriter) { _, _ = io.WriteString(w, "ab") },
		func(w http.ResponseWriter) { _ = http.NewResponseController(w).Flush() },
		set("X-Other", "1"),
		del("Vary"),
		func(w http.ResponseWriter) { w.Header()["Access-Control-Expose-Headers"] = []string{"X-Secret"} },
	}
}

// runOps runs a handler made of bytes: a byte below 12 is one operation, 12 returns, and 13 writes the status that the
// next byte picks.
func runOps(w http.ResponseWriter, ops []byte) {
	table := fuzzOps()
	statuses := fuzzStatuses()

	for i := 0; i < len(ops); i++ {
		switch op := int(ops[i]) % 14; op {
		case 12:
			return
		case 13:
			i++
			if i < len(ops) {
				w.WriteHeader(statuses[int(ops[i])%len(statuses)])
			}
		default:
			table[op](w)
		}
	}
}

// answerOf is the client-visible result of one request.
type answerOf struct {
	header http.Header
	body   string
	status int
	failed bool
}

// FuzzCommitWriter runs random sequences of writer operations through a real server, bare and behind the middlewares,
// and checks that the client sees the same status and body, that the security headers are always there exactly once
// with the allowed origin, that nothing else changes, and that no Vary value of the handler is lost.
func FuzzCommitWriter(f *testing.F) {
	for _, s := range [][]byte{
		{}, {7}, {13, 3, 7}, {13, 2}, {0, 1, 4, 7}, {8, 7}, {13, 0, 13, 3, 7}, {2, 10, 7}, {6, 11, 13, 5},
		{13, 5, 7, 8, 12, 7},
	} {
		f.Add(s)
	}

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ops, _ := hex.DecodeString(r.URL.Query().Get("ops"))
		runOps(w, ops)
	})
	quiet := httpserver.Options{ErrorHandler: slog.DiscardHandler}
	bare := httpserver.StartWith(f, handler, quiet)
	wrapped := httpserver.StartWith(f, commitStack(f, handler), quiet)

	get := func(t *testing.T, srv *httptest.Server, ops string) answerOf {
		t.Helper()

		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL+"/?ops="+ops, http.NoBody)
		require.NoError(t, err)
		req.Header.Set("Origin", corsApp)

		res, err := srv.Client().Do(req)
		if err != nil {
			return answerOf{failed: true}
		}
		defer func() { _ = res.Body.Close() }()

		b, err := io.ReadAll(res.Body)

		return answerOf{status: res.StatusCode, header: res.Header, body: string(b), failed: err != nil}
	}

	f.Fuzz(func(t *testing.T, ops []byte) {
		// the hex query must stay far below the header limit of the server
		enc := hex.EncodeToString(ops[:min(len(ops), 4096)])
		want := get(t, bare, enc)
		got := get(t, wrapped, enc)

		require.Equal(t, want.failed, got.failed, "the same transport outcome")

		if got.failed {
			return
		}

		assert.Equal(t, want.status, got.status)
		assert.Equal(t, want.body, got.body)
		assert.Equal(t, []string{corsApp}, got.header.Values(headerACAO))
		assert.Equal(t, []string{nosniffText}, got.header.Values("X-Content-Type-Options"))
		assert.Empty(t, got.header.Values("Access-Control-Allow-Credentials"))
		assert.Empty(t, got.header.Values("Access-Control-Expose-Headers"))

		vary := strings.ToLower(strings.Join(got.header.Values("Vary"), ","))
		assert.Contains(t, vary, "origin")

		for _, v := range want.header.Values("Vary") {
			assert.Contains(t, vary, strings.ToLower(v), "the Vary of the handler is kept")
		}

		for name := range want.header {
			if slices.Contains([]string{headerACAO, "Access-Control-Allow-Credentials",
				"Access-Control-Expose-Headers", headerXCTO, "Vary", "Date"}, name) {
				continue
			}

			assert.Equal(t, want.header[name], got.header[name], name)
		}

		for name := range got.header {
			if strings.HasPrefix(name, "Access-Control-") && name != headerACAO {
				assert.Failf(t, "unexpected header", "%s", name)
			}
		}
	})
}
