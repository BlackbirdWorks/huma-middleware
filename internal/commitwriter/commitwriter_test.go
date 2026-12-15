package commitwriter_test

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/humatest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/blackbirdworks/huma-middleware/internal/commitwriter"
	"github.com/blackbirdworks/huma-middleware/testhelpers/writers"
)

// hook counts its calls and writes a header, as a middleware does.
type hook struct {
	filtered []string
	commits  int
	drop     bool
}

func (h *hook) Commit(hd http.Header) {
	h.commits++
	hd.Set("X-Committed", "yes")
}

func (h *hook) Filter(name, _ string, _ bool) bool {
	h.filtered = append(h.filtered, name)

	return !h.drop
}

// forgetting is a hook that notes that the headers were forgotten.
type forgetting struct {
	hook

	forgotten int
}

func (f *forgetting) Forget() { f.forgotten++ }

func (h *hook) CommitCtx(ctx huma.Context) {
	h.commits++
	ctx.SetHeader("X-Committed", "yes")
}

func TestSlot_Wrap(t *testing.T) {
	t.Parallel()

	tests := []struct {
		use         func(t *testing.T, w http.ResponseWriter)
		name        string
		wantCommits int
	}{
		{name: "nothing", use: func(*testing.T, http.ResponseWriter) {}},
		{
			name: "controller deadline",
			use: func(t *testing.T, w http.ResponseWriter) {
				t.Helper()

				// the recorder has no deadline: the controller asks it through Unwrap and is told so
				require.ErrorIs(t, http.NewResponseController(w).SetWriteDeadline(time.Time{}), http.ErrNotSupported)
			},
		},
		{
			name: "interim status",
			use:  func(_ *testing.T, w http.ResponseWriter) { w.WriteHeader(http.StatusEarlyHints) },
		},
		{
			name:        "status",
			use:         func(_ *testing.T, w http.ResponseWriter) { w.WriteHeader(http.StatusAccepted) },
			wantCommits: 1,
		},
		{
			name: "interim then final", wantCommits: 1,
			use: func(_ *testing.T, w http.ResponseWriter) {
				w.WriteHeader(http.StatusEarlyHints)
				w.WriteHeader(http.StatusOK)
			},
		},
		{name: "body", use: func(_ *testing.T, w http.ResponseWriter) { _, _ = w.Write([]byte("x")) }, wantCommits: 1},
		{
			name:        "string body",
			use:         func(_ *testing.T, w http.ResponseWriter) { _, _ = io.WriteString(w, "x") },
			wantCommits: 1,
		},
		{
			name:        "twice",
			use:         func(_ *testing.T, w http.ResponseWriter) { _, _ = w.Write(nil); _, _ = w.Write(nil) },
			wantCommits: 1,
		},
		{
			name: "flush", wantCommits: 1,
			use: func(t *testing.T, w http.ResponseWriter) {
				t.Helper()

				f, ok := w.(http.Flusher)
				assert.True(t, ok)
				f.Flush()
			},
		},
		{
			name: "controller flush", wantCommits: 1,
			use: func(t *testing.T, w http.ResponseWriter) {
				t.Helper()
				require.NoError(t, http.NewResponseController(w).Flush())
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var (
				slot commitwriter.Slot
				h    hook
			)

			rec := httptest.NewRecorder()
			w := slot.Wrap(rec, &h)
			_, isHijacker := w.(http.Hijacker)
			_, isReaderFrom := w.(io.ReaderFrom)
			assert.False(t, isHijacker)
			assert.False(t, isReaderFrom)

			tt.use(t, w)
			assert.Equal(t, tt.wantCommits, h.commits)

			slot.Finish()
			assert.Equal(t, 1, h.commits, "a response that the handler did not start is committed when it returns")
			assert.Equal(t, "yes", rec.Header().Get("X-Committed"))
			slot.Finish()
			assert.Equal(t, 1, h.commits, "never twice")
		})
	}

	t.Run("hijack", checkHijack)

	t.Run("read from", checkReadFrom)

	t.Run("hijack and read from", checkBoth)

	t.Run("hijack fails", checkHijackFails)

	t.Run("flush not supported", checkFlushNotSupported)

	t.Run("empty copy", checkEmptyCopy)
}

// noFlushWriter is a response writer that can not flush and does not unwrap.
type noFlushWriter struct{ rec *httptest.ResponseRecorder }

