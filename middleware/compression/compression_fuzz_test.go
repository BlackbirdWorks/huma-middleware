package compression_test

import (
	"cmp"
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/humatest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/blackbirdworks/huma-middleware/middleware/compression"
)

// scriptTypes are the content types a script can pick, compressible or not.
func scriptTypes() []string {
	return []string{
		"",
		ctJSON,
		ctText,
		ctHTML,
		ctPNG,
		ctOctet,
		ctSSE,
		ctZip,
		"application/vnd.api+json",
		"TEXT/PLAIN;charset=utf-8",
	}
}

func scriptStatuses() []int {
	return []int{0, 200, 201, 204, 206, 304, 400, 404, 500, http.StatusSwitchingProtocols, http.StatusEarlyHints}
}

func scriptEncodings() []string {
	return []string{"", encIdent, encGzip, encBrotli, encZstd, "IDENTITY"}
}

func scriptMethods() []string { return []string{http.MethodGet, http.MethodHead, http.MethodPost} }

// script is a handler decoded from fuzz bytes: headers first, then an optional informational status, the final
// status and the body in chunks. Headers set after the status or the first write are not part of the contract of
// a huma handler, so a script never has them.
type script struct {
	flushAt   map[int]bool
	chunks    []int
	headers   [][2]string
	status    int
	total     int
	early     bool
	panics    bool
	noTrans   bool
	hasLength bool
	seed      byte
}

func decodeScript(b []byte) script {
	s := script{flushAt: map[int]bool{}}
	if len(b) > 0 {
		s.seed = b[0]
	}
	const maxOps = 24
	for i := 0; i+1 < len(b) && i/2 < maxOps; i += 2 {
		op, arg := b[i]%9, int(b[i+1])
		switch op {
		case 0:
			s.headers = append(s.headers, [2]string{hdrCT, pick(scriptTypes(), arg)})
		case 1:
			s.hasLength = true
		case 2:
			s.headers = append(s.headers, [2]string{hdrCE, pick(scriptEncodings(), arg)})
		case 3:
			s.status = pick(scriptStatuses(), arg)
		case 4:
			s.chunks = append(s.chunks, arg*arg%5000)
			s.total += arg * arg % 5000
		case 5:
			s.flushAt[len(s.chunks)] = true
		case 6:
			s.headers = append(s.headers, [2]string{hdrETag, strongETag})
		case 7:
			s.noTrans = arg%4 == 0
			if s.noTrans {
				s.headers = append(s.headers, [2]string{"Cache-Control", "public, no-transform"})
			}
		case 8:
			s.panics = arg%16 == 0
			if arg%3 == 0 {
				s.early = true
			}
		}
	}

	return s
}

// chunk is the deterministic, compressible bytes of one write; they differ between scripts.
const alphabet = "abcdefghijklmnopqrstuvwxyz"

func (s script) chunk(i, n int) []byte {
	out := make([]byte, n)
	for j := range out {
		out[j] = alphabet[(j/7+i+int(s.seed))%len(alphabet)]
	}

	return out
}

func (s script) run(ctx huma.Context) {
	for _, h := range s.headers {
		ctx.SetHeader(h[0], h[1])
	}
	if s.hasLength {
		ctx.SetHeader(hdrCL, strconv.Itoa(s.total))
	}
	if s.early {
		ctx.SetStatus(http.StatusEarlyHints)
	}
	if s.status != 0 || s.early {
		ctx.SetStatus(cmp.Or(s.status, http.StatusOK))
	}
	w := ctx.BodyWriter()
	for i, n := range s.chunks {
		if s.flushAt[i] {
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
		}
		_, _ = w.Write(s.chunk(i, n))
	}
	if s.flushAt[len(s.chunks)] {
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
	}
	if s.panics {
		panic("script panic")
	}
}

func pick[T any](from []T, i int) T { return from[i%len(from)] }

func runScript(mw compression.Middleware, s script, method, ae string) (result, bool) {
	var panicked bool
	rec := &finalWriter{header: http.Header{}}
	req := httptest.NewRequestWithContext(context.Background(), method, "/x", http.NoBody)
	if ae != "" {
		req.Header.Set(hdrAE, ae)
	}
	ctx := humatest.NewContext(&huma.Operation{OperationID: opID, Path: "/x"}, req, rec)
	func() {
		defer func() { panicked = recover() != nil }()
		if mw == nil {
			s.run(ctx)
		} else {
			mw(ctx, s.run)
		}
	}()
	if rec.code == 0 {
		rec.WriteHeader(http.StatusOK)
	}

	return result{Header: rec.final, StatusCode: rec.code, Raw: rec.body, Informational: rec.informational}, panicked
}

// finalWriter is a response writer that, like net/http, sends 1xx statuses with the headers so far and keeps the
// headers of the final response apart.
type finalWriter struct {
	header        http.Header
	final         http.Header
	body          []byte
	informational []int
	code          int
}

func (f *finalWriter) Header() http.Header { return f.header }

