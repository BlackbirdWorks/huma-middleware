package cors_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/humatest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/blackbirdworks/huma-middleware/middleware/cors"
)

func TestNew(t *testing.T) {
	t.Parallel()

	for _, tt := range sharedRows() {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			mw, err := cors.New(tt.opts...)
			require.NoError(t, err)

			rec := httptest.NewRecorder()
			ctx := humatest.NewContext(
				&huma.Operation{OperationID: "x", Path: "/x"},
				newRequest(tt.method, tt.req),
				rec,
			)
			reached := false

			mw(ctx, func(c huma.Context) {
				reached = true

				c.SetStatus(http.StatusOK)
			})

			assert.Equal(t, tt.status, rec.Code)
			assert.Equal(t, tt.want, relevantNormalized(rec.Header()))
			assert.Equal(t, tt.reached, reached)
		})
	}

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