func (n noFlushWriter) Header() http.Header         { return n.rec.Header() }
func (n noFlushWriter) Write(b []byte) (int, error) { return n.rec.Write(b) } //nolint:wrapcheck // test double
func (n noFlushWriter) WriteHeader(c int)           { n.rec.WriteHeader(c) }

// failHijacker is a hijacker that refuses.
type failHijacker struct{ *httptest.ResponseRecorder }

var errNoHijack = errors.New("no hijack")

func (failHijacker) Hijack() (net.Conn, *bufio.ReadWriter, error) { return nil, nil, errNoHijack }

// An operation that sent nothing leaves the headers to the handler: the hook runs again when they are sent.
func checkHijackFails(t *testing.T) {
	t.Parallel()

	var (
		slot commitwriter.Slot
		h    hook
	)

	w := slot.Wrap(failHijacker{httptest.NewRecorder()}, &h)
	hj, ok := w.(http.Hijacker)
	require.True(t, ok)
	_, _, err := hj.Hijack()
	require.ErrorIs(t, err, errNoHijack)
	assert.Equal(t, 1, h.commits)
	_, _ = w.Write([]byte("x"))
	assert.Equal(t, 2, h.commits)
}

func checkFlushNotSupported(t *testing.T) {
	t.Parallel()

	var (
		slot commitwriter.Slot
		h    hook
	)

	w := slot.Wrap(noFlushWriter{httptest.NewRecorder()}, &h)
	require.ErrorIs(t, http.NewResponseController(w).Flush(), http.ErrNotSupported)
	assert.Equal(t, 1, h.commits)
	_, _ = w.Write([]byte("x"))
	assert.Equal(t, 2, h.commits)
}

func checkEmptyCopy(t *testing.T) {
	t.Parallel()

	var (
		slot  commitwriter.Slot
		h     hook
		calls int
	)

	w := slot.Wrap(writers.ReaderFrom{ResponseRecorder: httptest.NewRecorder(), Calls: &calls}, &h)
	rf, ok := w.(io.ReaderFrom)
	require.True(t, ok)
	_, err := rf.ReadFrom(strings.NewReader(""))
	require.NoError(t, err)
	assert.Equal(t, 1, h.commits)
	_, _ = w.Write([]byte("x"))
	assert.Equal(t, 2, h.commits)
}

// plainWriter is a body writer that can not flush.
type plainWriter struct{ w io.Writer }

func (p plainWriter) Write(b []byte) (int, error) { return p.w.Write(b) } //nolint:wrapcheck // test double

// errFlush is what a body writer with FlushError reports.
var errFlush = errors.New("flush failed")

type flushErrWriter struct{ plainWriter }

func (flushErrWriter) FlushError() error { return errFlush }

type flushNoWriter struct{ plainWriter }

func (flushNoWriter) FlushError() error { return http.ErrNotSupported }

// hctx lets bodyCtx embed the huma context without the field shadowing its Context method.
type hctx = huma.Context

// bodyCtx is a huma context with the body writer of the test.
type bodyCtx struct {
	hctx

	body io.Writer
}

func (b bodyCtx) BodyWriter() io.Writer { return b.body }

// ctxRow is one use of a wrapped huma context.
type ctxRow struct {
	use         func(t *testing.T, c huma.Context) error
	body        func(rec *httptest.ResponseRecorder) io.Writer
	wantErr     error
	name        string
	wantCommits int
}

func ctxRows() []ctxRow {
	return []ctxRow{
		{name: "nothing", use: func(*testing.T, huma.Context) error { return nil }},
		{
			name: "interim status",
			use: func(_ *testing.T, c huma.Context) error {
				c.SetStatus(http.StatusEarlyHints)

				return nil
			},
		},
		{
			name: "status", wantCommits: 1,
			use: func(_ *testing.T, c huma.Context) error {
				c.SetStatus(http.StatusAccepted)

				return nil
			},
		},
		{
			name: "body", wantCommits: 1,
			use: func(_ *testing.T, c huma.Context) error {
				_, err := c.BodyWriter().Write([]byte("x"))

				return err
			},
		},
		{
			name: "flush", wantCommits: 1,
			use: func(t *testing.T, c huma.Context) error {
				t.Helper()

				return flusher(t, c.BodyWriter()).FlushError()
			},
		},
		{
			name: "flush error", wantCommits: 1, wantErr: errFlush,
			body: func(*httptest.ResponseRecorder) io.Writer { return flushErrWriter{plainWriter{io.Discard}} },
			use: func(t *testing.T, c huma.Context) error {
				t.Helper()

				return flusher(t, c.BodyWriter()).FlushError()
			},
		},
		{
			name: "flush not supported", wantErr: http.ErrNotSupported,
			body: func(*httptest.ResponseRecorder) io.Writer { return plainWriter{io.Discard} },
			use: func(t *testing.T, c huma.Context) error {
				t.Helper()

				return flusher(t, c.BodyWriter()).FlushError()
			},
		},
		{
			name: "derived context", wantCommits: 1,
			use: func(_ *testing.T, c huma.Context) error {
				c.SetHeader("X-Own", "1")
				d := huma.WithContext(c, context.Background())
				d.SetStatus(http.StatusOK)

				return nil
			},
		},
	}
}

