package patchapply

import (
	"unicode/utf8"

	"github.com/mediusfy/modulex/provenance"
)

// redactionMarker is the marker provenance.RedactSecrets substitutes for
// matched secret-shaped values, retained here for tests that assert its
// presence in redacted diagnostic previews.
const redactionMarker = "[REDACTED]"

// maxPreviewBytes bounds how much of a file's content is ever echoed back
// in an error message or Journal-related diagnostic, after redaction.
const maxPreviewBytes = 200

// previewContent returns a short, human-readable preview of content, safe
// to include in an error message or journal-summary string: content is
// converted to a string, scanned and redacted for secret-shaped values
// via provenance.RedactSecrets, and ONLY THEN truncated to maxPreviewBytes.
//
// Redaction must happen before truncation, not after: truncating first
// could cut a matchable secret shape in half (e.g. a GitHub token whose
// required-length suffix falls past the truncation point), producing a
// remnant that no longer matches any pattern and so would slip through
// unredacted. Running redaction over the complete, untruncated content
// first closes that gap — every full-length secret-shaped match is found
// and replaced before any content is discarded for length.
//
// This is best-effort, matching provenance.RedactSecrets' own limits: it
// can miss secret shapes it does not recognize.
func previewContent(content []byte) string {
	if content == nil {
		return "<absent>"
	}
	if len(content) == 0 {
		return "<empty>"
	}
	s, _ := provenance.RedactSecrets(string(content))
	if len(s) > maxPreviewBytes {
		cut := maxPreviewBytes
		for cut > 0 && !utf8.RuneStart(s[cut]) {
			cut--
		}
		s = s[:cut] + "...(truncated)"
	}
	return s
}
