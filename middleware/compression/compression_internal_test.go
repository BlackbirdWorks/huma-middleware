package compression

// White-box because the store of encoders is not reachable from outside: the tests inject their own store, which
// hands back the same encoder every time and watches every call made to it after it was given back.

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"weak"

	"github.com/andybalholm/brotli"
	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humachi"
	"github.com/danielgtaylor/huma/v2/adapters/humago"
	"github.com/danielgtaylor/huma/v2/humatest"
	"github.com/go-chi/chi/v5"
	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	testMarker = "SECRET-MARKER-OF-RESPONSE-ONE;"
	testPath   = "/x"
)

// guard wraps an encoder and counts every call made to it while it is in the store.
type guard struct {
	encoder

	store *testStore
	free  atomic.Bool
}

func (g *guard) Write(p []byte) (int, error) {
	g.touched()

	return g.encoder.Write(p)
}

func (g *guard) Flush() error {
	g.touched()

	return g.encoder.Flush()
}

func (g *guard) Close() error {
	g.touched()

	return g.encoder.Close()
}

func (g *guard) Reset(dst io.Writer) {
	g.touched()
	g.encoder.Reset(dst)
}

func (g *guard) touched() {
	if g.free.Load() {
		g.store.late.Add(1)
	}
}

// testStore is a store with one slot. It wraps every encoder it makes in a guard.
type testStore struct {
	slot   *guard
	reused []*guard // the encoders handed out again, in order
	mu     sync.Mutex
	late   atomic.Int64 // calls on an encoder that was in the store
	gets   int
	made   int
	puts   int
}

func (s *testStore) get(key poolKey, dst io.Writer) encoder {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.gets++
	if g := s.slot; g != nil {
		s.slot = nil
		g.free.Store(false)
		g.encoder.Reset(dst)
		s.reused = append(s.reused, g)

		return g
	}
	s.made++

	return &guard{encoder: newEncoder(key, dst), store: s}
}

func (s *testStore) put(_ poolKey, e encoder) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.puts++
	g, _ := e.(*guard)
	g.free.Store(true)
	s.slot = g
}

func (s *testStore) counts() [3]int {
	s.mu.Lock()
	defer s.mu.Unlock()

	return [3]int{s.gets, s.made, s.puts}
}

type codec struct {
	name  string
	enc   Encoding
	level int
}

func codecs() []codec {
	return []codec{
		{"gzip 1", Gzip, 1}, {"gzip 6", Gzip, 6}, {"gzip 9", Gzip, 9},
		{"brotli 1", Brotli, 1}, {"brotli 5", Brotli, 5},
		{"zstd 1", Zstd, 1}, {"zstd 3", Zstd, 3}, {"zstd 9", Zstd, 9},
	}
}

func (c codec) options() []Option {
	level := c.level
	var levels Levels
	switch c.enc {
	case Brotli:
		levels.Brotli = &level
	case Zstd:
		levels.Zstd = &level
	default:
		levels.Gzip = &level
	}

	return []Option{WithDefault(Config{MinSize: 1, Levels: levels, Preference: []Encoding{c.enc}})}
}

// body returns a body of about n bytes, half noise and half repeats of text.
func body(text string, n int) []byte {
	out := make([]byte, n/2, n)
	_, _ = rand.Read(out)
	for len(out) < n {
		out = append(out, text...)
	}

	return out
}

func decodeBody(t *testing.T, enc Encoding, raw []byte) []byte {
	t.Helper()
	var r io.Reader
	switch enc {
	case Brotli:
		r = brotli.NewReader(bytes.NewReader(raw))
	case Zstd:
		zr, err := zstd.NewReader(bytes.NewReader(raw))
		require.NoError(t, err)
		defer zr.Close()
		r = zr
	default:
		gr, err := gzip.NewReader(bytes.NewReader(raw))
		require.NoError(t, err)
		r = gr
	}
	out, err := io.ReadAll(r)
	require.NoError(t, err)

	return out
}

// adapter serves one request through an API with the middleware followed by the terminal handler.
type adapter struct {
	serve serveFunc
	name  string
}

