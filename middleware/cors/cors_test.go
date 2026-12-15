package cors_test

import (
	"io"
	"iter"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/humatest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/blackbirdworks/huma-middleware/middleware/cors"
)

// hiddenCtx is a huma context whose body writer has no header map, as an adapter that hides it.
type hiddenCtx struct{ hctx }

// hctx lets hiddenCtx embed the huma context without the field shadowing its Context method.
type hctx = huma.Context

func (c hiddenCtx) BodyWriter() io.Writer { return struct{ io.Writer }{c.hctx.BodyWriter()} }

func TestNew(t *testing.T) {
	t.Parallel()

	for _, tt := range sharedRows() {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			mw, err := cors.New(tt.opts...)
			require.NoError(t, err)

			rec := httptest.NewRecorder()
			maps.Copy(rec.Header(), tt.before)

			ctx := humatest.NewContext(
				&huma.Operation{OperationID: "x", Path: "/x"},
				tt.request(),
				rec,
			)
			if tt.hidden {
				ctx = hiddenCtx{ctx}
				tt.want = tt.hiddenWant
			}
			reached := false

			mw(ctx, func(c huma.Context) {
				reached = true

				if tt.huma != nil {
					tt.huma(c)

					return
				}

				c.SetStatus(http.StatusOK)
			})

			assert.Equal(t, tt.status, rec.Code)
			assert.Equal(t, tt.want, relevantNormalized(rec.Header()))
			assert.Equal(t, tt.reached, reached)
		})
	}

	t.Run("every order of the options that make credentials reachable fails", checkPermutations)
	t.Run("lists given are copied", checkCopies)

	errRows := []struct {
		err  error
		name string
		opts []cors.Option
	}{
		{
			name: "wildcard with credentials",
			opts: []cors.Option{cors.WithAnyOrigin(), cors.WithCredentials()},
			err:  cors.ErrCredentials,
		},
		{
			name: "null with credentials",
			opts: []cors.Option{cors.WithOrigins("null"), cors.WithCredentials()},
			err:  cors.ErrCredentials,
		},
		{
			name: "any header with credentials",
			opts: []cors.Option{cors.WithOrigins(app), cors.WithAnyHeader(), cors.WithCredentials()},
			err:  cors.ErrCredentials,
		},
		{
			name: "wildcard and list",
			opts: []cors.Option{cors.WithAnyOrigin(), cors.WithOrigins(app)},
			err:  cors.ErrConflict,
		},
		{name: "bad origin", opts: []cors.Option{cors.WithOrigins("example.com")}, err: cors.ErrOrigin},
		{name: "bad method", opts: []cors.Option{cors.WithMethods("GE T")}, err: cors.ErrToken},
		{name: "bad max age", opts: []cors.Option{cors.WithMaxAge(-1)}, err: cors.ErrMaxAge},
	}
	for _, tt := range errRows {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			mw, err := cors.New(tt.opts...)
			require.ErrorIs(t, err, tt.err)
			assert.Nil(t, mw)
		})
	}
}

func checkPermutations(t *testing.T) {
	t.Parallel()

	all := []cors.Option{cors.WithOrigins(app), cors.WithAnyOrigin(), cors.WithCredentials(), cors.WithAnyHeader()}

	for perm := range permutations(all) {
		mw, err := cors.New(perm...)
		require.Error(t, err)
		assert.Nil(t, mw)

		hmw, err := cors.Handler(perm...)
		require.Error(t, err)
		assert.Nil(t, hmw)
	}
}

func checkCopies(t *testing.T) {
	t.Parallel()

	origins := []string{app}
	methods := []string{putText}
	headers := []string{headerA}
	expose := []string{"x-e"}
	option := []cors.Option{
		cors.WithOrigins(origins...), cors.WithMethods(methods...), cors.WithHeaders(headers...),
		cors.WithExposeHeaders(expose...),
	}

	origins[0], methods[0], headers[0], expose[0] = evil, deleteText, "x-b", "x-f"

	for range 2 { // the same option values used for two middlewares
		mw, err := cors.Handler(option...)
		require.NoError(t, err)

		rec := httptest.NewRecorder()
		mw(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})).ServeHTTP(rec, newRequest(get,
			map[string]string{hOriginIn: evil}))
		assert.Empty(t, rec.Header().Get(hOrigin))

		rec = httptest.NewRecorder()
		mw(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})).ServeHTTP(rec, newRequest(options,
			preflight(map[string]string{hReqM: putText, hReqH: headerA})))
		assert.Equal(t, http.StatusNoContent, rec.Code)
		assert.Equal(t, putText, rec.Header().Get(hMethods))
	}
}

// permutations yields every order of the list.
func permutations[T any](list []T) iter.Seq[[]T] {
	return func(yield func([]T) bool) {
		var gen func(k int) bool

		work := slices.Clone(list)

		gen = func(k int) bool {
			if k == len(work) {
				return yield(slices.Clone(work))
			}

			for i := k; i < len(work); i++ {
				work[k], work[i] = work[i], work[k]

				if !gen(k + 1) {
					return false
				}

				work[k], work[i] = work[i], work[k]
			}

			return true
		}

		gen(0)
	}
}
