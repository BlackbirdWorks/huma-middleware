package cors_test

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/blackbirdworks/huma-middleware/middleware/cors"
)

// optionRow is an option that is given to New, and the error it makes.
type optionRow struct {
	err  error
	name string
	opts []cors.Option
}

func (tt optionRow) check(t *testing.T) {
	t.Helper()

	_, err := cors.New(tt.opts...)
	if tt.err == nil {
		require.NoError(t, err)

		return
	}

	require.ErrorIs(t, err, tt.err)
}

const (
	wildName  = "wildcard"
	breakName = "line break"
)

func TestWithOrigins(t *testing.T) {
	t.Parallel()

	bad := []string{
		"example.com",
		"//example.com",
		"https://",
		"ftp://example.com",
		"https://example.com/",
		"https://example.com/path",
		"https://example.com?x=1",
		"https://example.com?",
		"https://example.com#f",
		"https://user@example.com",
		"https://*.example.com",
		"http://[0:0:0:0:0:0:0:1]:8080",
		"http://127.1:8080",
		"http://[::ffff:1.2.3.4]",
		"http://0x7f.0.0.1",
		"http://2130706433",
		"http://1.2.3",
		"http://1.0x7F",
		"https://127.0.0.1.",
		"http://127.1.:8080",
		"http://127.0.0.1.:8080",
		"https://[2001:db8:0:0:1:0:0:1]",
		"https://[::FFFF:7F00:1]x",
		"https://example..",
		"*",
		"https://example.com:0",
		"https://example.com:65536",
		"https://example.com:http",
		"https://example.com\r\nSet-Cookie: x=1",
		"https://example.com\n",
		"https://exa mple.com",
		"https://é.example",
		"https://example.com\\",
		"https://%65xample.com",
		"",
		"https://[::1",
		"mailto:a@b.c",
		"NULL",
		"https://a.com:99999999999999999999",
	}
	rows := make([]optionRow, 0, 4+len(bad))
	rows = append(rows, []optionRow{
		{name: "one origin", opts: []cors.Option{cors.WithOrigins(app)}},
		{
			name: "several calls",
			opts: []cors.Option{cors.WithOrigins(app), cors.WithOrigins(local, "null")},
		},
		{
			name: "other case and default port",
			opts: []cors.Option{
				cors.WithOrigins(
					"HTTP://Example.COM:80",
					"https://[::1]:443",
					"http://127.0.0.1:8080",
					"http://a1.example.com",
				),
			},
		},
		{name: "empty list", opts: []cors.Option{cors.WithOrigins()}},
		{
			name: "browser serialization of an address",
			opts: []cors.Option{
				cors.WithOrigins(
					"https://[::1]",
					"https://[::ffff:102:304]",
					"https://[::FFFF:7F00:1]",
					"https://[2001:db8::1:0:0:1]",
					"https://[1:0:0:2::3]",
					"https://[::]",
				),
			},
		},
		{name: "trailing dot of a name", opts: []cors.Option{cors.WithOrigins("https://example.com.")}},
	}...)

	for _, origin := range bad {
		rows = append(rows, optionRow{
			name: "refused " + strings.NewReplacer("\r", "CR", "\n", "LF").
				Replace(origin),
			opts: []cors.Option{cors.WithOrigins(origin)},
			err:  cors.ErrOrigin,
		})
	}

	tests := rows

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			tt.check(t)
		})
	}
}

func TestWithAnyOrigin(t *testing.T) {
	t.Parallel()

	tests := []optionRow{
		{name: "alone", opts: []cors.Option{cors.WithAnyOrigin()}},
		{
			name: "with credentials",
			opts: []cors.Option{cors.WithAnyOrigin(), cors.WithCredentials()},
			err:  cors.ErrCredentials,
		},
		{name: "with origins", opts: []cors.Option{cors.WithOrigins(app), cors.WithAnyOrigin()}, err: cors.ErrConflict},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			tt.check(t)
		})
	}
}