// serveFunc serves a request that accepts ae and returns the response.
type serveFunc func(t *testing.T, mw Middleware, terminal func(huma.Context), ae string) *httptest.ResponseRecorder

func adapters() []adapter {
	register := func(api huma.API, mw Middleware, terminal func(huma.Context)) {
		api.UseMiddleware(mw, func(ctx huma.Context, _ func(huma.Context)) { terminal(ctx) })
		huma.Get(api, testPath, func(context.Context, *struct{}) (*struct{}, error) { return &struct{}{}, nil })
	}
	do := func(h http.Handler, ae string) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, testPath, http.NoBody)
		req.Header.Set("Accept-Encoding", ae)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		return rec
	}

	return []adapter{
		{
			name: "humatest",
			serve: func(t *testing.T, mw Middleware, terminal func(huma.Context), ae string) *httptest.ResponseRecorder {
				t.Helper()
				_, api := humatest.New(t)
				register(api, mw, terminal)

				return api.Get(testPath, "Accept-Encoding: "+ae)
			},
		},
		{
			name: "humago",
			serve: func(_ *testing.T, mw Middleware, terminal func(huma.Context), ae string) *httptest.ResponseRecorder {
				mux := http.NewServeMux()
				register(humago.New(mux, huma.DefaultConfig("t", "1")), mw, terminal)

				return do(mux, ae)
			},
		},
		{
			name: "humachi",
			serve: func(_ *testing.T, mw Middleware, terminal func(huma.Context), ae string) *httptest.ResponseRecorder {
				r := chi.NewRouter()
				register(humachi.New(r, huma.DefaultConfig("t", "1")), mw, terminal)

				return do(r, ae)
			},
		},
	}
}

func newTestMiddleware(t *testing.T, store encoderStore, c codec) Middleware {
	t.Helper()
	mw, err := newMiddleware(store, c.options())
	require.NoError(t, err)

	return mw
}

func flush(w io.Writer) {
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}

func writeBody(b []byte) func(huma.Context) {
	return func(ctx huma.Context) {
		ctx.SetHeader("Content-Type", "application/json")
		ctx.SetStatus(http.StatusOK)
		_, _ = ctx.BodyWriter().Write(b)
	}
}

// TestNewMiddleware tests the store of encoders by injecting one. It is internal because the store is not reachable
// from outside, and it is the only way to see that an encoder is reused and that nothing touches it after.
func TestNewMiddleware(t *testing.T) {
	t.Parallel()

	tests := []struct {
		run  func(t *testing.T)
		name string
	}{
		{name: "nothing of one response in the next", run: runNothingCarriesOver},
		{name: "a kept response cannot reach the encoder", run: runKeptResponseCannotReachTheEncoder},
		{name: "writes race the end of the request", run: runWritesRaceTheEndOfTheRequest},
		{name: "a failed encoder is not given back", run: runFailedEncoderIsDropped},
		{name: "a stream gives its encoder back", run: runStreamGivesTheEncoderBack},
		{name: "many requests through one slot", run: runManyRequestsOneSlot},
		{name: "the real store reuses and keys by level", run: runRealStore},
		{name: "a free encoder keeps no writer", run: runFreeEncoderKeepsNoWriter},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			tt.run(t)
		})
	}
}

// runNothingCarriesOver sends a response with a marker, then another one through the very same encoder, and
// compares the second with what a new encoder makes of it, byte for byte.
func runNothingCarriesOver(t *testing.T) {
	t.Helper()

	one := body(testMarker, 400_000)
	two := body("other text of the second response;", 300_000)
	for _, ad := range adapters() {
		for _, c := range codecs() {
			t.Run(ad.name+"/"+c.name, func(t *testing.T) {
				t.Parallel()
				store := &testStore{}
				mw := newTestMiddleware(t, store, c)

				first := ad.serve(t, mw, writeBody(one), string(c.enc))
				require.Equal(t, string(c.enc), first.Header().Get("Content-Encoding"))
				require.Equal(t, one, decodeBody(t, c.enc, first.Body.Bytes()))
				require.NotNil(t, store.slot, "the encoder was given back")

				second := ad.serve(t, mw, writeBody(two), string(c.enc))
				assert.Equal(t, string(c.enc), second.Header().Get("Content-Encoding"))
				got := decodeBody(t, c.enc, second.Body.Bytes())
				assert.Equal(t, two, got)
				assert.NotContains(t, string(got), testMarker)
				assert.Equal(
					t,
					[3]int{2, 1, 2},
					store.counts(),
					"gets, made, puts: the second reused the first encoder",
				)

				var fresh bytes.Buffer
				e := newEncoder(poolKey{c.enc, c.level}, &fresh)
				_, err := e.Write(two)
				require.NoError(t, err)
				require.NoError(t, e.Close())
				assert.Equal(t, fresh.Bytes(), second.Body.Bytes(), "the same bytes as a new encoder makes")
				assert.Zero(t, store.late.Load())
			})
		}
	}
}

