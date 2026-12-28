// Package textutil provides small string helpers shared across modulex
// packages and nested modules.
package textutil

import "unicode/utf8"

// TruncateUTF8 returns s truncated to at most maxBytes bytes without
// splitting a multi-byte UTF-8 rune, appending suffix when truncation occurs.
// If len(s) <= maxBytes, s is returned unchanged.
func TruncateUTF8(s string, maxBytes int, suffix string) string {
	if len(s) <= maxBytes {
		return s
	}
	if maxBytes <= 0 {
		return suffix
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + suffix
}