func TestWithMethods(t *testing.T) {
	t.Parallel()

	tests := []optionRow{
		{name: "methods", opts: []cors.Option{cors.WithMethods("GET", "PATCH", "X-CUSTOM")}},
		{name: wildName, opts: []cors.Option{cors.WithMethods("*")}, err: cors.ErrToken},
		{name: "empty", opts: []cors.Option{cors.WithMethods("")}, err: cors.ErrToken},
		{name: "space", opts: []cors.Option{cors.WithMethods("GE T")}, err: cors.ErrToken},
		{name: breakName, opts: []cors.Option{cors.WithMethods("GET\r\nX: y")}, err: cors.ErrToken},
		{name: "connect", opts: []cors.Option{cors.WithMethods("CONNECT")}, err: cors.ErrToken},
		{name: "trace in other case", opts: []cors.Option{cors.WithMethods("trace")}, err: cors.ErrToken},
		{name: "track", opts: []cors.Option{cors.WithMethods("TRACK")}, err: cors.ErrToken},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			tt.check(t)
		})
	}
}

func TestWithHeaders(t *testing.T) {
	t.Parallel()

	tests := []optionRow{
		{name: "names", opts: []cors.Option{cors.WithHeaders("Content-Type", "x-token")}},
		{name: wildName, opts: []cors.Option{cors.WithHeaders("*")}, err: cors.ErrToken},
		{name: "empty", opts: []cors.Option{cors.WithHeaders("")}, err: cors.ErrToken},
		{name: "colon", opts: []cors.Option{cors.WithHeaders("X-A: b")}, err: cors.ErrToken},
		{name: breakName, opts: []cors.Option{cors.WithHeaders("X-A\nX-B")}, err: cors.ErrToken},
		{name: "comma", opts: []cors.Option{cors.WithHeaders("a,b")}, err: cors.ErrToken},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			tt.check(t)
		})
	}
}

func TestWithAnyHeader(t *testing.T) {
	t.Parallel()

	tests := []optionRow{
		{name: "alone", opts: []cors.Option{cors.WithOrigins(app), cors.WithAnyHeader()}},
		{
			name: "with credentials",
			opts: []cors.Option{cors.WithOrigins(app), cors.WithAnyHeader(), cors.WithCredentials()},
			err:  cors.ErrCredentials,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			tt.check(t)
		})
	}
}

func TestWithExposeHeaders(t *testing.T) {
	t.Parallel()

	tests := []optionRow{
		{name: "names", opts: []cors.Option{cors.WithExposeHeaders("ETag", "X-Request-Id")}},
		{name: wildName, opts: []cors.Option{cors.WithExposeHeaders("*")}, err: cors.ErrToken},
		{name: breakName, opts: []cors.Option{cors.WithExposeHeaders("ETag\r\nSet-Cookie")}, err: cors.ErrToken},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			tt.check(t)
		})
	}
}

func TestWithCredentials(t *testing.T) {
	t.Parallel()

	tests := []optionRow{
		{name: "with origins", opts: []cors.Option{cors.WithOrigins(app), cors.WithCredentials()}},
		{
			name: "with null",
			opts: []cors.Option{cors.WithOrigins(app, "null"), cors.WithCredentials()},
			err:  cors.ErrCredentials,
		},
		{name: "with nothing listed", opts: []cors.Option{cors.WithCredentials()}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			tt.check(t)
		})
	}
}

func TestWithMaxAge(t *testing.T) {
	t.Parallel()

	tests := []optionRow{
		{name: "one second", opts: []cors.Option{cors.WithMaxAge(time.Second)}},
		{name: "the cap", opts: []cors.Option{cors.WithMaxAge(cors.MaxMaxAge)}},
		{name: "none", opts: []cors.Option{cors.WithMaxAge(0)}},
		{name: "negative", opts: []cors.Option{cors.WithMaxAge(-time.Second)}, err: cors.ErrMaxAge},
		{name: "below a second", opts: []cors.Option{cors.WithMaxAge(time.Millisecond)}, err: cors.ErrMaxAge},
		{name: "over the cap", opts: []cors.Option{cors.WithMaxAge(cors.MaxMaxAge + time.Second)}, err: cors.ErrMaxAge},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			tt.check(t)
		})
	}

	assert.Equal(t, 10*time.Minute, cors.DefaultMaxAge)
}
