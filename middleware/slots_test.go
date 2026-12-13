package middleware_test

import (
	"bufio"
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/blackbirdworks/huma-middleware/middleware/accesslog"
	"github.com/blackbirdworks/huma-middleware/middleware/logging"
	"github.com/blackbirdworks/huma-middleware/middleware/recovery"
	"github.com/blackbirdworks/huma-middleware/middleware/tracing"
)

var errHijacked = errors.New("hijack reached the server writer")

// hijackRecorder is a server-like writer that can be hijacked and flushed.
type hijackRecorder struct {
	*httptest.ResponseRecorder

	hijacked bool
}

func (h *hijackRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	h.hijacked = true

	return nil, nil, errHijacked
}

// slotChain is the plain chain with every middleware that takes a slot of the request state of logging. The records
// of the access log are appended to recs.
func slotChain(next http.Handler, tp *sdktrace.TracerProvider, recs *[]accesslog.Record, mu *sync.Mutex) http.Handler {
	quiet := slog.New(slog.DiscardHandler)
	access := accesslog.Handler(accesslog.WithLogger(quiet),
		accesslog.WithRecordFunc(func(_ context.Context, _ *slog.Logger, r *accesslog.Record) {
			mu.Lock()
			*recs = append(*recs, *r)
			mu.Unlock()
		}))

	return logging.Handler(access(recovery.Handler()(tracing.Handler(next, tracing.WithTracerProvider(tp)))),
		logging.WithLogger(quiet))
}

func newSlotChain(next http.Handler) (http.Handler, *[]accesslog.Record) {
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(tracetest.NewInMemoryExporter()))
	recs := &[]accesslog.Record{}

	return slotChain(next, tp, recs, &sync.Mutex{}), recs
}

func slotGet(h http.Handler, w http.ResponseWriter) {
	h.ServeHTTP(w, httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/x", http.NoBody))
}

// TestSlots checks that the slots that the request state of logging hands out never serve two users or two requests.
func TestSlots(t *testing.T) {
	t.Parallel()

	tests := []struct {
		run  func(t *testing.T)
		name string
	}{
		{name: "two requests have their own writers", run: runSlotsTwoRequests},
		{name: "logging twice nests its own state", run: runSlotsNestedLogging},
		{name: "access log outside logging", run: runSlotsAccessLogOutside},
		{name: "context replaced inside the chain", run: runSlotsContextReplaced},
		{name: "panic after the response started", run: runSlotsPanicStarted},
		{name: "stacked access logs and recoveries", run: runSlotsStacked},
		{name: "panic before the response started", run: runSlotsPanicNotStarted},
		{name: "hijack and flush reach the server writer", run: runSlotsHijackFlush},
		{name: "goroutines log while the access log ends", run: runSlotsFanOut},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			tt.run(t)
		})
	}
}

// runSlotsTwoRequests keeps the writer of the first request and writes through it after the second one ran: the
// bytes go to the first recorder, and the second request keeps its own status and size.
func runSlotsTwoRequests(t *testing.T) {
	t.Helper()

	var kept []http.ResponseWriter
	var loggers []*slog.Logger
	h, recs := newSlotChain(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		kept = append(kept, w)
		loggers = append(loggers, logging.FromContext(r.Context()))
		w.WriteHeader(http.StatusCreated + len(kept))
		_, _ = w.Write([]byte("abc"))
	}))
	rec1, rec2 := httptest.NewRecorder(), httptest.NewRecorder()
	slotGet(h, rec1)
	slotGet(h, rec2)
	_, err := kept[0].Write([]byte("late"))
	require.NoError(t, err)

	assert.Equal(t, "abclate", rec1.Body.String())
	assert.Equal(t, "abc", rec2.Body.String())
	assert.NotSame(t, loggers[0], loggers[1])
	require.Len(t, *recs, 2)
	assert.Equal(t, http.StatusCreated+1, (*recs)[0].Status)
	assert.Equal(t, http.StatusCreated+2, (*recs)[1].Status)
	assert.EqualValues(t, 3, (*recs)[0].Size)
	assert.EqualValues(t, 3, (*recs)[1].Size)
}

