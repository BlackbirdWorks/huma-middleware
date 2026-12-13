package recovery_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/humatest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/blackbirdworks/huma-middleware/middleware/recovery"
)

// fuzzError is an error whose text is the fuzz input.
type fuzzError string

func (e fuzzError) Error() string { return string(e) }

type fuzzStringer struct{ s string }

func (f fuzzStringer) String() string { return f.s }

type fuzzPtrStringer struct{ s *string }

func (f *fuzzPtrStringer) String() string { return *f.s }

func setKey(m map[string]int, k string) { m[k] = 1 }

// fuzzValue makes a panic value of a kind: strings, errors, byte slices, a Stringer whose String panics, a typed nil
// pointer, a real runtime error and the abort sentinel (bare and wrapped).
func fuzzValue(kind byte, s string) any {
	switch kind % 9 {
	case 0:
		return s
	case 1:
		return fuzzError(s)
	case 2:
		return []byte(s)
	case 3:
		return fuzzStringer{s}
	case 4:
		return &fuzzPtrStringer{} // String dereferences nil
	case 5:
		setKey(nil, s) // a runtime error: assignment to a nil map

		return nil
	case 6:
		return fmt.Errorf("%s: %w", s, http.ErrAbortHandler)
	case 7:
		return http.ErrAbortHandler
	default:
		return struct{ A, B any }{s, []string{s}}
	}
}

func FuzzHandler(f *testing.F) {
	f.Add(byte(0), "boom", byte(8), false, false)
	f.Add(byte(0), "multi\nline\r\n\"quoted\"", byte(3), true, true)
	f.Add(byte(2), strings.Repeat("x", 5000), byte(1), false, true)
	f.Add(byte(4), "\xff\xfe", byte(255), true, false)
	f.Add(byte(5), "k", byte(2), false, false)
	f.Add(byte(6), "wrapped", byte(8), true, false)
	f.Add(byte(7), "", byte(8), false, false)
	f.Add(byte(7), "", byte(8), true, true)
	f.Add(byte(6), "wrapped", byte(8), false, true)
	f.Fuzz(func(t *testing.T, kind byte, s string, runes byte, partial, viaHuma bool) {
		if len(s) > 1<<14 {
			t.Skip()
		}
		var buf bytes.Buffer
		logger := slog.New(slog.NewJSONHandler(&buf, nil))
		maxRunes := int(runes)%64 + 1
		hooks := 0
		opts := []recovery.Option{
			recovery.WithLogger(logger), recovery.WithMaxValueRunes(maxRunes),
			recovery.WithOnPanic(func(context.Context, any, bool) { hooks++ }),
		}
		rec := httptest.NewRecorder()
		req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/", http.NoBody)
		abort := kind%9 == 6 || kind%9 == 7
		body := func(w interface{ Write([]byte) (int, error) }) {
			if partial {
				_, _ = w.Write([]byte("partial"))
			}
			panic(fuzzValue(kind, s))
		}
		run := func() {
			if viaHuma {
				ctx := humatest.NewContext(&huma.Operation{OperationID: "op"}, req, rec)
				recovery.New(nil, opts...)(ctx, func(c huma.Context) { body(c.BodyWriter()) })

				return
			}
			recovery.Handler(opts...)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { body(w) })).
				ServeHTTP(rec, req)
		}
		if abort {
			err, _ := fuzzValue(kind, s).(error)
			require.PanicsWithError(t, err.Error(), run, "an abort goes up as it came")
			assert.Empty(t, buf.String(), "an abort is not logged")
			assert.Zero(t, hooks)

			return
		}
		if partial {
			// a started response is aborted after the record and the hook: the client sees the cut
			require.PanicsWithValue(t, http.ErrAbortHandler, run, "a started response is aborted")
		} else {
			require.NotPanics(t, run)
		}
		assert.Equal(t, 1, hooks)
		lines := strings.Split(strings.TrimSuffix(buf.String(), "\n"), "\n")
		require.Len(t, lines, 1, "one record per panic: %q", buf.String())
		m := map[string]any{}
		require.NoError(t, json.Unmarshal([]byte(lines[0]), &m))
		assert.Equal(t, "panic recovered", m["msg"])
		assert.NotEmpty(t, m["stack"])
		text, _ := m["panic"].(string)
		assert.LessOrEqual(t, utf8.RuneCountInString(text), maxRunes, "panic text is bounded")
		if partial {
			assert.Equal(t, "partial", rec.Body.String(), "nothing is added to a started response")
		} else {
			assert.Equal(t, http.StatusInternalServerError, rec.Code)
		}
	})
}