// threeCodecs are one level of each encoding.
func threeCodecs() []codec { return []codec{codecs()[1], codecs()[4], codecs()[6]} }

// runKeptResponseCannotReachTheEncoder keeps the response after the request and writes, flushes and finishes it.
func runKeptResponseCannotReachTheEncoder(t *testing.T) {
	t.Helper()

	main := body("the response body;", 20_000)
	for _, ad := range adapters() {
		for _, c := range threeCodecs() {
			t.Run(ad.name+"/"+c.name, func(t *testing.T) {
				t.Parallel()
				store := &testStore{}
				mw := newTestMiddleware(t, store, c)
				var kept huma.Context
				res := ad.serve(t, mw, func(ctx huma.Context) {
					kept = ctx
					writeBody(main)(ctx)
				}, string(c.enc))
				require.Equal(t, main, decodeBody(t, c.enc, res.Body.Bytes()))

				n, err := kept.BodyWriter().Write([]byte("late"))
				assert.Zero(t, n)
				require.ErrorIs(t, err, io.ErrClosedPipe)
				flush(kept.BodyWriter())
				finished, _ := kept.(*response)
				finished.finish()
				assert.Zero(t, store.late.Load())
				assert.Equal(t, main, decodeBody(t, c.enc, res.Body.Bytes()), "the sent body did not change")

				res = ad.serve(t, mw, writeBody(main), string(c.enc))
				assert.Equal(t, main, decodeBody(t, c.enc, res.Body.Bytes()), "the next response is intact")
				assert.Zero(t, store.late.Load())
			})
		}
	}
}

// raceOnce serves one request whose handler starts goroutines that write chunks until they fail, and returns.
func raceOnce(t *testing.T, ad adapter, mw Middleware, c codec, main []byte, chunk string, round int) {
	t.Helper()
	var wg sync.WaitGroup
	res := ad.serve(t, mw, func(ctx huma.Context) {
		writeBody(main)(ctx)
		for range 2 {
			wg.Go(func() {
				for {
					if _, err := ctx.BodyWriter().Write([]byte(chunk)); err != nil {
						return
					}
				}
			})
		}
	}, string(c.enc))
	wg.Wait()
	got := decodeBody(t, c.enc, res.Body.Bytes())
	require.True(t, bytes.HasPrefix(got, main), "round %d", round)
	require.Empty(t, strings.ReplaceAll(string(got[len(main):]), chunk, ""), "whole chunks only, round %d", round)
}

// runWritesRaceTheEndOfTheRequest starts goroutines that write to the response until it fails, and returns at once:
// every write completes before finish or fails with [io.ErrClosedPipe].
func runWritesRaceTheEndOfTheRequest(t *testing.T) {
	t.Helper()

	main := body("the response body;", 20_000)
	chunk := "late-chunk;"
	for _, ad := range adapters() {
		for _, c := range threeCodecs() {
			t.Run(ad.name+"/"+c.name, func(t *testing.T) {
				t.Parallel()
				store := &testStore{}
				mw := newTestMiddleware(t, store, c)
				for i := range 100 {
					raceOnce(t, ad, mw, c, main, chunk, i)
				}
				assert.Zero(t, store.late.Load(), "no call reached an encoder after it was given back")
			})
		}
	}
}

var errSink = errors.New("sink failed")

// failingSink fails every write after the first limit bytes.
type failingSink struct {
	http.ResponseWriter

	limit int
	n     int
}