func TestCtxSlot_Wrap(t *testing.T) {
	t.Parallel()

	tests := ctxRows()

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var (
				slot commitwriter.CtxSlot
				h    hook
			)

			rec := httptest.NewRecorder()

			base := newCtx(
				&huma.Operation{OperationID: "x", Path: "/"},
				httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/", http.NoBody),
				rec,
			)
			if tt.body != nil {
				base = bodyCtx{hctx: base, body: tt.body(rec)}
			}

			c := slot.Wrap(base, &h)
			require.ErrorIs(t, tt.use(t, c), tt.wantErr)
			assert.Equal(t, tt.wantCommits, h.commits)

			want := max(tt.wantCommits, 1)
			slot.Finish()
			assert.Equal(t, want, h.commits)
			slot.Finish()
			assert.Equal(t, want, h.commits)
		})
	}

	t.Run("filter drops", checkFilter)

	t.Run("flush reports not supported", checkCtxFlushNotSupported)
}

// flusher is the FlushError of a body writer.
func flusher(t *testing.T, w io.Writer) interface{ FlushError() error } {
	t.Helper()

	f, ok := w.(interface{ FlushError() error })
	require.True(t, ok)

	return f
}

func checkHijack(t *testing.T) {
	t.Parallel()

	var (
		slot commitwriter.Slot
		h    hook
	)

	w := slot.Wrap(&writers.Hijacker{ResponseRecorder: httptest.NewRecorder()}, &h)
	hj, ok := w.(http.Hijacker)
	require.True(t, ok)
	_, isReaderFrom := w.(io.ReaderFrom)
	assert.False(t, isReaderFrom)
	_, _, err := hj.Hijack()
	require.NoError(t, err)
	assert.Equal(t, 1, h.commits)
}

func checkReadFrom(t *testing.T) {
	t.Parallel()

	var (
		slot  commitwriter.Slot
		h     hook
		calls int
	)

	w := slot.Wrap(writers.ReaderFrom{ResponseRecorder: httptest.NewRecorder(), Calls: &calls}, &h)
	_, isHijacker := w.(http.Hijacker)
	assert.False(t, isHijacker)
	rf, ok := w.(io.ReaderFrom)
	require.True(t, ok)
	_, err := rf.ReadFrom(strings.NewReader("abc"))
	require.NoError(t, err)
	assert.Equal(t, 1, calls)
	assert.Equal(t, 1, h.commits)
}

func checkBoth(t *testing.T) {
	t.Parallel()

	var (
		slot  commitwriter.Slot
		h     hook
		calls int
	)

	w := slot.Wrap(
		writers.Both{Hijacker: &writers.Hijacker{ResponseRecorder: httptest.NewRecorder()}, Calls: &calls},
		&h,
	)
	hj, isHijacker := w.(http.Hijacker)
	require.True(t, isHijacker)
	rf, isReaderFrom := w.(io.ReaderFrom)
	require.True(t, isReaderFrom)
	_, err := rf.ReadFrom(strings.NewReader("abc"))
	require.NoError(t, err)
	_, _, err = hj.Hijack()
	require.NoError(t, err)
	assert.Equal(t, 1, calls)
	assert.Equal(t, 1, h.commits)
}

// A flush that sent nothing leaves the headers to the rest of the chain: the hook runs again when they are sent.
func checkCtxFlushNotSupported(t *testing.T) {
	t.Parallel()

	var (
		slot commitwriter.CtxSlot
		h    hook
	)

	rec := httptest.NewRecorder()
	base := bodyCtx{
		hctx: newCtx(
			&huma.Operation{OperationID: "x", Path: "/"},
			httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/", http.NoBody),
			rec,
		),
		body: flushNoWriter{plainWriter{io.Discard}},
	}
	c := slot.Wrap(base, &h)
	require.ErrorIs(t, flusher(t, c.BodyWriter()).FlushError(), http.ErrNotSupported)
	assert.Equal(t, 1, h.commits)
	_, _ = c.BodyWriter().Write([]byte("x"))
	assert.Equal(t, 2, h.commits)
}

