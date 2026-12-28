package textutil

import (
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
)

func TestTruncateUTF8(t *testing.T) {
	assert.Equal(t, "hello", TruncateUTF8("hello", 5, "..."))
	assert.Equal(t, "hello", TruncateUTF8("hello", 10, "..."))
	assert.Equal(t, "hel...", TruncateUTF8("hello world", 3, "..."))
	assert.Equal(t, "...", TruncateUTF8("hello", 0, "..."))
	assert.Equal(t, "...", TruncateUTF8("hello", -1, "..."))
	assert.Equal(t, "", TruncateUTF8("", 0, "..."))

	// "a🚀b": 'a' (1 byte) + '🚀' (4 bytes) + 'b' (1 byte) = 6 bytes.
	// Cutting at 3 lands inside '🚀' and must walk back to index 1.
	got := TruncateUTF8("a🚀b", 3, "...")
	assert.Equal(t, "a...", got)
	assert.True(t, utf8.ValidString(got))
}
