package observability

import "unicode/utf8"

// truncateBytes shortens s to at most maxBytes without splitting a rune.
// The bool reports whether s was shortened. devshard/v7's clipPayloadFields
// calls this; the definition on main lives in payloads.go, which v7 does not have.
func truncateBytes(s string, maxBytes int) (string, bool) {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s, false
	}
	// Avoid splitting a multi-byte rune at the cut. A rune is at most four
	// bytes, so this backs up at most three times; validating the whole prefix
	// instead would be quadratic in maxBytes.
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	if cut <= 0 {
		return "", true
	}
	return s[:cut], true
}
