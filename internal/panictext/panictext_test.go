package panictext_test

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/blackbirdworks/huma-middleware/internal/panictext"
)

var errJapanese = errors.New("日本語")

const textABC = "abc"

type named string

func (n named) String() string { return string(n) + "!" }

// TestOf checks the text of every kind of value against the text of the whole value, cut.
func TestOf(t *testing.T) {
	t.Parallel()

	tests := []struct {
		value any
		name  string
		want  string
		n     int
		cut   bool
	}{
		{name: "string", value: "abcdef", n: 3, want: textABC, cut: true},
		{name: "string short", value: "ab", n: 3, want: "ab"},
		{name: "string runes", value: "日本語日", n: 2, want: "日本", cut: true},
		{name: "bytes", value: []byte{1, 2, 3, 4, 5, 6}, n: 5, want: "[1 2 ", cut: true},
		{name: "bytes short", value: []byte{1}, n: 5, want: "[1]"},
		{name: "bytes at the bound", value: []byte{1, 2, 3}, n: 3, want: "[1 ", cut: true},
		{name: "no bytes", value: []byte(nil), n: 5, want: "[]"},
		{name: "error", value: errJapanese, n: 2, want: "日本", cut: true},
		{name: "stringer", value: named(textABC), n: 10, want: "abc!"},
		{name: "int", value: 12345, n: 3, want: "123", cut: true},
		{name: "nil", value: nil, n: 10, want: "<nil>"},
		{name: "big string", value: strings.Repeat("x", 10<<20), n: 4, want: "xxxx", cut: true},
		{name: "big bytes", value: bytes.Repeat([]byte{9}, 10<<20), n: 6, want: "[9 9 9", cut: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, cut := panictext.Of(tt.value, tt.n)
			assert.Equal(t, tt.want, got)
			assert.Equal(t, tt.cut, cut)
			if len(tt.want) < 1<<10 && !strings.HasPrefix(tt.name, "big") {
				whole, wholeCut := panictext.Cut(fmt.Sprint(tt.value), tt.n)
				assert.Equal(t, whole, got, "the same text as formatting the whole value first")
				assert.Equal(t, wholeCut, cut)
			}
		})
	}
}

// TestCut checks the cut on a rune boundary.
func TestCut(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		text string
		want string
		n    int
		cut  bool
	}{
		{name: "short", text: textABC, n: 5, want: textABC},
		{name: "exact", text: textABC, n: 3, want: textABC},
		{name: "long", text: "abcd", n: 3, want: textABC, cut: true},
		{name: "many bytes few runes", text: "日本", n: 2, want: "日本"},
		{name: "rune boundary", text: "日本語", n: 2, want: "日本", cut: true},
		{name: "invalid", text: strings.Repeat("\xff", 20), n: 3, want: "\xff\xff\xff", cut: true},
		{name: "zero", text: "ab", n: 0, want: "", cut: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, cut := panictext.Cut(tt.text, tt.n)
			assert.Equal(t, tt.want, got)
			assert.Equal(t, tt.cut, cut)
		})
	}
}