func (f *finalWriter) WriteHeader(code int) {
	if f.code != 0 {
		return
	}
	if code < http.StatusOK && code != http.StatusSwitchingProtocols {
		f.informational = append(f.informational, code)

		return
	}
	f.code, f.final = code, f.header.Clone()
}

func (f *finalWriter) Write(p []byte) (int, error) {
	f.WriteHeader(http.StatusOK)
	f.body = append(f.body, p...)

	return len(p), nil
}

func (*finalWriter) Flush() {}

func hasToken(h http.Header, name, token string) bool {
	for _, v := range h.Values(name) {
		for t := range strings.SplitSeq(v, ",") {
			if strings.EqualFold(strings.TrimSpace(t), token) {
				return true
			}
		}
	}

	return false
}

// compressibleType reports whether the default configuration may compress the type.
func compressibleType(ct string) bool {
	mt := strings.ToLower(strings.TrimSpace(strings.SplitN(ct, ";", 2)[0]))

	return strings.HasPrefix(mt, "text/") && mt != ctSSE || mt == ctJSON || strings.HasSuffix(mt, "+json")
}

// checkScript compares one compressed response with the plain run of the same script.
func checkScript(t *testing.T, mw compression.Middleware, s script, method, ae string) {
	t.Helper()
	plain, plainPanic := runScript(nil, s, method, ae)
	got, gotPanic := runScript(mw, s, method, ae)
	require.Equal(t, plainPanic, gotPanic, "a panic passes through")
	if plainPanic {
		return
	}
	ce := got.Header.Get(hdrCE)
	handlerCE := plain.Header.Get(hdrCE)
	assert.Equal(t, plain.StatusCode, got.StatusCode, "status")
	assert.Equal(t, plain.Informational, got.Informational, "informational statuses")
	if ce != handlerCE {
		// The middleware compressed: every rule of the documentation holds.
		assert.Contains(t, []string{encGzip, encBrotli, encZstd}, ce)
		_, ok := compression.Negotiate(ae, []compression.Encoding{compression.Encoding(ce)})
		assert.True(t, ok, "the client accepts %q by %q", ce, ae)
		assert.NotEqual(t, http.MethodHead, method)
		assert.NotContains(t, []int{204, 206, 304}, got.StatusCode)
		assert.GreaterOrEqual(t, got.StatusCode, 200)
		assert.False(t, s.noTrans, "no-transform")
		assert.True(t, compressibleType(got.Header.Get(hdrCT)), "type %q", got.Header.Get(hdrCT))
		assert.True(t, handlerCE == "" || strings.EqualFold(handlerCE, encIdent), "already encoded")
		assert.True(t, hasToken(got.Header, hdrVary, hdrAE), "Vary")
		assert.Empty(t, got.Header.Get(hdrCL), "no length for a compressed body")
		assert.Equal(t, string(plain.Raw), decodeNoFail(ce, got.Raw), "decoded body")
		if len(s.flushAt) == 0 {
			assert.GreaterOrEqual(t, s.total, 1024, "below the minimum")
		}

		return
	}
	assert.Equal(t, plain.Raw, got.Raw, "body as is")
	if cl := got.Header.Get(hdrCL); cl != "" {
		assert.Equal(t, strconv.Itoa(len(got.Raw)), cl, "length")
	}
	assert.Equal(t, plain.Header.Get(hdrCL), got.Header.Get(hdrCL))
}

func decodeNoFail(enc string, raw []byte) string {
	if len(raw) == 0 {
		return ""
	}

	return decodeNoRequire(enc, raw)
}

func FuzzMiddleware(f *testing.F) {
	big := []byte{0, 1, 4, 255, 4, 255, 4, 255}
	f.Add(big, []byte{0, 2, 4, 3, 5, 0}, allAE, byte(0))
	f.Add([]byte{0, 1, 5, 0, 4, 200}, big, "gzip;q=0, br", byte(0))
	f.Add([]byte{3, 3, 4, 255, 4, 255}, big, "*", byte(1))
	f.Add([]byte{8, 0, 3, 4}, []byte{8, 3, 0, 2, 4, 255}, "zstd, identity;q=0", byte(2))
	f.Add([]byte{0, 2, 2, 2, 4, 255, 4, 255, 4, 255}, big, "gzip", byte(0))
	f.Add([]byte{0, 1, 7, 0, 4, 255, 4, 255, 4, 255}, big, "gzip", byte(0))
	f.Add([]byte{0, 1, 6, 0, 1, 0, 4, 255, 4, 255, 4, 255}, big, "br", byte(0))
	f.Fuzz(func(t *testing.T, a, b []byte, ae string, m byte) {
		if len(a) > 64 || len(b) > 64 || len(ae) > 512 {
			t.Skip()
		}
		mw, err := compression.New()
		require.NoError(t, err)
		method := pick(scriptMethods(), int(m))
		checkScript(t, mw, decodeScript(a), method, ae)
		// A second, different response through the same middleware shows nothing of the first.
		checkScript(t, mw, decodeScript(b), method, ae)
	})
}
