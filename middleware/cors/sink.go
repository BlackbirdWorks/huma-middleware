package cors

import (
	"net/http"
	"slices"
	"strings"

	"github.com/danielgtaylor/huma/v2"
)

// httpSink writes to the header map of a [net/http] response.
type httpSink struct{ h http.Header }

func (s httpSink) set(name string, value []string) { s.h[name] = value }

func (s httpSink) setText(name, value string) { s.h[name] = []string{value} }

// vary adds the token to Vary unless it is there. The list is copied before the token is appended: the slice that
// the policy shares between responses is never written to.
func (s httpSink) vary(token []string) {
	current := s.h[headerVary]
	if len(current) == 0 {
		s.h[headerVary] = token

		return
	}

	if !hasVary(current, token[0]) {
		s.h[headerVary] = append(slices.Clip(current), token[0])
	}
}

// hasVary reports whether the Vary lines name the field, or `*` (which already says that everything varies).
func hasVary(lines []string, field string) bool {
	for _, line := range lines {
		for rest := line; rest != ""; {
			var item string

			item, rest, _ = strings.Cut(rest, ",")

			if item = strings.Trim(item, " \t"); item == "*" || strings.EqualFold(item, field) {
				return true
			}
		}
	}

	return false
}

// humaSink writes to the response headers of a huma context. It can only append to Vary, so it adds a token the
// middleware has not added before; a Vary that another middleware wrote with the same token stays twice, which is
// harmless.
type humaSink struct{ ctx huma.Context }

func (s humaSink) set(name string, value []string) { s.ctx.SetHeader(name, value[0]) }

func (s humaSink) setText(name, value string) { s.ctx.SetHeader(name, value) }

func (s humaSink) vary(token []string) { s.ctx.AppendHeader(headerVary, token[0]) }
