// Package panictext turns a panic value into the bounded text that the recovery and tracing middleware write to log
// records and spans.
package panictext

import "fmt"

// Of returns the text of v cut after n runes, on a rune boundary, and whether it was cut. A string is cut before
// anything is formatted, and a []byte is formatted from its first n bytes only (n bytes always fill more than n runes
// of the text fmt prints for them, so the result equals the cut of the whole). A value of another type is formatted
// in full first, with [fmt.Sprint], and then cut.
func Of(v any, n int) (string, bool) {
	switch x := v.(type) {
	case string:
		return Cut(x, n)
	case []byte:
		if len(x) > n {
			var prefix any = x[:n] // formatted as a byte slice, not as text

			return Cut(fmt.Sprint(prefix), n)
		}
	}

	return Cut(fmt.Sprint(v), n)
}

// Cut returns text cut after n runes, on a rune boundary, and whether it was cut.
func Cut(text string, n int) (string, bool) {
	if len(text) <= n {
		return text, false // n bytes hold at most n runes
	}
	count := 0
	for i := range text {
		if count == n {
			return text[:i], true
		}
		count++
	}

	return text, false
}