func (f *failingSink) Write(p []byte) (int, error) {
	if f.n+len(p) > f.limit {
		return 0, errSink
	}
	f.n += len(p)

	return len(p), nil
}

// hijackable is a response writer that has been hijacked: it refuses every write like net/http does.
type hijackable struct{ http.ResponseWriter }

func (hijackable) Write([]byte) (int, error) { return 0, http.ErrHijacked }

// streamer gives a context the stream hook of the adapters that stream through a callback.
type streamer struct {
	base

	sink io.Writer
}

func (s *streamer) StreamBody(fn func(io.Writer)) { fn(s.sink) }

// runFailedEncoderIsDropped makes every way an encoder can fail, and checks that none is given back.
func runFailedEncoderIsDropped(t *testing.T) {
	t.Helper()

	small := body("small compressible text;", 3_000)
	noise := body("z", 400_000)
	tests := []struct {
		run       func(ctx huma.Context)
		sink      func(rec *httptest.ResponseRecorder) http.ResponseWriter
		name      string
		wantPuts  int
		wantPanic bool
	}{
		{name: "a normal response", run: writeBody(small), wantPuts: 1},
		{name: "a panic", run: func(ctx huma.Context) { writeBody(small)(ctx); panic("boom") }, wantPanic: true},
		{
			name:      "an abort",
			run:       func(ctx huma.Context) { writeBody(small)(ctx); panic(http.ErrAbortHandler) },
			wantPanic: true,
		},
		{
			name: "a hijacked connection",
			run:  writeBody(small),
			sink: func(rec *httptest.ResponseRecorder) http.ResponseWriter { return hijackable{rec} },
		},
		{
			name: "a write error of the sink",
			run:  writeBody(noise),
			sink: func(rec *httptest.ResponseRecorder) http.ResponseWriter { return &failingSink{rec, 100, 0} },
		},
		{
			name: "a close error",
			run:  writeBody(small),
			sink: func(rec *httptest.ResponseRecorder) http.ResponseWriter { return &failingSink{rec, 0, 0} },
		},
		{
			name: "a flush error",
			run: func(ctx huma.Context) {
				ctx.SetHeader("Content-Type", "application/json")
				_, _ = ctx.BodyWriter().Write(small)
				flush(ctx.BodyWriter())
			},
			sink: func(rec *httptest.ResponseRecorder) http.ResponseWriter { return &failingSink{rec, 0, 0} },
		},
	}
	for _, c := range codecs() {
		for _, tt := range tests {
			t.Run(c.name+"/"+tt.name, func(t *testing.T) {
				t.Parallel()
				store := &testStore{}
				mw := newTestMiddleware(t, store, c)
				req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, testPath, http.NoBody)
				req.Header.Set("Accept-Encoding", string(c.enc))
				rec := httptest.NewRecorder()
				var w http.ResponseWriter = rec
				if tt.sink != nil {
					w = tt.sink(rec)
				}
				ctx := humatest.NewContext(&huma.Operation{Path: testPath}, req, w)
				run := func() { mw(ctx, tt.run) }
				if tt.wantPanic {
					assert.Panics(t, run)
				} else {
					run()
				}
				assert.Equal(t, tt.wantPuts, store.counts()[2])
				assert.Zero(t, store.late.Load())
			})
		}
	}
}

// runStreamGivesTheEncoderBack runs the stream callback path of the adapters that have one.
func runStreamGivesTheEncoderBack(t *testing.T) {
	t.Helper()

	data := body("event: data\n\n", 5_000)
	tests := []struct {
		name string
		c    codec
	}{
		{name: "gzip", c: codecs()[1]},
		{name: "brotli", c: codecs()[4]},
		{name: "zstd", c: codecs()[6]},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			store := &testStore{}
			mw := newTestMiddleware(t, store, tt.c)
			for range 2 {
				req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, testPath, http.NoBody)
				req.Header.Set("Accept-Encoding", string(tt.c.enc))
				rec := httptest.NewRecorder()
				inner := humatest.NewContext(&huma.Operation{Path: testPath}, req, rec)
				ctx := &streamer{base: inner, sink: rec}
				mw(ctx, func(ctx huma.Context) {
					ctx.SetHeader("Content-Type", "text/plain")
					stream, _ := ctx.(interface{ StreamBody(func(io.Writer)) })
					stream.StreamBody(func(w io.Writer) {
						_, _ = w.Write(data)
						flush(w)
					})
				})
				assert.Equal(t, data, decodeBody(t, tt.c.enc, rec.Body.Bytes()))
			}
			assert.Equal(t, [3]int{2, 1, 2}, store.counts())
			assert.Zero(t, store.late.Load())
		})
	}
}