// runSlotsNestedLogging puts a second logging, access log, recovery and tracing inside the first: each gets the slots
// of its own state, and both access logs see the status of the response.
func runSlotsNestedLogging(t *testing.T) {
	t.Helper()

	var mu sync.Mutex
	var recs []accesslog.Record
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(tracetest.NewInMemoryExporter()))
	inner := slotChain(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTeapot)
		_, _ = w.Write([]byte("tea"))
	}), tp, &recs, &mu)
	outer := slotChain(inner, tp, &recs, &mu)
	rec := httptest.NewRecorder()
	slotGet(outer, rec)

	assert.Equal(t, http.StatusTeapot, rec.Code)
	assert.Equal(t, "tea", rec.Body.String())
	require.Len(t, recs, 2)
	for _, r := range recs {
		assert.Equal(t, http.StatusTeapot, r.Status)
		assert.EqualValues(t, 3, r.Size)
	}
}

// runSlotsAccessLogOutside installs the access log outside of logging: the state is not there yet, so it allocates
// its own writer and still records status and size.
func runSlotsAccessLogOutside(t *testing.T) {
	t.Helper()

	var recs []accesslog.Record
	quiet := slog.New(slog.DiscardHandler)
	access := accesslog.Handler(accesslog.WithLogger(quiet), accesslog.WithRecordFunc(
		func(_ context.Context, _ *slog.Logger, r *accesslog.Record) { recs = append(recs, *r) }))
	h := access(logging.Handler(recovery.Handler()(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte("ab"))
	})), logging.WithLogger(quiet)))
	slotGet(h, httptest.NewRecorder())

	require.Len(t, recs, 1)
	assert.Equal(t, http.StatusAccepted, recs[0].Status)
	assert.EqualValues(t, 2, recs[0].Size)
}

// runSlotsContextReplaced hands the rest of the chain a context without the state, with a middleware between logging
// and the access log: the access log and recovery take their own storage and still work.
func runSlotsContextReplaced(t *testing.T) {
	t.Helper()

	var recs []accesslog.Record
	quiet := slog.New(slog.DiscardHandler)
	access := accesslog.Handler(accesslog.WithLogger(quiet), accesslog.WithRecordFunc(
		func(_ context.Context, _ *slog.Logger, r *accesslog.Record) { recs = append(recs, *r) }))
	strip := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, r.WithContext(context.Background()))
		})
	}
	h := logging.Handler(strip(access(recovery.Handler()(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		panic("boom")
	})))), logging.WithLogger(quiet))
	rec := httptest.NewRecorder()
	slotGet(h, rec)

	assert.Equal(t, http.StatusInternalServerError, rec.Code)
	require.Len(t, recs, 1)
	assert.Equal(t, http.StatusInternalServerError, recs[0].Status)
}

// runSlotsPanicStarted panics after the response started: recovery, which holds the slot, writes nothing more and
// aborts the response, and the access log, outside it, still writes its one record with the status that was sent.
func runSlotsPanicStarted(t *testing.T) {
	t.Helper()

	h, recs := newSlotChain(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte("partial"))
		panic("late")
	}))
	rec := httptest.NewRecorder()
	assert.PanicsWithValue(t, http.ErrAbortHandler, func() { slotGet(h, rec) })

	assert.Equal(t, http.StatusAccepted, rec.Code)
	assert.Equal(t, "partial", rec.Body.String())
	require.Len(t, *recs, 1)
	assert.Equal(t, http.StatusAccepted, (*recs)[0].Status)
}

// runSlotsPanicNotStarted checks that the tracing wrapper, which allocated its own started-writer because recovery
// holds the slot, does not see recovery's 500 as the handler's start: a panic before any write gives the 500.
func runSlotsPanicNotStarted(t *testing.T) {
	t.Helper()

	h, recs := newSlotChain(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("early") }))
	rec := httptest.NewRecorder()
	slotGet(h, rec)

	assert.Equal(t, http.StatusInternalServerError, rec.Code)
	require.Len(t, *recs, 1)
	assert.Equal(t, http.StatusInternalServerError, (*recs)[0].Status)
}