func checkFilter(t *testing.T) {
	t.Parallel()

	var (
		slot commitwriter.CtxSlot
		h    = hook{drop: true}
	)

	rec := httptest.NewRecorder()
	c := slot.Wrap(humatest.NewContext(
		&huma.Operation{OperationID: "x", Path: "/"},
		httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/", http.NoBody),
		rec,
	), &h)
	c.SetHeader("X-A", "1")
	c.AppendHeader("X-B", "2")

	assert.Equal(t, []string{"X-A", "X-B"}, h.filtered)
	assert.Empty(t, rec.Header().Values("X-A"))
	assert.Empty(t, rec.Header().Values("X-B"))
}

// newCtx is a huma context over the request and the recorder.
func newCtx(op *huma.Operation, req *http.Request, rec *httptest.ResponseRecorder) huma.Context {
	return humatest.NewContext(op, req, rec)
}

// nameless is a huma context whose body writer has no header map (an adapter that hides it).
type nameless struct{ hctx }

func (nameless) BodyWriter() io.Writer { return plainWriter{io.Discard} }

// loop is a context that wraps itself.
type loop struct{ nameless }

func (l loop) Unwrap() huma.Context { return l }

// dead is a context that wraps nothing.
type dead struct{ nameless }

func (dead) Unwrap() huma.Context { return nil }

func TestContext_Unwrap(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
	}{
		{name: "base context"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var (
				slot commitwriter.CtxSlot
				h    hook
			)

			base := newCtx(
				&huma.Operation{OperationID: "x", Path: "/"},
				httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/", http.NoBody),
				httptest.NewRecorder(),
			)
			c, ok := slot.Wrap(base, &h).(interface{ Unwrap() huma.Context })
			require.True(t, ok)
			assert.Equal(t, base, c.Unwrap())
		})
	}
}

func TestContext_ForgetHeaders(t *testing.T) {
	t.Parallel()

	tests := []struct {
		hook          commitwriter.CtxHook
		name          string
		wantForgotten int
	}{
		{name: "hook that forgets", hook: &forgetting{}, wantForgotten: 1},
		{name: "hook that keeps no note", hook: &hook{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var slot commitwriter.CtxSlot

			base := newCtx(
				&huma.Operation{OperationID: "x", Path: "/"},
				httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/", http.NoBody),
				httptest.NewRecorder(),
			)
			f, ok := slot.Wrap(base, tt.hook).(interface{ ForgetHeaders() })
			require.True(t, ok)
			f.ForgetHeaders()

			if h, isForgetting := tt.hook.(*forgetting); isForgetting {
				assert.Equal(t, tt.wantForgotten, h.forgotten)
			}
		})
	}
}

func TestResponseHeader(t *testing.T) {
	t.Parallel()

	base := func(w *httptest.ResponseRecorder) huma.Context {
		return newCtx(
			&huma.Operation{OperationID: "x", Path: "/"},
			httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/", http.NoBody),
			w,
		)
	}

	tests := []struct {
		ctx  func(w *httptest.ResponseRecorder) huma.Context
		name string
		want bool
	}{
		{name: "adapter", ctx: base, want: true},
		{
			name: "wrapped",
			ctx: func(w *httptest.ResponseRecorder) huma.Context {
				var slot commitwriter.CtxSlot

				return slot.Wrap(base(w), &hook{})
			},
			want: true,
		},
		{name: "hidden writer", ctx: func(w *httptest.ResponseRecorder) huma.Context { return nameless{base(w)} }},
		{name: "wraps itself", ctx: func(w *httptest.ResponseRecorder) huma.Context { return loop{nameless{base(w)}} }},
		{
			name: "wraps nothing",
			ctx:  func(w *httptest.ResponseRecorder) huma.Context { return dead{nameless{base(w)}} },
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			w := httptest.NewRecorder()
			h := commitwriter.ResponseHeader(tt.ctx(w))

			if !tt.want {
				assert.Nil(t, h)

				return
			}

			h.Set("X-Probe", "1")
			assert.Equal(t, "1", w.Header().Get("X-Probe"), "the live map of the response")
		})
	}
}
