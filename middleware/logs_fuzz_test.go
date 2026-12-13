package middleware_test

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/humatest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/blackbirdworks/huma-middleware/middleware/accesslog"
	"github.com/blackbirdworks/huma-middleware/middleware/logging"
)

// maxFuzzID is the most bytes of a client's request ID that the logs keep.
const maxFuzzID = 256

func fuzzRequest(method, path, query, ua, referer, id, xff, traceparent string) *http.Request {
	h := http.Header{}
	for name, v := range map[string]string{
		"User-Agent": ua, "Referer": referer, "X-Request-Id": id, "X-Forwarded-For": xff, "Traceparent": traceparent,
	} {
		if v != "" {
			h[name] = []string{v}
		}
	}

	return (&http.Request{
		Method: method, URL: &url.URL{Path: path, RawQuery: query}, Header: h, Host: "example.test",
		RemoteAddr: "192.0.2.1:1234", RequestURI: path, Proto: "HTTP/1.1", Body: http.NoBody,
	}).WithContext(context.Background())
}

func validHeaderValue(v string) bool {
	for i := range len(v) {
		if c := v[i]; (c < ' ' && c != '\t') || c == 0x7f {
			return false
		}
	}

	return true
}

func FuzzLogs(f *testing.F) {
	f.Add(
		"GET",
		"/a/b",
		"x=1",
		"curl/8",
		"https://example.test/",
		"abc-123",
		"203.0.113.5",
		"00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01",
		byte(0),
	)
	f.Add("GET", "/a\nb", "q=\r\n", "ua\r\n{\"msg\":\"request\"}", "ref\"", "id\r\ninjected=1", "x\x00", "zz", byte(1))
	f.Add(
		"POST",
		"/\xff\xfe",
		"%zz",
		"\xc3\x28",
		"\x1b[31m",
		strings.Repeat("A", 10240),
		strings.Repeat("1,", 5000),
		"00-"+strings.Repeat("0", 32),
		byte(2),
	)
	f.Add("G E T", "", "", "", "", `{"level":"INFO","msg":"request"}`+"\n", "", "", byte(3))
	f.Fuzz(func(t *testing.T, method, path, query, ua, referer, id, xff, traceparent string, mode byte) {
		if len(method)+len(path)+len(query)+len(ua)+len(referer)+len(id)+len(xff)+len(traceparent) > 1<<16 {
			t.Skip()
		}
		var buf bytes.Buffer
		jsonOut := mode&1 == 0
		var h slog.Handler = slog.NewTextHandler(&buf, nil)
		if jsonOut {
			h = slog.NewJSONHandler(&buf, nil)
		}
		logger := slog.New(h)
		req := fuzzRequest(method, path, query, ua, referer, id, xff, traceparent)
		rec := httptest.NewRecorder()
		acc := []accesslog.Option{
			accesslog.WithLogger(logger), accesslog.WithRequestIDGenerator(func() string { return "generated" }),
			accesslog.WithHeaders("Referer", "X-Forwarded-For"),
		}
		logOpts := []logging.Option{logging.WithLogger(logger)}
		if mode&2 == 0 {
			next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				logging.FromContext(r.Context()).InfoContext(r.Context(), "handler")
				_, _ = w.Write([]byte("ok"))
			})
			logging.Handler(accesslog.Handler(acc...)(next), logOpts...).ServeHTTP(rec, req)
		} else {
			op := &huma.Operation{OperationID: "op", Path: "/x"}
			ctx := humatest.NewContext(op, req, rec)
			logging.New(logOpts...)(ctx, func(c huma.Context) {
				accesslog.New(acc...)(c, func(c huma.Context) {
					logging.FromContext(c.Context()).InfoContext(c.Context(), "handler")
					_, _ = c.BodyWriter().Write([]byte("ok"))
				})
			})
		}
		checkLogs(t, buf.String(), rec.Header(), jsonOut, path, id)
	})
}

// checkLogs asserts what the access log promises about the output of one request: the handler record and exactly
// one access record, each on one line, and the request ID bounded.
func checkLogs(t *testing.T, out string, header http.Header, jsonOut bool, path, id string) {
	t.Helper()
	require.True(t, strings.HasSuffix(out, "\n"), "records end with one newline")
	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	require.Len(t, lines, 2, "the handler record and exactly one access record: %q", out)
	assert.NotContains(t, out, "\r")
	for _, v := range header {
		for _, s := range v {
			assert.True(t, validHeaderValue(s), "response header value %q", s)
		}
	}
	access := 0
	for _, l := range lines {
		if !jsonOut {
			if strings.Contains(l, "msg=request") {
				access++
			}

			continue
		}
		m := map[string]any{}
		require.NoError(t, json.Unmarshal([]byte(l), &m), "one JSON object per line: %q", l)
		if m["msg"] != "request" {
			continue
		}
		access++
		if utf8.ValidString(path) {
			assert.Equal(t, path, m["path"])
		}
		rid, _ := m["request_id"].(string)
		// An invalid byte is logged as U+FFFD, 3 bytes.
		assert.LessOrEqual(t, len(rid), 3*maxFuzzID, "request ID is bounded")
		if id != "" && len(id) <= maxFuzzID && utf8.ValidString(id) {
			assert.Equal(t, id, rid)
		}
	}
	assert.Equal(t, 1, access, "one access record")
}