// runSlotsHijackFlush goes through the whole chain: Hijack and Flush, directly and by [http.ResponseController], reach
// the writer of the server.
func runSlotsHijackFlush(t *testing.T) {
	t.Helper()

	var hijackErr, ctlErr error
	var isHijacker, isFlusher bool
	h, recs := newSlotChain(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hj, ok := w.(http.Hijacker)
		isHijacker = ok
		_, _, hijackErr = hj.Hijack()
		fl, ok := w.(http.Flusher)
		isFlusher = ok
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: 1\n\n"))
		fl.Flush()
		ctlErr = http.NewResponseController(w).Flush()
	}))
	rec := &hijackRecorder{ResponseRecorder: httptest.NewRecorder()}
	slotGet(h, rec)

	assert.True(t, isHijacker)
	assert.True(t, isFlusher)
	require.ErrorIs(t, hijackErr, errHijacked)
	assert.True(t, rec.hijacked)
	require.NoError(t, ctlErr)
	assert.True(t, rec.Flushed)
	require.Len(t, *recs, 1)
	assert.Equal(t, http.StatusOK, (*recs)[0].Status)
}

// runSlotsFanOut logs from goroutines of the handler, some of which outlive it, while the access log ends.
func runSlotsFanOut(t *testing.T) {
	t.Helper()

	var wg sync.WaitGroup
	h, recs := newSlotChain(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		for range 8 {
			wg.Go(func() {
				logging.AddAttrs(ctx, slog.Int("n", 1))
				logging.FromContext(ctx).With(slog.String("k", "v")).InfoContext(ctx, "fan")
			})
		}
		_, _ = w.Write([]byte("ok"))
	}))
	slotGet(h, httptest.NewRecorder())
	wg.Wait()

	require.Len(t, *recs, 1)
	assert.Equal(t, http.StatusOK, (*recs)[0].Status)
}

// runSlotsStacked puts two access logs and two recoveries under one logging: each slot is handed out once, the second
// claimant of each kind gets storage of its own (never nil), and every layer works on its own state: both access logs
// write one record with the same status, and a panic is logged by the inner recovery only (the abort it raises passes
// through the outer one unlogged).
func runSlotsStacked(t *testing.T) {
	t.Helper()

	tests := []struct {
		next       http.HandlerFunc
		name       string
		wantStatus int
		wantPanic  bool
		wantLogs   int
	}{
		{name: "plain", wantStatus: http.StatusOK, next: func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("ok"))
		}},
		{
			name: "panic before a response", wantStatus: http.StatusInternalServerError, wantLogs: 1,
			next: func(http.ResponseWriter, *http.Request) { panic("early") },
		},
		{
			name: "panic after a response started", wantStatus: http.StatusAccepted, wantPanic: true,
			wantLogs: 1, next: func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusAccepted)
				_, _ = w.Write([]byte("partial"))
				panic("late")
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var first, second []accesslog.Record // written on this goroutine only: the handler is served by slotGet
			var logs syncBytes
			logger := slog.New(slog.NewJSONHandler(&logs, nil))
			sinkTo := func(dst *[]accesslog.Record) accesslog.Option {
				return accesslog.WithRecordFunc(func(_ context.Context, _ *slog.Logger, r *accesslog.Record) {
					*dst = append(*dst, *r)
				})
			}
			h := logging.Handler(
				accesslog.Handler(sinkTo(&first))(accesslog.Handler(sinkTo(&second))(
					recovery.Handler(
						recovery.WithLogger(logger),
					)(
						recovery.Handler(recovery.WithLogger(logger))(tt.next),
					),
				)),
				logging.WithLogger(logger))
			rec := httptest.NewRecorder()
			run := func() { slotGet(h, rec) }
			if tt.wantPanic {
				assert.PanicsWithValue(t, http.ErrAbortHandler, run)
			} else {
				assert.NotPanics(t, run)
			}
			require.Len(t, first, 1)
			require.Len(t, second, 1)
			assert.Equal(t, tt.wantStatus, first[0].Status)
			assert.Equal(t, first[0].Status, second[0].Status)
			assert.Equal(t, first[0].Size, second[0].Size)
			assert.Equal(t, tt.wantStatus, rec.Code)
			assert.Equal(t, tt.wantLogs, strings.Count(logs.String(), "panic recovered"))
		})
	}
}
