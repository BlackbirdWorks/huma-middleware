package reqlog_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/blackbirdworks/huma-middleware/internal/reqlog"
	"github.com/blackbirdworks/huma-middleware/internal/respwriter"
	"github.com/blackbirdworks/huma-middleware/internal/startwriter"
)

// slots hands out its start slot once, as the state of the logging middleware does.
type slots struct {
	start startwriter.Slot
	taken bool
}

func (*slots) WriterSlot() *respwriter.Slot { return nil }

func (s *slots) StartSlot() *startwriter.Slot {
	if s.taken {
		return nil
	}
	s.taken = true

	return &s.start
}

func TestWrapStart(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		ctx        func(*slots) context.Context
		wantShared bool
		second     bool
	}{
		{
			name: "no state of its own slot",
			ctx:  func(*slots) context.Context { return context.Background() },
		},
		{
			name:       "state hands its slot",
			ctx:        func(s *slots) context.Context { return context.WithValue(context.Background(), reqlog.Key{}, s) },
			wantShared: true,
		},
		{
			name:   "slot handed already",
			ctx:    func(s *slots) context.Context { return context.WithValue(context.Background(), reqlog.Key{}, s) },
			second: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			s := &slots{}
			ctx := tt.ctx(s)
			if tt.second {
				_, first := reqlog.WrapStart(ctx, httptest.NewRecorder())
				require.Same(t, &s.start, first)
			}
			w, slot := reqlog.WrapStart(ctx, httptest.NewRecorder())
			assert.Equal(t, tt.wantShared, slot == &s.start)
			assert.False(t, slot.Started())
			w.WriteHeader(http.StatusTeapot)
			assert.True(t, slot.Started())
		})
	}
}
