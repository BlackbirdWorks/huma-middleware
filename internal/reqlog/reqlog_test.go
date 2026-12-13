package reqlog_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"unicode/utf8"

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
		ctx        func(*slots) context.Context
		name       string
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

func TestWrapStartIn(t *testing.T) {
	t.Parallel()

	tests := []struct {
		ctx       func(*slots) context.Context
		name      string
		wantSpare bool
		second    bool
	}{
		{
			name:      "no state the spare is used",
			ctx:       func(*slots) context.Context { return context.Background() },
			wantSpare: true,
		},
		{
			name: "state hands its slot",
			ctx:  func(s *slots) context.Context { return context.WithValue(context.Background(), reqlog.Key{}, s) },
		},
		{
			name:      "slot handed already the spare is used",
			ctx:       func(s *slots) context.Context { return context.WithValue(context.Background(), reqlog.Key{}, s) },
			second:    true,
			wantSpare: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			s := &slots{}
			spare := &startwriter.Slot{}
			ctx := tt.ctx(s)
			if tt.second {
				_, first := reqlog.WrapStart(ctx, httptest.NewRecorder())
				require.Same(t, &s.start, first)
			}
			w, slot := reqlog.WrapStartIn(ctx, httptest.NewRecorder(), spare)
			assert.Equal(t, tt.wantSpare, slot == spare)
			assert.False(t, slot.Started())
			w.WriteHeader(http.StatusTeapot)
			assert.True(t, slot.Started())
		})
	}
}

func TestClientID(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		id   string
		want string
	}{
		{name: "empty", id: "", want: ""},
		{name: "uuid", id: "123e4567-e89b-12d3-a456-426614174000", want: "123e4567-e89b-12d3-a456-426614174000"},
		{name: "at the bound", id: strings.Repeat("a", reqlog.MaxIDLen), want: strings.Repeat("a", reqlog.MaxIDLen)},
		{name: "above the bound", id: strings.Repeat("a", 10240), want: strings.Repeat("a", reqlog.MaxIDLen)},
		{
			name: "cut on a character boundary",
			id:   strings.Repeat("a", reqlog.MaxIDLen-1) + "é" + "tail",
			want: strings.Repeat("a", reqlog.MaxIDLen-1),
		},
		{name: "invalid bytes", id: strings.Repeat("\xff", 1000), want: strings.Repeat("\xff", reqlog.MaxIDLen)},
		{
			name: "stray continuation bytes",
			id:   strings.Repeat("\x80", 1000),
			want: strings.Repeat("\x80", reqlog.MaxIDLen),
		},
		{
			name: "three byte character over the bound",
			id:   strings.Repeat("a", reqlog.MaxIDLen-1) + "日" + "tail",
			want: strings.Repeat("a", reqlog.MaxIDLen-1),
		},
		{
			name: "four byte character over the bound",
			id:   strings.Repeat("a", reqlog.MaxIDLen-2) + "😀" + "tail",
			want: strings.Repeat("a", reqlog.MaxIDLen-2),
		},
		{
			name: "character ends at the bound",
			id:   strings.Repeat("a", reqlog.MaxIDLen-2) + "é" + "tail",
			want: strings.Repeat("a", reqlog.MaxIDLen-2) + "é",
		},
		{name: "only spaces", id: strings.Repeat(" ", 300), want: strings.Repeat(" ", reqlog.MaxIDLen)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := reqlog.ClientID(tt.id)
			assert.Equal(t, tt.want, got)
			assert.LessOrEqual(t, len(got), reqlog.MaxIDLen)
			if utf8.ValidString(tt.id) {
				assert.True(t, utf8.ValidString(got))
			}
		})
	}
}