// runManyRequestsOneSlot sends 64 requests at once through a store of one slot.
func runManyRequestsOneSlot(t *testing.T) {
	t.Helper()

	for _, ad := range adapters()[1:] {
		for _, c := range threeCodecs() {
			t.Run(ad.name+"/"+c.name, func(t *testing.T) {
				t.Parallel()
				store := &testStore{}
				mw := newTestMiddleware(t, store, c)
				start := make(chan struct{})
				var wg sync.WaitGroup
				for i := range 64 {
					want := body("request text;", 30_000)
					wg.Go(func() {
						<-start
						res := ad.serve(t, mw, writeBody(want), string(c.enc))
						assert.Equal(t, want, decodeBody(t, c.enc, res.Body.Bytes()), "request %d", i)
					})
				}
				close(start)
				wg.Wait()
				counts := store.counts()
				assert.Equal(t, 64, counts[0])
				assert.Equal(t, 64, counts[2])
				assert.Equal(t, 64, counts[1]+len(store.reused))
				assert.Zero(t, store.late.Load())
			})
		}
	}
}

// runRealStore checks the store of the middleware: reuse for the same encoding and level, and none across levels.
func runRealStore(t *testing.T) {
	t.Helper()

	data := body("real store;", 10_000)
	mw, err := New(WithDefault(Config{MinSize: 1}), WithContentType("text/css", Config{
		Levels: Levels{Gzip: new(9)}, Preference: []Encoding{Gzip},
	}))
	require.NoError(t, err)
	// Responses of two levels, one after the other, then the first level again.
	for _, ct := range []string{"application/json", "text/css", "application/json"} {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, testPath, http.NoBody)
		req.Header.Set("Accept-Encoding", "gzip")
		rec := httptest.NewRecorder()
		mw(humatest.NewContext(&huma.Operation{Path: testPath}, req, rec), func(ctx huma.Context) {
			ctx.SetHeader("Content-Type", ct)
			_, _ = ctx.BodyWriter().Write(data)
		})
		assert.Equal(t, data, decodeBody(t, Gzip, rec.Body.Bytes()))
	}
}

// keptWriter is the body writer of a request that the test follows with a weak pointer.
type keptWriter struct{ io.Writer }

// keptContext is a context whose body writer is a [keptWriter].
type keptContext struct {
	base

	w *keptWriter
}

func (k keptContext) BodyWriter() io.Writer { return k.w }

// runFreeEncoderKeepsNoWriter serves a response, drops every reference to it but the store's, and checks that the
// response writer can be collected: an encoder that is given back and still pointed at the writer of its last
// response would keep that response alive until the encoder is reused. A weak pointer is cleared by the collection
// itself, so the check does not wait for anything.
func runFreeEncoderKeepsNoWriter(t *testing.T) {
	t.Helper()

	data := body("kept writer;", 20_000)
	for _, c := range threeCodecs() {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			store := &testStore{}
			mw := newTestMiddleware(t, store, c)
			serve := func() weak.Pointer[keptWriter] {
				rec := httptest.NewRecorder()
				w := &keptWriter{rec}
				req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, testPath, http.NoBody)
				req.Header.Set("Accept-Encoding", string(c.enc))
				mw(keptContext{humatest.NewContext(&huma.Operation{Path: testPath}, req, rec), w}, writeBody(data))

				return weak.Make(w)
			}
			last := serve()
			require.NotNil(t, store.slot, "the encoder was given back")
			runtime.GC()
			assert.Nil(t, last.Value(), "the free encoder still points at the body writer of its last response")
			runtime.KeepAlive(store) // the free encoder must be alive during the collection above
		})
	}
}
