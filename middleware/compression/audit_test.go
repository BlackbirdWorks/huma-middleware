package compression_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humago"
	"github.com/danielgtaylor/huma/v2/humatest"
	"github.com/stretchr/testify/assert"

	"github.com/blackbirdworks/huma-middleware/middleware/compression"
	"github.com/blackbirdworks/huma-middleware/testhelpers/httpserver"
)

// runHostileAcceptEncoding checks that a client cannot make the middleware work in proportion to the size of the
// Accept-Encoding it sends, and that what a normal list means is kept.
func runHostileAcceptEncoding(t *testing.T) {
	t.Helper()

	junk := strings.Repeat("x-coding;q=0.5, ", 4000) // 64 KiB, 4000 elements
	manyLines := make([]string, 0, 5001)
	for range 5000 {
		manyLines = append(manyLines, "x-coding")
	}
	tests := []struct {
		name  string
		want  string
		lines []string
	}{
		{name: "coding before a long list", lines: []string{encGzip + ", " + junk}, want: encGzip},
		{name: "coding after a long list is not read", lines: []string{junk + encGzip}, want: ""},
		{name: "coding on the first of many lines", lines: append([]string{encGzip}, manyLines...), want: encGzip},
		{
			name:  "coding on the last of many lines is not read",
			lines: slices.Concat(manyLines, []string{encBrotli}),
			want:  "",
		},
		{name: "one long item", lines: []string{strings.Repeat("g", 70000)}, want: ""},
		{name: "gzip refused", lines: []string{"gzip;q=0, identity"}, want: ""},
		{name: "everything refused", lines: []string{"*;q=0, identity;q=0"}, want: ""},
		{name: "identity refused is not an error", lines: []string{"identity;q=0, gzip"}, want: encGzip},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			rec := httptest.NewRecorder()
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/x", http.NoBody)
			req.Header["Accept-Encoding"] = tt.lines
			mustNew(t)(humatest.NewContext(&huma.Operation{OperationID: opID, Path: "/x"}, req, rec),
				reply(200, []string{hdrCT, ctText}, big()))
			res := resultOf(t, rec)
			assert.Equal(t, tt.want, res.Header.Get(hdrCE))
			assert.Equal(t, big(), res.decoded(t))
			assert.Contains(t, res.Header.Values(hdrVary), varyAE)
		})
	}
}

// runContentRangeIsNeverCompressed covers an answer that is a part of a representation, whatever its status.
func runContentRangeIsNeverCompressed(t *testing.T) {
	t.Helper()

	tests := []struct {
		name   string
		status int
	}{
		{name: "206", status: http.StatusPartialContent},
		{name: "200 with a range", status: http.StatusOK},
		{name: "416", status: http.StatusRequestedRangeNotSatisfiable},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			res := serve(t, mustNew(t), http.MethodGet, []string{hdrAE, encGzip, "Range", "bytes=0-9"},
				reply(tt.status, []string{hdrCT, ctText, "Content-Range", "bytes 0-9/10", hdrCL, "10"}, "0123456789"))
			assert.Empty(t, res.Header.Get(hdrCE))
			assert.Equal(t, "10", res.Header.Get(hdrCL))
			assert.Equal(t, "0123456789", string(res.Raw))
		})
	}
}

// runWritersKeptByHandlersNeverReachAnotherResponse leaks the writer of a response to a goroutine that writes after
// the handler returned (or after [http.TimeoutHandler] answered), while many other requests are compressed: every
// answer must decode to exactly its own body. Run with -race.
func runWritersKeptByHandlersNeverReachAnotherResponse(t *testing.T) {
	t.Helper()

	tests := []struct {
		name    string
		timeout bool
	}{
		{name: "handler returned"},
		{name: "http.TimeoutHandler answered first", timeout: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			stop := make(chan struct{})
			var late sync.WaitGroup
			srv := httpserver.Start(t, leakyHandler(t, tt.timeout, stop, &late))

			fetchAll(t, srv, tt.timeout)
			close(stop)
			late.Wait()
		})
	}
}

// leakyHandler serves /n/{n} through the compression middleware; a request with the header X-Leak lets a goroutine
// keep the writer of its response and write to it, after the handler returned, until stop is closed.
func leakyHandler(t *testing.T, timeout bool, stop <-chan struct{}, late *sync.WaitGroup) http.Handler {
	t.Helper()

	mux := http.NewServeMux()
	api := humago.New(mux, huma.DefaultConfig("t", "1"))
	mw := mustNew(t, compression.WithDefault(compression.Config{MinSize: 1}))
	api.UseMiddleware(mw, func(ctx huma.Context, next func(huma.Context)) {
		kept := ctx.BodyWriter()
		leak := ctx.Header("X-Leak") != ""
		if leak && timeout {
			<-ctx.Context().Done() // the timeout handler has answered, and cancelled the request
		}
		next(ctx)
		if !leak {
			return
		}
		late.Go(func() {
			for range 20 {
				_, _ = kept.Write([]byte("LATE-BYTES-OF-ANOTHER-REQUEST"))
				runtime.Gosched() // let the other requests run between the late writes
			}
			<-stop
		})
	})
	huma.Get(api, "/n/{n}", func(_ context.Context, in *struct {
		N int `path:"n"`
	}) (*struct{ Body string }, error) {
		return &struct{ Body string }{Body: strings.Repeat("body-"+strconv.Itoa(in.N)+";", 100)}, nil
	})
	if timeout {
		return http.TimeoutHandler(mux, 500*time.Millisecond, "timeout")
	}

	return mux
}

// fetchBody requests /n/{n} with gzip and returns the status and the decoded JSON string of the answer.
func fetchBody(t *testing.T, srv *httptest.Server, n int, leak bool) (int, string) {
	t.Helper()

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+"/n/"+strconv.Itoa(n), http.NoBody)
	if err != nil {
		assert.Fail(t, "request not made", err.Error())

		return 0, ""
	}
	req.Header.Set(hdrAE, encGzip)
	if leak {
		req.Header.Set("X-Leak", "1")
	}
	resp, err := srv.Client().Do(req)
	if err != nil {
		assert.Fail(t, "request failed", err.Error())

		return 0, ""
	}
	raw, readErr := io.ReadAll(resp.Body)
	assert.NoError(t, readErr)
	assert.NoError(t, resp.Body.Close())
	var got string
	_ = json.Unmarshal([]byte(decodeNoRequire(encGzip, raw)), &got)

	return resp.StatusCode, got
}

// fetchAll requests 1,000 answers from 25 clients at once; every fifth request leaks its writer.
func fetchAll(t *testing.T, srv *httptest.Server, timeout bool) {
	t.Helper()

	var wg sync.WaitGroup
	for g := range 25 {
		wg.Go(func() {
			for i := range 40 {
				leak := i%5 == 0
				status, body := fetchBody(t, srv, g*100+i, leak)
				if leak {
					// its own answer may hold the late bytes that were written before the response finished
					if timeout {
						assert.Equal(t, http.StatusServiceUnavailable, status)
					}

					continue
				}
				assert.Equal(t, strings.Repeat("body-"+strconv.Itoa(g*100+i)+";", 100), body)
			}
		})
	}
	wg.Wait()
}
